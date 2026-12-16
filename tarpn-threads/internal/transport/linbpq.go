package transport

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/wire"
)

// LinBPQConfig configures the LinBPQ Telnet + CMDPORT + FBB Monitor transport.
type LinBPQConfig struct {
	Host        string `json:"host"`                  // default "127.0.0.1"
	TelnetPort  int    `json:"telnet_port"`           // default 8010
	MonitorPort int    `json:"monitor_port"`          // default 8011 (0 disables monitor)
	ListenAddr  string `json:"listen_addr,omitempty"` // default "127.0.0.1:63002" when listen_unix is empty
	ListenUnix  string `json:"listen_unix,omitempty"` // optional Unix socket for stock TARPN xinetd bridge (/run/tarpn-threads/tchat.sock)
	User           string        `json:"user"`                       // LinBPQ telnet login user
	Password       string        `json:"password"`                   // LinBPQ telnet password (stock TARPN: "p")
	NumPorts       int           `json:"num_ports"`                  // number of RF ports to monitor (default 12)
	DialTimeoutSec int           `json:"dial_timeout_sec,omitempty"` // RF connect timeout in seconds (default 360s; >= LinBPQ 120s L4 t/o x3)
	CmdTimeoutSec  int           `json:"cmd_timeout_sec,omitempty"`  // TCHAT command wait timeout in seconds (default 240s)
	DialTimeout    time.Duration `json:"-"`
	CmdTimeout     time.Duration `json:"-"`
}

func (c LinBPQConfig) withDefaults() LinBPQConfig {
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.TelnetPort == 0 {
		c.TelnetPort = 8010
	}
	if c.ListenAddr == "" && c.ListenUnix == "" {
		c.ListenAddr = "127.0.0.1:63002"
	}
	if c.NumPorts == 0 {
		c.NumPorts = 12
	}
	if c.DialTimeout == 0 {
		if c.DialTimeoutSec > 0 {
			c.DialTimeout = time.Duration(c.DialTimeoutSec) * time.Second
		} else {
			// Match LinBPQ's full NET/ROM L4 connect lifecycle (t/o 120 x 3 retries = 360s)
			// so LinBPQ returns a clean failure instead of us hanging up mid-connect and
			// creating orphaned late CON ACK / RESET storms on flaky 300-600b links.
			c.DialTimeout = 360 * time.Second
		}
	}
	if c.CmdTimeout == 0 {
		if c.CmdTimeoutSec > 0 {
			c.CmdTimeout = time.Duration(c.CmdTimeoutSec) * time.Second
		} else {
			// Survive up to 20 FRACK retries (~210s) on marginal 300-600 baud links when invoking TCHAT.
			c.CmdTimeout = 240 * time.Second
		}
	}
	return c
}

// LinBPQTransport dials remote peers via Telnet (:8010) and accepts inbound TCHAT connects on CMDPORT (:63002).
type LinBPQTransport struct {
	cfg LinBPQConfig
	log *slog.Logger

	authMu   sync.Mutex
	authUser string
	authPass string
}

type telnetCred struct {
	user string
	pass string
}

func (t *LinBPQTransport) telnetCredCandidates() []telnetCred {
	t.authMu.Lock()
	cachedU, cachedP := t.authUser, t.authPass
	t.authMu.Unlock()

	raw := []telnetCred{}
	if cachedU != "" {
		raw = append(raw, telnetCred{user: cachedU, pass: cachedP})
	}
	u := strings.TrimSpace(t.cfg.User)
	p := t.cfg.Password
	if u != "" {
		raw = append(raw,
			telnetCred{user: u, pass: p},
			telnetCred{user: strings.ToLower(u), pass: p},
			telnetCred{user: strings.ToLower(u), pass: "p"},
			telnetCred{user: strings.ToUpper(u), pass: p},
			telnetCred{user: strings.ToUpper(u), pass: "p"},
		)
	}
	raw = append(raw, telnetCred{user: "a1prs", pass: "p"})

	var out []telnetCred
	seen := make(map[telnetCred]bool, len(raw))
	for _, c := range raw {
		if c.user == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

func (t *LinBPQTransport) rememberTelnetCred(c telnetCred) {
	t.authMu.Lock()
	t.authUser = c.user
	t.authPass = c.pass
	t.authMu.Unlock()
}

func NewLinBPQTransport(cfg LinBPQConfig, log *slog.Logger) *LinBPQTransport {
	if log == nil {
		log = slog.Default()
	}
	return &LinBPQTransport{
		cfg: cfg.withDefaults(),
		log: log,
	}
}

func (t *LinBPQTransport) Dial(ctx context.Context, peer PeerConfig) (Conn, error) {
	peer = peer.Normalized()
	if peer.Mode == "direct" && peer.DirectAddr != "" {
		d := net.Dialer{Timeout: 10 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", peer.DirectAddr)
		if err != nil {
			return nil, err
		}
		return NewLineConn(conn, nil, peer.Call, nil), nil
	}

	addr := fmt.Sprintf("%s:%d", t.cfg.Host, t.cfg.TelnetPort)
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial linbpq telnet %s: %w", addr, err)
	}
	return t.dialOverTelnetConn(ctx, conn, peer)
}

func (t *LinBPQTransport) dialOverTelnetConn(ctx context.Context, conn net.Conn, peer PeerConfig) (Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, t.cfg.DialTimeout)
	defer cancel()

	// Ensure cancelling ctx (e.g. glare yield) immediately unblocks any in-flight Telnet/RF wait
	// and tears down the LinBPQ session instead of leaving a stray connect running.
	stopClose := context.AfterFunc(dialCtx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()

	r := bufio.NewReader(conn)
	if err := t.authenticateTelnet(dialCtx, conn, r); err != nil {
		return nil, fmt.Errorf("linbpq telnet login: %w", err)
	}
	drainUntilQuiet(conn, r, 150*time.Millisecond, 500*time.Millisecond)

	// Issue L2 or NetROM connect command.
	target := peer.DialCall
	if target == "" {
		target = peer.Call
	}
	var connectCmd string
	if peer.Mode == "l2" && peer.Port > 0 && !peer.DirectConnect {
		connectCmd = fmt.Sprintf("C %d %s\r", peer.Port, target)
	} else {
		connectCmd = fmt.Sprintf("C %s\r", target)
	}
	t.log.Debug("dialing peer via LinBPQ", "peer", peer.Call, "target", target, "direct_connect", peer.DirectConnect, "cmd", strings.TrimSpace(connectCmd))
	if _, err := conn.Write([]byte(connectCmd)); err != nil {
		return nil, fmt.Errorf("send connect cmd: %w", err)
	}

	// Wait for "Connected to <target>" (must not match local Telnet Server banner).
	if err := waitForRFConnect(dialCtx, conn, r, target); err != nil {
		return nil, err
	}
	// RF connect succeeded; stop the dialCtx closer before optional TCHAT command.
	stopClose()

	if !peer.DirectConnect {
		// Wait briefly for remote node's CTEXT to flush, then invoke TCHAT command with a fresh timeout.
		drainUntilQuiet(conn, r, 350*time.Millisecond, 2*time.Second)
		if _, err := conn.Write([]byte(peer.Command + "\r")); err != nil {
			return nil, fmt.Errorf("send app command %s: %w", peer.Command, err)
		}
		cmdCtx, cmdCancel := context.WithTimeout(ctx, t.cfg.CmdTimeout)
		defer cmdCancel()
		stopCmdClose := context.AfterFunc(cmdCtx, func() {
			_ = conn.Close()
		})
		defer stopCmdClose()
		if err := waitForRFConnect(cmdCtx, conn, r, peer.Command); err != nil {
			// Only tag as ErrAppUnavailable when the remote LinBPQ explicitly rejected the TCHAT
			// command (not on RF timeout or link failure).
			if strings.Contains(err.Error(), "rejected:") {
				return nil, fmt.Errorf("%w: invoke %s on %s: %v", ErrAppUnavailable, peer.Command, peer.Call, err)
			}
			return nil, fmt.Errorf("invoke %s on %s: %w", peer.Command, peer.Call, err)
		}
		stopCmdClose()
	}

	_ = conn.SetDeadline(time.Time{})
	ok = true
	return NewLineConn(conn, r, peer.Call, nil), nil
}

func (t *LinBPQTransport) Listen(ctx context.Context, onConn func(Conn)) error {
	var listeners []net.Listener

	if t.cfg.ListenAddr != "" {
		lc := net.ListenConfig{}
		ln, err := lc.Listen(ctx, "tcp", t.cfg.ListenAddr)
		if err != nil {
			return fmt.Errorf("listen tcp %s: %w", t.cfg.ListenAddr, err)
		}
		t.log.Info("listening for inbound TCHAT CMDPORT sessions (tcp)", "addr", t.cfg.ListenAddr)
		listeners = append(listeners, ln)
	}

	if t.cfg.ListenUnix != "" {
		if err := os.MkdirAll(filepath.Dir(t.cfg.ListenUnix), 0o755); err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return fmt.Errorf("create unix socket dir: %w", err)
		}
		_ = os.Remove(t.cfg.ListenUnix)
		ln, err := net.Listen("unix", t.cfg.ListenUnix)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return fmt.Errorf("listen unix %s: %w", t.cfg.ListenUnix, err)
		}
		// Allow xinetd (root) and local service user to connect to the bridge socket.
		_ = os.Chmod(t.cfg.ListenUnix, 0o666)
		t.log.Info("listening for inbound TCHAT bridge sessions (unix)", "socket", t.cfg.ListenUnix)
		listeners = append(listeners, ln)
		defer os.Remove(t.cfg.ListenUnix)
	}

	if len(listeners) == 0 {
		return fmt.Errorf("no listen_addr or listen_unix configured")
	}

	go func() {
		<-ctx.Done()
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()

	var wg sync.WaitGroup
	for _, ln := range listeners {
		wg.Add(1)
		go func(l net.Listener) {
			defer wg.Done()
			for {
				conn, err := l.Accept()
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					t.log.Warn("accept error", "err", err)
					continue
				}
				go t.handleInbound(conn, onConn)
			}
		}(ln)
	}
	wg.Wait()
	return nil
}

func (t *LinBPQTransport) handleInbound(conn net.Conn, onConn func(Conn)) {
	r := bufio.NewReader(conn)
	// LinBPQ CMDPORT (without NOCALL) sends `<CALLSIGN>\r\n` as the very first line.
	// If the first line starts with '!', it's already a protocol frame (NOCALL / direct TCP).
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	firstLine, err := readCRorLFLine(r, 4096)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return
	}

	cleaned := bytes.Trim(stripTelnetIAC(firstLine), "\r\n\x00 ")
	var peerHint string
	var pushback []byte
	if len(cleaned) > 0 && cleaned[0] == wire.FramePrefix {
		pushback = cleaned
	} else {
		// First token is the connecting station's callsign provided by LinBPQ.
		fields := strings.Fields(string(cleaned))
		if len(fields) > 0 {
			peerHint = model.NormalizeCall(fields[0])
		}
	}
	t.log.Debug("accepted inbound CMDPORT connection", "peer_hint", peerHint, "remote", conn.RemoteAddr())
	onConn(NewLineConn(conn, r, peerHint, pushback))
}

// negotiateTelnet replies to any immediate Telnet IAC options without consuming text bytes.
func negotiateTelnet(ctx context.Context, conn net.Conn, r *bufio.Reader) error {
	deadline := time.Now().Add(400 * time.Millisecond)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)
	defer conn.SetReadDeadline(time.Time{})

	for {
		b, err := r.Peek(1)
		if err != nil {
			// Timeout with no IAC is completely fine.
			return nil
		}
		if b[0] != 0xFF {
			return nil
		}
		_, _ = r.ReadByte() // consume IAC
		cmd, err := r.ReadByte()
		if err != nil {
			return nil
		}
		if cmd >= 251 && cmd <= 254 {
			opt, err := r.ReadByte()
			if err != nil {
				return nil
			}
			switch cmd {
			case 251: // WILL
				if opt == 1 { // ECHO -> refuse
					_, _ = conn.Write([]byte{0xFF, 254, opt}) // DONT
				} else {
					_, _ = conn.Write([]byte{0xFF, 253, opt}) // DO
				}
			case 253: // DO -> refuse
				_, _ = conn.Write([]byte{0xFF, 252, opt}) // WONT
			}
		}
	}
}

// waitPromptOrShortDelay reads until ':' appears or a brief timeout expires.
func waitPromptOrShortDelay(ctx context.Context, conn net.Conn, r *bufio.Reader, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)
	defer conn.SetReadDeadline(time.Time{})

	var seen []byte
	for len(seen) < 1024 {
		b, err := r.ReadByte()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil
			}
			return err
		}
		if b == 0xFF {
			// Skip telnet IAC triple if interleaved
			cmd, err := r.ReadByte()
			if err == nil && cmd >= 251 && cmd <= 254 {
				_, _ = r.ReadByte()
			}
			continue
		}
		seen = append(seen, b)
		if b == ':' {
			return nil
		}
	}
	return nil
}

func drainUntilQuiet(conn net.Conn, r *bufio.Reader, quiet time.Duration, maxTotal time.Duration) {
	end := time.Now().Add(maxTotal)
	for time.Now().Before(end) {
		dl := time.Now().Add(quiet)
		if dl.After(end) {
			dl = end
		}
		_ = conn.SetReadDeadline(dl)
		if _, err := r.ReadByte(); err != nil {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
}

// authenticateTelnet logs into LinBPQ's Telnet server (:8010), automatically falling back
// to lowercase username / standard TARPN password "p" when LinBPQ rejects case-mismatched credentials.
func (t *LinBPQTransport) authenticateTelnet(ctx context.Context, conn net.Conn, r *bufio.Reader) error {
	if err := negotiateTelnet(ctx, conn, r); err != nil {
		return fmt.Errorf("telnet negotiate: %w", err)
	}
	if err := waitPromptOrShortDelay(ctx, conn, r, 3*time.Second); err != nil {
		return fmt.Errorf("wait login prompt: %w", err)
	}

	creds := t.telnetCredCandidates()
	var lastErr error
	for i, c := range creds {
		if _, err := conn.Write([]byte(c.user + "\r")); err != nil {
			return fmt.Errorf("send user: %w", err)
		}
		if err := waitPromptOrShortDelay(ctx, conn, r, 3*time.Second); err != nil {
			return fmt.Errorf("wait password prompt: %w", err)
		}
		if _, err := conn.Write([]byte(c.pass + "\r")); err != nil {
			return fmt.Errorf("send password: %w", err)
		}
		ok, reprompted, err := checkTelnetLoginResult(ctx, conn, r)
		if ok {
			t.rememberTelnetCred(c)
			if i > 0 {
				t.log.Info("linbpq telnet login succeeded via fallback credentials", "user", c.user)
			}
			return nil
		}
		lastErr = err
		if !reprompted {
			return err
		}
		// LinBPQ re-prompted for username (case mismatch or wrong password); try next candidate.
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("all telnet login credentials rejected")
}

// checkTelnetLoginResult reads LinBPQ's response after sending password.
// Returns (true, false, nil) on login success ("Connected to" / "Welcome"),
// (false, true, err) if LinBPQ immediately re-prompted for login (ending with ':'),
// or (false, false, err) on fatal disconnect/timeout.
func checkTelnetLoginResult(ctx context.Context, conn net.Conn, r *bufio.Reader) (ok bool, reprompted bool, err error) {
	deadline := time.Now().Add(4 * time.Second)
	if dl, has := ctx.Deadline(); has && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)
	defer conn.SetReadDeadline(time.Time{})

	var cur []byte
	for {
		b, rerr := r.ReadByte()
		if rerr != nil {
			text := strings.TrimSpace(string(cur))
			if strings.HasSuffix(text, ":") {
				return false, true, fmt.Errorf("rejected (re-prompted %q)", text)
			}
			return false, false, rerr
		}
		if b == 0xFF {
			cmd, e2 := r.ReadByte()
			if e2 == nil && cmd >= 251 && cmd <= 254 {
				_, _ = r.ReadByte()
			}
			continue
		}
		if b == '\r' || b == '\n' {
			text := strings.TrimSpace(string(cur))
			cur = cur[:0]
			if text == "" {
				continue
			}
			lower := strings.ToLower(text)
			if strings.Contains(lower, "connected to") || strings.Contains(lower, "welcome") {
				return true, false, nil
			}
			if strings.Contains(lower, "invalid") || strings.Contains(lower, "sorry") {
				return false, true, fmt.Errorf("rejected: %s", text)
			}
			continue
		}
		cur = append(cur, b)
		if b == ':' {
			// LinBPQ re-sent the login prompt (e.g. "wa2m:") without a newline!
			text := strings.TrimSpace(string(cur))
			lower := strings.ToLower(text)
			if !strings.Contains(lower, "connected to") {
				return false, true, fmt.Errorf("rejected (re-prompted %q)", text)
			}
		}
	}
}

func waitForRFConnect(ctx context.Context, conn net.Conn, r *bufio.Reader, target string) error {
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
		defer conn.SetReadDeadline(time.Time{})
	}
	wantLower := strings.ToLower(model.BaseCall(target))
	for {
		line, err := readCRorLFLine(r, 4096)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("connect to %s timed out", target)
			}
			return fmt.Errorf("connect to %s failed: %w", target, err)
		}
		text := strings.TrimSpace(string(stripTelnetIAC(line)))
		lower := strings.ToLower(text)
		if text == "" {
			continue
		}
		if strings.Contains(lower, "connected to") && !strings.Contains(lower, "telnet server") {
			if wantLower == "" || strings.Contains(lower, wantLower) {
				return nil
			}
		}
		if strings.Contains(lower, "failure with") ||
			strings.Contains(lower, "busy from") ||
			strings.Contains(lower, "invalid callsign") ||
			strings.Contains(lower, "invalid command") ||
			strings.Contains(lower, "not found") ||
			strings.Contains(lower, "not running") ||
			strings.Contains(lower, "downlink connect") ||
			strings.Contains(lower, "sorry") ||
			strings.Contains(lower, "link failure") {
			return fmt.Errorf("linbpq connect to %s rejected: %s", target, text)
		}
	}
}
