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
	// Matches LinBPQ `R R` lines:
	//   "> 1 TEST2-1   200   6!  22 ..."
	//   "  2 N2IRZ-2   200   0!!  0 ..."
	//   ">32 WA2M-9    200   1!   0 ..."
	routeLineRe = regexp.MustCompile(`^\s*>?\s*(\d+)\s+([A-Z0-9]{3,7}(?:-\d{1,2})?)\s+(\d+)\b`)

	// Matches `ALIAS:CALL` entries in LinBPQ `N` output.
	nodePairRe = regexp.MustCompile(`\b([A-Z0-9]{1,6}):([A-Z0-9]{3,7}(?:-\d{1,2})?)\b`)

	// Matches route lines in LinBPQ `N <call>` output:
	//   "> 74 6 1 TEST2-1" or "  74 6 1 TEST2-1"
	nodeRouteLineRe = regexp.MustCompile(`^\s*>?\s*(\d+)\s+(\d+)\s+(\d+)\s+([A-Z0-9]{3,7}(?:-\d{1,2})?)\b`)
)

// QueryTopology queries local LinBPQ `R R` (ROUTES) and `N` / `N <call>` (NODES) over Telnet (:8010).
// Purely local to LinBPQ — generates ZERO RF transmissions.
func (t *LinBPQTransport) QueryTopology(ctx context.Context) (TopologySnapshot, error) {
	addr := fmt.Sprintf("%s:%d", t.cfg.Host, t.cfg.TelnetPort)
	d := net.Dialer{Timeout: 8 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return TopologySnapshot{}, fmt.Errorf("dial linbpq telnet %s: %w", addr, err)
	}
	defer conn.Close()

	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	return t.queryTopologyOverConn(ctx, conn)
}

func (t *LinBPQTransport) queryTopologyOverConn(ctx context.Context, conn net.Conn) (TopologySnapshot, error) {
	qCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	r := bufio.NewReader(conn)
	if err := negotiateTelnet(qCtx, conn, r); err != nil {
		return TopologySnapshot{}, fmt.Errorf("telnet negotiate: %w", err)
	}
	if err := waitPromptOrShortDelay(qCtx, conn, r, 3*time.Second); err != nil {
		return TopologySnapshot{}, fmt.Errorf("wait login prompt: %w", err)
	}
	if _, err := conn.Write([]byte(t.cfg.User + "\r")); err != nil {
		return TopologySnapshot{}, err
	}
	if err := waitPromptOrShortDelay(qCtx, conn, r, 3*time.Second); err != nil {
		return TopologySnapshot{}, fmt.Errorf("wait password prompt: %w", err)
	}
	if _, err := conn.Write([]byte(t.cfg.Password + "\r")); err != nil {
		return TopologySnapshot{}, err
	}
	if err := waitForTelnetLogin(qCtx, conn, r); err != nil {
		return TopologySnapshot{}, fmt.Errorf("linbpq telnet login: %w", err)
	}
	drainUntilQuiet(conn, r, 120*time.Millisecond, 400*time.Millisecond)

	// 1. Query `R R` (direct RF routes table). Require the `} Routes` header so a transient
	// Telnet hiccup or busy LinBPQ can never be mistaken for an empty routes table.
	if _, err := conn.Write([]byte("R R\r")); err != nil {
		return TopologySnapshot{}, err
	}
	routesText := readCommandOutput(qCtx, conn, r, "} routes", 2*time.Second, 250*time.Millisecond, 3*time.Second)
	if !strings.Contains(strings.ToLower(routesText), "} routes") {
		return TopologySnapshot{}, fmt.Errorf("incomplete R R response from LinBPQ")
	}
	routes := ParseRoutesOutput(routesText, t.cfg.NumPorts)

	// 2. Query `N` (NetROM nodes table). Require the `} Nodes` header as well.
	if _, err := conn.Write([]byte("N\r")); err != nil {
		return TopologySnapshot{}, err
	}
	nodesText := readCommandOutput(qCtx, conn, r, "} nodes", 2*time.Second, 250*time.Millisecond, 3*time.Second)
	if !strings.Contains(strings.ToLower(nodesText), "} nodes") {
		return TopologySnapshot{}, fmt.Errorf("incomplete N response from LinBPQ")
	}
	nodes := ParseNodesOutput(nodesText)

	// 3. Query `N <call>` for best next-hop & quality (capped at 48 nodes to keep local query fast).
	limit := len(nodes)
	if limit > 48 {
		limit = 48
	}
	for i := 0; i < limit; i++ {
		if qCtx.Err() != nil {
			break
		}
		cmd := fmt.Sprintf("N %s\r", nodes[i].Call)
		if _, err := conn.Write([]byte(cmd)); err != nil {
			break
		}
		detail := readCommandOutput(qCtx, conn, r, "routes to:", 500*time.Millisecond, 100*time.Millisecond, 900*time.Millisecond)
		if via, port, qual, ok := ParseNodeDetailOutput(detail); ok {
			nodes[i].Via = via
			nodes[i].Port = port
			nodes[i].Quality = qual
		}
	}

	return TopologySnapshot{
		Routes: routes,
		Nodes:  nodes,
		At:     time.Now(),
	}, nil
}

// readCommandOutput waits up to firstWait for the expected header marker (if non-empty),
// then continues reading lines until quiet elapses or maxTotal is reached.
func readCommandOutput(ctx context.Context, conn net.Conn, r *bufio.Reader, markerLower string, firstWait, quiet, maxTotal time.Duration) string {
	var sb strings.Builder
	end := time.Now().Add(maxTotal)
	if dl, ok := ctx.Deadline(); ok && dl.Before(end) {
		end = dl
	}
	seenMarker := markerLower == ""
	for time.Now().Before(end) {
		wait := quiet
		if !seenMarker {
			wait = firstWait
		}
		dl := time.Now().Add(wait)
		if dl.After(end) {
			dl = end
		}
		_ = conn.SetReadDeadline(dl)
		line, err := readCRorLFLine(r, 4096)
		if len(line) > 0 {
			clean := string(stripTelnetIAC(line))
			sb.WriteString(clean)
			sb.WriteByte('\n')
			if !seenMarker && strings.Contains(strings.ToLower(clean), markerLower) {
				seenMarker = true
			}
		}
		if err != nil {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	return sb.String()
}

// ParseRoutesOutput parses LinBPQ `R R` output into RF RouteEntries.
// Ports >= 32 (e.g., Telnet port 32) are ignored so only RF links are returned.
func ParseRoutesOutput(text string, numPorts int) []RouteEntry {
	var out []RouteEntry
	seen := make(map[string]int)
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.Contains(line, "} Routes") {
			continue
		}
		m := routeLineRe.FindStringSubmatch(strings.ToUpper(line))
		if len(m) != 4 {
			continue
		}
		port, err := strconv.Atoi(m[1])
		if err != nil || port <= 0 || port >= 32 {
			continue
		}
		if numPorts > 0 && port > numPorts {
			continue
		}
		call := model.NormalizeCall(m[2])
		qual, _ := strconv.Atoi(m[3])
		if idx, exists := seen[call]; exists {
			if qual > out[idx].Quality {
				out[idx] = RouteEntry{Call: call, Port: port, Quality: qual}
			}
		} else {
			seen[call] = len(out)
			out = append(out, RouteEntry{Call: call, Port: port, Quality: qual})
		}
	}
	return out
}

// ParseNodesOutput parses LinBPQ `N` output into NodeEntries.
func ParseNodesOutput(text string) []NodeEntry {
	var out []NodeEntry
	seen := make(map[string]struct{})
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.ToUpper(rawLine))
		if line == "" || strings.Contains(line, "} NODES") {
			continue
		}
		for _, m := range nodePairRe.FindAllStringSubmatch(line, -1) {
			if len(m) != 3 {
				continue
			}
			alias := strings.TrimSpace(m[1])
			call := model.NormalizeCall(m[2])
			if call == "" {
				continue
			}
			if _, ok := seen[call]; ok {
				continue
			}
			seen[call] = struct{}{}
			out = append(out, NodeEntry{Call: call, Alias: alias})
		}
	}
	return out
}

// ParseNodeDetailOutput extracts the highest-quality route from LinBPQ `N <call>` output.
func ParseNodeDetailOutput(text string) (via string, port int, qual int, ok bool) {
	bestQual := -1
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.ToUpper(rawLine))
		if line == "" || strings.Contains(line, "ROUTES TO:") {
			continue
		}
		m := nodeRouteLineRe.FindStringSubmatch(line)
		if len(m) != 5 {
			continue
		}
		q, _ := strconv.Atoi(m[1])
		p, _ := strconv.Atoi(m[3])
		v := model.NormalizeCall(m[4])
		if v == "" {
			continue
		}
		if q > bestQual {
			bestQual = q
			via = v
			port = p
			qual = q
			ok = true
		}
	}
	return via, port, qual, ok
}
