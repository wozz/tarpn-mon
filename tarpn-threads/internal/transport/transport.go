package transport

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/wire"
)

// ErrAppUnavailable indicates the RF/LinBPQ connect to the remote node succeeded (or the RF link
// itself is healthy), but the remote tarpn-threads application (TCHAT) is not running or rejected
// the session. Overlay failover may still transit through that node's healthy LinBPQ router.
var ErrAppUnavailable = errors.New("remote application unavailable")

// PeerConfig describes how to reach a peer node.
type PeerConfig struct {
	Call          string `json:"call"`                     // canonical node callsign (e.g. "WA2M-2" or "TEST7-1")
	DialCall      string `json:"dial_call,omitempty"`      // optional target callsign to connect to (e.g. "WA2M-5")
	DirectConnect bool   `json:"direct_connect,omitempty"` // true if connecting to DialCall enters tarpn-threads directly without sending Command
	Mode          string `json:"mode,omitempty"`           // "l2", "netrom", or "direct"
	Port          int    `json:"port,omitempty"`           // RF port for direct L2 connect
	Command       string `json:"command,omitempty"`        // remote node command when DirectConnect is false (default "TCHAT")
	DirectAddr    string `json:"direct_addr,omitempty"`    // optional direct TCP host:port
}

func (p PeerConfig) Normalized() PeerConfig {
	p.Call = model.NormalizeCall(p.Call)
	p.DialCall = model.NormalizeCall(p.DialCall)
	if p.DialCall == "" {
		p.DialCall = p.Call
	}
	if !p.DirectConnect && p.Command == "" {
		p.Command = "TCHAT"
	}
	if p.Mode == "" {
		if p.DirectAddr != "" {
			p.Mode = "direct"
		} else if p.Port > 0 && !p.DirectConnect {
			p.Mode = "l2"
		} else {
			p.Mode = "netrom"
		}
	}
	return p
}

// RouteEntry is a direct RF neighbor from LinBPQ's `R R` table (0 RF TX).
type RouteEntry struct {
	Call    string `json:"call"`
	Port    int    `json:"port"`
	Quality int    `json:"quality"`
}

// NodeEntry is a NetROM destination from LinBPQ's `N` / `N <call>` table (0 RF TX).
type NodeEntry struct {
	Call    string `json:"call"`
	Alias   string `json:"alias,omitempty"`
	Via     string `json:"via,omitempty"`
	Port    int    `json:"port,omitempty"`
	Quality int    `json:"quality,omitempty"`
}

// TopologySnapshot holds a local LinBPQ ROUTES + NODES snapshot (0 RF TX).
type TopologySnapshot struct {
	Routes []RouteEntry `json:"routes"`
	Nodes  []NodeEntry  `json:"nodes"`
	At     time.Time    `json:"at"`
}

// TopologyProvider is optionally implemented by transports that can inspect local ROUTES/NODES.
type TopologyProvider interface {
	QueryTopology(ctx context.Context) (TopologySnapshot, error)
}

// Conn represents a framed bidirectional sync session over LinBPQ or direct TCP.
type Conn interface {
	PeerHint() string
	ReadFrame(ctx context.Context) (wire.Frame, int, error)
	WriteFrame(ctx context.Context, f wire.Frame, caps uint32) (int, error)
	Close() error
}

// Transport dials peers, listens for inbound peer connections, and passively monitors RF.
type Transport interface {
	Dial(ctx context.Context, peer PeerConfig) (Conn, error)
	Listen(ctx context.Context, onConn func(Conn)) error
	StartMonitor(ctx context.Context, onHeard func(call string, port int))
}

// LineConn wraps a net.Conn with CR-delimited protocol framing and LinBPQ banner filtering.
type LineConn struct {
	conn     net.Conn
	r        *bufio.Reader
	peerHint string
	pushback []byte
	mu       sync.Mutex
	closed   bool
}

func NewLineConn(conn net.Conn, r *bufio.Reader, peerHint string, pushback []byte) *LineConn {
	if r == nil {
		r = bufio.NewReader(conn)
	}
	return &LineConn{
		conn:     conn,
		r:        r,
		peerHint: model.NormalizeCall(peerHint),
		pushback: pushback,
	}
}

func (c *LineConn) PeerHint() string { return c.peerHint }

func (c *LineConn) WriteFrame(ctx context.Context, f wire.Frame, caps uint32) (int, error) {
	line, err := wire.EncodeLine(f, caps)
	if err != nil {
		return 0, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetWriteDeadline(dl)
		defer c.conn.SetWriteDeadline(time.Time{})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	n, err := c.conn.Write(line)
	return n, err
}

func (c *LineConn) ReadFrame(ctx context.Context) (wire.Frame, int, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetReadDeadline(dl)
	} else {
		_ = c.conn.SetReadDeadline(time.Time{})
	}

	// Cancel blocked read if ctx is cancelled, and guarantee the watcher goroutine
	// has completely exited before ReadFrame resets the deadline and returns.
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			select {
			case <-done:
				return
			default:
				_ = c.conn.SetReadDeadline(time.Now())
			}
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-exited
		_ = c.conn.SetReadDeadline(time.Time{})
	}()

	for {
		var rawLine []byte
		if len(c.pushback) > 0 {
			rawLine = c.pushback
			c.pushback = nil
		} else {
			var err error
			rawLine, err = readCRorLFLine(c.r, 65536)
			if err != nil {
				if ctx.Err() != nil {
					return wire.Frame{}, 0, ctx.Err()
				}
				return wire.Frame{}, 0, err
			}
		}

		// Strip any stray Telnet IAC sequences or leading NULs/LFs/spaces.
		cleaned := stripTelnetIAC(rawLine)
		trimmed := bytes.Trim(cleaned, "\r\n\x00 ")
		if len(trimmed) == 0 {
			continue
		}

		// Find protocol prefix '!' even if LinBPQ concatenated a prompt before it.
		if idx := bytes.IndexByte(trimmed, wire.FramePrefix); idx >= 0 {
			candidate := trimmed[idx:]
			f, err := wire.DecodeLine(candidate)
			if err == nil {
				return f, len(candidate) + 1, nil
			}
			// If it started at byte 0 with '!' and failed CRC/decode, report decode error.
			if idx == 0 && !errors.Is(err, wire.ErrNotAFrame) {
				return wire.Frame{}, len(rawLine), err
			}
		}

		// Non-protocol line from LinBPQ / xinetd bridge: check for app-unavailable or RF disconnect indicators.
		lower := strings.ToLower(string(trimmed))
		if isAppUnavailableLine(lower) {
			return wire.Frame{}, 0, fmt.Errorf("%w: %s", ErrAppUnavailable, string(trimmed))
		}
		if isDisconnectLine(lower) {
			return wire.Frame{}, 0, io.EOF
		}
		// Otherwise ignore LinBPQ banners / CTEXT / prompts.
	}
}

func (c *LineConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	return c.conn.Close()
}

func isAppUnavailableLine(lower string) bool {
	return strings.Contains(lower, "daemon unavailable") ||
		strings.Contains(lower, "application is not running") ||
		strings.Contains(lower, "sorry, application")
}

func isDisconnectLine(lower string) bool {
	return strings.Contains(lower, "disconnected") ||
		strings.Contains(lower, "returned to node") ||
		strings.Contains(lower, "link failure") ||
		strings.Contains(lower, "failure with") ||
		strings.Contains(lower, "busy from")
}

// readCRorLFLine reads until '\r' or '\n' (LinBPQ uses '\r' or '\r\n').
func readCRorLFLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for len(buf) < maxBytes {
		b, err := r.ReadByte()
		if err != nil {
			if len(buf) > 0 && errors.Is(err, io.EOF) {
				return buf, nil
			}
			return nil, err
		}
		if b == '\r' || b == '\n' {
			if len(buf) == 0 {
				continue
			}
			return buf, nil
		}
		buf = append(buf, b)
	}
	return buf, nil
}

func stripTelnetIAC(data []byte) []byte {
	if bytes.IndexByte(data, 0xFF) < 0 {
		return data
	}
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] == 0xFF {
			if i+1 < len(data) {
				cmd := data[i+1]
				if cmd == 0xFF {
					out = append(out, 0xFF)
					i++
					continue
				}
				if cmd >= 251 && cmd <= 254 && i+2 < len(data) {
					i += 2
					continue
				}
				i++
			}
			continue
		}
		out = append(out, data[i])
	}
	return out
}
