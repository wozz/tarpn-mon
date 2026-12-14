package transport

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseRoutesAndNodesOutput(t *testing.T) {
	routesText := `MIKE:WA2M-2} Routes
  2 N2IRZ-2   200   0!!   0    0      0 0 00:00  0 0
> 3 NF4L-2    200   3!!  11    2  18% 0 0 15:03  0 200
> 1 NZ2Z-2    200   2!!   9    2  22% 0 0 00:00  0 0
>32 WA2M-9    200   1!   0    0      0 0 00:00  0 0 41430
`
	routes := ParseRoutesOutput(routesText, 12)
	if len(routes) != 3 {
		t.Fatalf("expected 3 RF routes (excluding port 32), got %d: %+v", len(routes), routes)
	}
	byCall := map[string]RouteEntry{}
	for _, r := range routes {
		byCall[r.Call] = r
	}
	if byCall["NF4L-2"].Port != 3 || byCall["NF4L-2"].Quality != 200 {
		t.Fatalf("unexpected NF4L-2 route: %+v", byCall["NF4L-2"])
	}
	if _, hasTelnet := byCall["WA2M-9"]; hasTelnet {
		t.Fatalf("expected Telnet port 32 route WA2M-9 to be filtered out")
	}

	nodesText := `NODE1:TEST1-1} Nodes
NODE2:TEST2-1       NODE3:TEST3-1       TH7:TEST7-5
NODE7:TEST7-1
`
	nodes := ParseNodesOutput(nodesText)
	if len(nodes) != 4 {
		t.Fatalf("expected 4 nodes, got %d: %+v", len(nodes), nodes)
	}

	detailText := `NODE1:TEST1-1} Routes to: TH7:TEST7-5
  74 6 1 TEST2-1
> 120 6 2 TEST4-1
`
	via, port, qual, ok := ParseNodeDetailOutput(detailText)
	if !ok || via != "TEST4-1" || port != 2 || qual != 120 {
		t.Fatalf("unexpected best route from detail: via=%q port=%d qual=%d ok=%v", via, port, qual, ok)
	}
}

func TestDialDirectConnectSSIDSkipsTCHAT(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	gotTCHAT := make(chan bool, 1)
	go func() {
		r := bufio.NewReader(c2)
		_, _ = c2.Write([]byte("User:"))
		_, _ = r.ReadString('\r')
		_, _ = c2.Write([]byte("Password:"))
		_, _ = r.ReadString('\r')
		_, _ = c2.Write([]byte("Connected to TelnetServer\r\n"))

		cmd, _ := r.ReadString('\r')
		if strings.TrimSpace(cmd) != "C WA2M-5" {
			gotTCHAT <- true
			return
		}
		_, _ = c2.Write([]byte("NODE1:TEST1-1} Connected to THWA2M:WA2M-5\r\n"))
		_ = c2.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		line, err := r.ReadString('\r')
		if err == nil && strings.Contains(strings.ToUpper(line), "TCHAT") {
			gotTCHAT <- true
			return
		}
		gotTCHAT <- false
	}()

	tr := NewLinBPQTransport(LinBPQConfig{User: "TEST1", Password: "p", DialTimeout: 5 * time.Second}, nil)
	conn, err := tr.dialOverTelnetConn(context.Background(), c1, PeerConfig{
		Call:          "WA2M-2",
		DialCall:      "WA2M-5",
		DirectConnect: true,
		Mode:          "netrom",
	}.Normalized())
	if err != nil {
		t.Fatalf("direct SSID dial failed: %v", err)
	}
	defer conn.Close()

	if <-gotTCHAT {
		t.Fatalf("expected DirectConnect=true NOT to send TCHAT command")
	}
}

func TestListenUnixBridgeSocket(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "tth-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "tchat.sock")

	tr := NewLinBPQTransport(LinBPQConfig{ListenUnix: sockPath}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotPeer := make(chan string, 1)
	go func() {
		_ = tr.Listen(ctx, func(c Conn) {
			defer c.Close()
			gotPeer <- c.PeerHint()
		})
	}()

	// Wait briefly for Unix socket to appear.
	var conn net.Conn
	for i := 0; i < 40; i++ {
		conn, err = net.Dial("unix", sockPath)
		if err == nil {
			break
		}
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("unix socket connect blocked by environment: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial unix socket failed: %v", err)
	}
	defer conn.Close()

	// Simulate LinBPQ CMDPORT -> xinetd -> /usr/tarpn/sbin/tchat bridge sending remote callsign line.
	if _, err := conn.Write([]byte("WA2M-2\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-gotPeer:
		if p != "WA2M-2" {
			t.Fatalf("expected peer hint WA2M-2, got %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for inbound unix bridge session")
	}
}

func TestLinBPQTelnetCaseAndPasswordFallback(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	// Simulate real stock TARPN / tarpn-node LinBPQ: lowercase USER=wa2m,p
	// Re-prompts "wa2m:" without newline on wrong case or wrong password!
	go func() {
		r := bufio.NewReader(c2)
		for {
			_, _ = c2.Write([]byte("wa2m:"))
			u, err := r.ReadString('\r')
			if err != nil {
				return
			}
			_, _ = c2.Write([]byte("type p<ENTER>:"))
			p, err := r.ReadString('\r')
			if err != nil {
				return
			}
			if strings.TrimSpace(u) == "wa2m" && strings.TrimSpace(p) == "p" {
				_, _ = c2.Write([]byte("Connected to MIKE's Telnet Server\r\n"))
				break
			}
		}
		// Serve R R and N commands after login succeeds.
		cmd1, _ := r.ReadString('\r')
		if strings.TrimSpace(cmd1) == "R R" {
			_, _ = c2.Write([]byte("MIKE:WA2M-2} Routes\r\n> 1 NF4L-2 200 3!! 10 0 0% 0 0 00:00 0 200\r\n"))
		}
		cmd2, _ := r.ReadString('\r')
		if strings.TrimSpace(cmd2) == "N" {
			_, _ = c2.Write([]byte("MIKE:WA2M-2} Nodes\r\nNF4L:NF4L-2\r\n"))
		}
		cmd3, _ := r.ReadString('\r')
		if strings.HasPrefix(strings.TrimSpace(cmd3), "N ") {
			_, _ = c2.Write([]byte("MIKE:WA2M-2} Routes to: NF4L:NF4L-2\r\n> 200 6 1 NF4L-2\r\n"))
		}
	}()

	// Deliberately pass misconfigured uppercase User + wrong Password (matching old tarpn-threads.json).
	tr := NewLinBPQTransport(LinBPQConfig{User: "WA2M", Password: "wrong_sysop_password", NumPorts: 12}, nil)
	topo, err := tr.queryTopologyOverConn(context.Background(), c1)
	if err != nil {
		t.Fatalf("expected fallback login to succeed, got err: %v", err)
	}
	if len(topo.Routes) != 1 || topo.Routes[0].Call != "NF4L-2" {
		t.Fatalf("expected NF4L-2 route after fallback login, got %+v", topo.Routes)
	}
	if len(topo.Nodes) != 1 || topo.Nodes[0].Via != "NF4L-2" {
		t.Fatalf("expected NF4L-2 node detail after fallback login, got %+v", topo.Nodes)
	}
}
