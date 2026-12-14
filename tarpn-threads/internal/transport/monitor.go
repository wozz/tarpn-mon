package transport

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"tarpn-threads/internal/model"
)

var (
	// Matches LinBPQ FBB monitor RX headers: "14:23:05R TEST2-1>NODES Port=1 ..."
	monRXHeaderRe = regexp.MustCompile(`(?m)\d{2}:\d{2}:\d{2}R ([A-Z0-9-]+)>[A-Z0-9-]+ Port=(\d+)`)
	// Matches callsigns inside NODES broadcasts (e.g. "NODE7:TEST7-1 via ...")
	monNodesCallRe = regexp.MustCompile(`\b[A-Z0-9]{1,6}:([A-Z0-9]{3,6}(?:-\d{1,2})?)\b`)
)

// StartMonitor passively listens to LinBPQ's FBBPORT (:8011) monitor stream (0 RF TX)
// and invokes onHeard whenever a remote station is heard on RF.
func (t *LinBPQTransport) StartMonitor(ctx context.Context, onHeard func(call string, port int)) {
	if t.cfg.MonitorPort <= 0 || onHeard == nil {
		return
	}
	go func() {
		backoff := 2 * time.Second
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			err := t.runMonitorOnce(ctx, onHeard)
			if ctx.Err() != nil {
				return
			}
			t.log.Warn("linbpq monitor disconnected, retrying", "err", err, "backoff", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}()
}

func (t *LinBPQTransport) runMonitorOnce(ctx context.Context, onHeard func(call string, port int)) error {
	addr := fmt.Sprintf("%s:%d", t.cfg.Host, t.cfg.MonitorPort)
	creds := t.telnetCredCandidates()

	var conn net.Conn
	var r *bufio.Reader
	var lastErr error
	for i, c := range creds {
		d := net.Dialer{Timeout: 10 * time.Second}
		cConn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		cr := bufio.NewReader(cConn)
		// FBB monitor auth: user\rpassword\rBPQTermTCP\r
		auth := fmt.Sprintf("%s\r%s\rBPQTermTCP\r", c.user, c.pass)
		if _, err := cConn.Write([]byte(auth)); err != nil {
			_ = cConn.Close()
			return err
		}

		_ = cConn.SetReadDeadline(time.Now().Add(4 * time.Second))
		authed := false
		for j := 0; j < 16; j++ {
			line, rerr := readCRorLFLine(cr, 4096)
			if rerr != nil {
				lastErr = fmt.Errorf("monitor auth (%s): %w", c.user, rerr)
				break
			}
			if strings.Contains(string(line), "Connected to TelnetServer") {
				authed = true
				break
			}
		}
		_ = cConn.SetReadDeadline(time.Time{})
		if authed {
			conn = cConn
			r = cr
			t.rememberTelnetCred(c)
			if i > 0 {
				t.log.Info("linbpq FBB monitor auth succeeded via fallback credentials", "user", c.user)
			}
			break
		}
		_ = cConn.Close()
		if lastErr == nil {
			lastErr = fmt.Errorf("monitor auth (%s) did not receive Connected to TelnetServer", c.user)
		}
	}
	if conn == nil {
		return lastErr
	}
	defer conn.Close()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	// Enable monitor across ports (4 literal backslashes, same command tarpn-mon uses).
	var mask int64
	for i := 0; i < t.cfg.NumPorts; i++ {
		mask |= 1 << i
	}
	monCmd := fmt.Sprintf(`\\\\%x 1 1 1 0 0 0 1`+"\r", mask)
	if _, err := conn.Write([]byte(monCmd)); err != nil {
		return err
	}
	t.log.Info("passive RF monitor attached (0 RF TX)", "addr", addr)

	// Local bare-CR keepalive to prevent L4KILLTIMER on local monitor socket (never transmits RF).
	kaCtx, kaCancel := context.WithCancel(ctx)
	defer kaCancel()
	go func() {
		tk := time.NewTicker(2 * time.Minute)
		defer tk.Stop()
		for {
			select {
			case <-kaCtx.Done():
				return
			case <-tk.C:
				_, _ = conn.Write([]byte("\r"))
			}
		}
	}()

	var lastPort int
	for {
		line, err := readCRorLFLine(r, 8192)
		if err != nil {
			return err
		}
		s := stripMonitorMarkers(string(line))
		if m := monRXHeaderRe.FindStringSubmatch(s); len(m) == 3 {
			src := model.NormalizeCall(m[1])
			p, _ := strconv.Atoi(m[2])
			lastPort = p
			onHeard(src, p)
		} else if lastPort > 0 {
			// Also detect multi-hop nodes advertised in received NODES broadcasts.
			for _, nm := range monNodesCallRe.FindAllStringSubmatch(s, -1) {
				if len(nm) == 2 {
					onHeard(model.NormalizeCall(nm[1]), lastPort)
				}
			}
		}
	}
}

func stripMonitorMarkers(s string) string {
	// LinBPQ prepends \xff\x1b<color> to monitor blocks.
	for {
		idx := strings.Index(s, "\xff\x1b")
		if idx < 0 {
			return s
		}
		end := idx + 3
		if end > len(s) {
			end = len(s)
		}
		s = s[:idx] + s[end:]
	}
}
