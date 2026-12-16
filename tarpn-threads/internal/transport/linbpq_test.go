package transport

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"tarpn-threads/internal/wire"
)

func TestLinBPQTelnetAndCMDPORTFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pipe 1: Node A <-> Mock LinBPQ Telnet
	clientSide, bpqTelnetSide := net.Pipe()
	defer clientSide.Close()
	defer bpqTelnetSide.Close()

	// Pipe 2: Mock LinBPQ CMDPORT <-> Node B
	bpqCmdSide, serverSide := net.Pipe()
	defer bpqCmdSide.Close()
	defer serverSide.Close()

	nodeB := NewLinBPQTransport(LinBPQConfig{}, nil)
	gotPeer := make(chan string, 1)
	go nodeB.handleInbound(serverSide, func(c Conn) {
		defer c.Close()
		gotPeer <- c.PeerHint()
		f, _, err := c.ReadFrame(ctx)
		if err != nil {
			return
		}
		_, _ = c.WriteFrame(ctx, wire.Frame{
			Type: wire.FrameOK,
			OK: &wire.OK{
				NegotiatedProto: 1,
				NegotiatedCaps:  wire.DefaultCaps,
				Node:            "TEST2-1",
				Epoch:           2,
				StateHash:       f.Hello.StateHash,
			},
		}, wire.DefaultCaps)
	})

	// Mock LinBPQ Telnet + RF + CMDPORT bridge
	go func() {
		r := bufio.NewReader(bpqTelnetSide)
		// Send IAC WILL ECHO and prompt in a separate writer or read IAC response first
		// because net.Pipe() is unbuffered.
		go func() {
			_, _ = bpqTelnetSide.Write([]byte{0xFF, 251, 1}) // IAC WILL ECHO
			_, _ = bpqTelnetSide.Write([]byte("Callsign:"))
		}()
		// Client replies IAC DONT ECHO (3 bytes) then user\r
		userLine, _ := readCRorLFLine(r, 256)
		_ = stripTelnetIAC(userLine)
		_, _ = bpqTelnetSide.Write([]byte("Password:"))
		_, _ = readCRorLFLine(r, 256)
		_, _ = bpqTelnetSide.Write([]byte("Connected to NODE1\r\n"))
		cmd, _ := readCRorLFLine(r, 256)
		if !strings.HasPrefix(string(cmd), "C 1 TEST2-1") {
			_, _ = bpqTelnetSide.Write([]byte("Failure with unknown\r\n"))
			return
		}
		_, _ = bpqTelnetSide.Write([]byte("*** Connected to TEST2-1\r\nWelcome to NODE2 CTEXT!\r\n"))
		appCmd, _ := readCRorLFLine(r, 256)
		if strings.TrimSpace(string(appCmd)) != "TCHAT" {
			return
		}
		_, _ = bpqTelnetSide.Write([]byte("*** Connected to TCHAT\r\n"))
		// LinBPQ CMDPORT sends caller callsign first
		_, _ = bpqCmdSide.Write([]byte("TEST1-1\r\n"))
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := bpqCmdSide.Read(buf)
				if n > 0 {
					_, _ = bpqTelnetSide.Write(buf[:n])
				}
				if err != nil {
					return
				}
			}
		}()
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				_, _ = bpqCmdSide.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	nodeA := NewLinBPQTransport(LinBPQConfig{
		User:     "TEST1",
		Password: "p",
	}, nil)

	c, err := nodeA.dialOverTelnetConn(ctx, clientSide, PeerConfig{Call: "TEST2-1", Mode: "l2", Port: 1, Command: "TCHAT"})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer c.Close()

	var sh [8]byte
	sh[0] = 0xAB
	if _, err := c.WriteFrame(ctx, wire.Frame{
		Type: wire.FrameHello,
		Hello: &wire.Hello{
			ProtoMin: 1, ProtoMax: 1, Caps: wire.DefaultCaps, Node: "TEST1-1", Epoch: 1, StateHash: sh,
		},
	}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	resp, _, err := c.ReadFrame(ctx)
	if err != nil {
		t.Fatalf("read ok: %v", err)
	}
	if resp.Type != wire.FrameOK || resp.OK.Node != "TEST2-1" || resp.OK.StateHash != sh {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if p := <-gotPeer; p != "TEST1-1" {
		t.Fatalf("expected peerHint TEST1-1, got %q", p)
	}
}

func TestMonitorHeaderParsing(t *testing.T) {
	line := "\xff\x1b\x1114:23:05R TEST2-1>NODES Port=1 <UI C>:"
	s := stripMonitorMarkers(line)
	m := monRXHeaderRe.FindStringSubmatch(s)
	if len(m) != 3 || m[1] != "TEST2-1" || m[2] != "1" {
		t.Fatalf("failed to parse RX header: %q -> %v", s, m)
	}
	nodesBody := "  NODE7:TEST7-1 via TEST6-1 qlty=192"
	nm := monNodesCallRe.FindAllStringSubmatch(nodesBody, -1)
	if len(nm) != 1 || nm[0][1] != "TEST7-1" {
		t.Fatalf("failed to parse NODES call: %v", nm)
	}
}

func TestLineConnDaemonUnavailableReturnsErrAppUnavailable(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	go func() {
		_, _ = c2.Write([]byte("tarpn-threads bridge: daemon unavailable (dial unix /run/tarpn-threads/tchat.sock: no such file)\r\n"))
	}()

	lc := NewLineConn(c1, nil, "N2IRZ-2", nil)
	_, _, err := lc.ReadFrame(context.Background())
	if !errors.Is(err, ErrAppUnavailable) {
		t.Fatalf("expected ErrAppUnavailable, got %v", err)
	}
}
