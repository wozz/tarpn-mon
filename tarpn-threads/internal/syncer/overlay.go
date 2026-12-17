package syncer

import (
	"sort"
	"strings"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/store"
	"tarpn-threads/internal/transport"
)

// PeerRole describes how the overlay router treats a peer.
const (
	PeerRoleStatic  = "static"  // Hand-configured static mode; auto-pruning disabled
	PeerRoleActive  = "active"  // Selected frontier peer for live syncing
	PeerRoleStandby = "standby" // Known Threads peer covered by closer active Threads peer(s)
	PeerRoleProbe   = "probe"   // Direct RF neighbor scheduled for one-shot TCHAT capability check
)

// UnhealthyKind classifies why a peer is temporarily unhealthy so overlay failover
// never piles extra connects onto a failing/congested RF bottleneck link.
type UnhealthyKind uint8

const (
	UnhealthyNone UnhealthyKind = 0
	// UnhealthyApp means LinBPQ connected fine, but the peer's tarpn-threads app/TCHAT is down.
	// Transiting through that peer's healthy LinBPQ node can still succeed.
	UnhealthyApp UnhealthyKind = 1
	// UnhealthyRF means the RF/L2/NETROM link itself timed out or failed.
	// Transiting through this peer uses the exact same failing/congested RF link, so peers ONLY
	// reachable behind it stay in standby instead of piling extra connects onto the bottleneck.
	UnhealthyRF UnhealthyKind = 2
)

// KnownPeerInfo summarizes a known tarpn-threads peer fed into ComputeOverlayPlan.
type KnownPeerInfo struct {
	Call          string
	DialCall      string
	DirectConnect bool
	Command       string
	Source        string
	DirectAddr    string
}

// OverlayDecision is the computed routing role and transport config for one peer.
type OverlayDecision struct {
	Config    transport.PeerConfig
	Role      string // PeerRoleActive or PeerRoleStandby
	Source    string
	CoveredBy string // closest covering active peer when Role == PeerRoleStandby
	Quality   int    // NetROM/route quality from local LinBPQ (0 if unknown)
}

// ComputeOverlayPlan computes the least-hop overlay peer set from purely local data (0 RF TX).
//
// Rule:
//   - Any known Threads peer that is a direct 1-hop RF neighbor in topo.Routes is ALWAYS active over L2
//     on its current RF port (handling NPA USB port renumbering automatically).
//   - Any multi-hop known Threads peer is active if and only if there is a path to it in the known
//     RF graph that does NOT pass through another healthy Threads peer. Otherwise it is demoted to
//     standby (and automatically promoted back if the covering peer becomes unhealthy).
func ComputeOverlayPlan(
	localNode string,
	topo transport.TopologySnapshot,
	known map[string]KnownPeerInfo,
	announcements map[string]store.NodeAnnounceRecord,
	unhealthy map[string]UnhealthyKind,
) map[string]OverlayDecision {
	localNode = model.NormalizeCall(localNode)

	// 1. Index local direct RF routes (R R) and NetROM nodes (N / N <call>).
	directPort := make(map[string]int, len(topo.Routes))
	directQual := make(map[string]int, len(topo.Routes))
	adj := make(map[string]map[string]struct{})
	addEdge := func(a, b string) {
		a, b = model.NormalizeCall(a), model.NormalizeCall(b)
		if a == "" || b == "" || a == b {
			return
		}
		if adj[a] == nil {
			adj[a] = make(map[string]struct{})
		}
		if adj[b] == nil {
			adj[b] = make(map[string]struct{})
		}
		adj[a][b] = struct{}{}
		adj[b][a] = struct{}{}
	}

	for _, r := range topo.Routes {
		c := model.NormalizeCall(r.Call)
		if c == "" || c == localNode {
			continue
		}
		if prevQ, ok := directQual[c]; !ok || r.Quality > prevQ {
			directPort[c] = r.Port
			directQual[c] = r.Quality
		}
		addEdge(localNode, c)
	}

	// Add announced direct RF neighbor edges from all confirmed Threads nodes.
	for node, rec := range announcements {
		n := model.NormalizeCall(node)
		for _, nbr := range rec.Announcement.Neighbors {
			addEdge(n, nbr)
		}
	}

	// Index NetROM NODES entries by both node call and dial call.
	nodeVia := make(map[string]string, len(topo.Nodes))
	nodeQual := make(map[string]int, len(topo.Nodes))
	for _, n := range topo.Nodes {
		c := model.NormalizeCall(n.Call)
		if c == "" {
			continue
		}
		if n.Via != "" {
			nodeVia[c] = model.NormalizeCall(n.Via)
		}
		if n.Quality > nodeQual[c] {
			nodeQual[c] = n.Quality
		}
	}

	// 2. Build healthyThreads set (all known Threads peers except self & currently unhealthy peers).
	healthyThreads := make(map[string]bool, len(known))
	for call := range known {
		c := model.NormalizeCall(call)
		if c == "" || c == localNode {
			continue
		}
		if unhealthy[c] == UnhealthyNone {
			healthyThreads[c] = true
		}
	}

	// Helper to get best NetROM via/quality for a canonical peer call (checking both call and dialCall).
	peerViaQual := func(call string) (string, int) {
		qual := directQual[call]
		via := ""
		if q := nodeQual[call]; q > qual {
			qual = q
		}
		if v := nodeVia[call]; v != "" {
			via = v
		}
		if info, ok := known[call]; ok {
			dc := model.NormalizeCall(info.DialCall)
			if dc != "" {
				if nodeQual[dc] > qual {
					qual = nodeQual[dc]
				}
				if via == "" && nodeVia[dc] != "" {
					via = nodeVia[dc]
				}
			}
		}
		if rec, ok := announcements[call]; ok && rec.Announcement.DialCall != "" {
			dc := rec.Announcement.DialCall
			if nodeQual[dc] > qual {
				qual = nodeQual[dc]
			}
			if via == "" && nodeVia[dc] != "" {
				via = nodeVia[dc]
			}
		}
		return via, qual
	}

	// 2b. Bridge multi-hop legacy gaps: if there are 2+ consecutive non-Threads nodes between
	// localNode and a remote Threads island, adj has a disconnected component. Connect our direct
	// branch neighbor `via` to the closest (highest-quality) entry node(s) of each unreachable
	// component so stopped-BFS still prunes nodes sitting behind that island's gateway peer.
	reach0 := map[string]bool{localNode: true}
	q0 := []string{localNode}
	for len(q0) > 0 {
		cur := q0[0]
		q0 = q0[1:]
		for _, nxt := range sortedKeys(adj[cur]) {
			if !reach0[nxt] {
				reach0[nxt] = true
				q0 = append(q0, nxt)
			}
		}
	}
	compSeen := make(map[string]bool)
	for _, seed := range sortedKeysBool(healthyThreads) {
		if reach0[seed] || compSeen[seed] {
			continue
		}
		// Collect connected component of this unreachable Threads node in adj.
		comp := []string{seed}
		compSeen[seed] = true
		for i := 0; i < len(comp); i++ {
			for _, nxt := range sortedKeys(adj[comp[i]]) {
				if !compSeen[nxt] {
					compSeen[nxt] = true
					comp = append(comp, nxt)
				}
			}
		}
		// Group component's healthyThreads nodes by local NetROM `via` branch, find max quality per branch.
		type entry struct {
			call string
			qual int
		}
		byVia := make(map[string][]entry)
		for _, n := range comp {
			if !healthyThreads[n] {
				continue
			}
			via, qual := peerViaQual(n)
			if via == "" || qual <= 0 {
				continue
			}
			byVia[via] = append(byVia[via], entry{call: n, qual: qual})
		}
		for via, list := range byVia {
			maxQ := 0
			for _, e := range list {
				if e.qual > maxQ {
					maxQ = e.qual
				}
			}
			// Connect via to the highest-quality entry peer(s) (within 10 quality points for equal-cost Y-branches).
			for _, e := range list {
				if e.qual >= maxQ-10 {
					addEdge(via, e.call)
				}
			}
		}
	}

	// 3. Stopped-BFS from localNode: do NOT expand through healthyThreads nodes,
	// AND do NOT expand through RF-unhealthy bottleneck nodes (UnhealthyRF) so failing over
	// never piles extra multi-hop connects onto an already struggling/congested RF link!
	// (UnhealthyApp nodes still allow transit through their healthy LinBPQ router.)
	frontier := make(map[string]bool)
	visitedStopped := map[string]bool{localNode: true}
	queue := []string{localNode}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		nbrs := sortedKeys(adj[cur])
		for _, nxt := range nbrs {
			if visitedStopped[nxt] {
				continue
			}
			visitedStopped[nxt] = true
			if healthyThreads[nxt] {
				frontier[nxt] = true
				continue // stop expanding through a healthy Threads node
			}
			if unhealthy[nxt] == UnhealthyRF {
				continue // RF link itself is failing; do not transit through this bottleneck
			}
			queue = append(queue, nxt)
		}
	}

	// 4. Full BFS from localNode to determine reachability & the first covering Threads node
	// (either healthy or an RF-failing bottleneck blocking that branch) on the shortest path.
	firstThreadCover := make(map[string]string)
	visitedFull := map[string]bool{localNode: true}
	type bfsItem struct {
		node  string
		cover string
	}
	fqueue := []bfsItem{{node: localNode, cover: ""}}
	for len(fqueue) > 0 {
		cur := fqueue[0]
		fqueue = fqueue[1:]
		nbrs := sortedKeys(adj[cur.node])
		for _, nxt := range nbrs {
			if visitedFull[nxt] {
				continue
			}
			visitedFull[nxt] = true
			cover := cur.cover
			if cover != "" {
				firstThreadCover[nxt] = cover
			}
			nextCover := cover
			if nextCover == "" && (healthyThreads[nxt] || unhealthy[nxt] == UnhealthyRF) {
				nextCover = nxt
			}
			fqueue = append(fqueue, bfsItem{node: nxt, cover: nextCover})
		}
	}

	// 5. Compute decision for every known peer.
	out := make(map[string]OverlayDecision, len(known))
	for rawCall, info := range known {
		call := model.NormalizeCall(rawCall)
		if call == "" || call == localNode {
			continue
		}

		// Merge latest KindNodeAnnounce dialing info if available.
		dialCall := model.NormalizeCall(info.DialCall)
		directConnect := info.DirectConnect
		cmd := info.Command
		if rec, ok := announcements[call]; ok {
			if rec.Announcement.DialCall != "" {
				dialCall = rec.Announcement.DialCall
				directConnect = rec.Announcement.DirectConnect
			}
			if rec.Announcement.Command != "" {
				cmd = rec.Announcement.Command
			}
		}
		if cmd == "" {
			cmd = "TCHAT"
		}

		// Lookup best NetROM quality & via for either dialCall or canonical call.
		qual := directQual[call]
		via := ""
		if q := nodeQual[call]; q > qual {
			qual = q
		}
		if dialCall != "" && nodeQual[dialCall] > qual {
			qual = nodeQual[dialCall]
		}
		if v := nodeVia[call]; v != "" {
			via = v
		} else if dialCall != "" && nodeVia[dialCall] != "" {
			via = nodeVia[dialCall]
		}

		// Build transport.PeerConfig: prefer direct L2 when peer is a direct RF neighbor.
		var pcfg transport.PeerConfig
		if info.DirectAddr != "" {
			pcfg = transport.PeerConfig{
				Call:       call,
				Mode:       "direct",
				DirectAddr: info.DirectAddr,
			}.Normalized()
		} else if port, isDirect := directPort[call]; isDirect {
			// Direct 1-hop RF link: use L2 + TCHAT on its live NPA port (zero L4 overhead).
			pcfg = transport.PeerConfig{
				Call:          call,
				DialCall:      call,
				DirectConnect: false,
				Mode:          "l2",
				Port:          port,
				Command:       cmd,
			}.Normalized()
		} else {
			// Multi-hop NetROM: prefer direct-connect SSID (e.g. WA2M-5) when known to save 1 RTT.
			pcfg = transport.PeerConfig{
				Call:          call,
				DialCall:      dialCall,
				DirectConnect: directConnect && dialCall != "",
				Mode:          "netrom",
				Command:       cmd,
			}.Normalized()
		}

		// Determine Active vs Standby.
		role := PeerRoleActive
		coveredBy := ""
		if _, isDirect := directPort[call]; isDirect {
			// Direct RF neighbors are always active.
			role = PeerRoleActive
		} else if frontier[call] {
			// Reached in stopped-BFS without traversing any other healthy Threads node.
			role = PeerRoleActive
		} else if visitedFull[call] {
			// Reachable in physical graph, and every path passes through a healthy Threads node.
			role = PeerRoleStandby
			coveredBy = firstThreadCover[call]
		} else if via != "" && via != call && (healthyThreads[via] || unhealthy[via] == UnhealthyRF) {
			// Not yet in announced RF graph, but local LinBPQ NODES says our direct next-hop
			// is already a healthy (or RF-failing bottleneck) Threads node -> defer to that neighbor!
			role = PeerRoleStandby
			coveredBy = via
		} else if unhealthy[call] != UnhealthyNone && !visitedFull[call] {
			// Keep unhealthy direct/seed peers active so backoff retries can heal them,
			// unless they were explicitly covered above.
			role = PeerRoleActive
		}

		out[call] = OverlayDecision{
			Config:    pcfg,
			Role:      role,
			Source:    info.Source,
			CoveredBy: coveredBy,
			Quality:   qual,
		}
	}

	return out
}

func isAppAlias(alias string) bool {
	switch strings.ToUpper(strings.TrimSpace(alias)) {
	case "BBS", "PIUSER", "RMS", "CHAT", "TCHAT", "PERF":
		return true
	}
	return false
}

// ResolveCanonicalNodeForSSID attempts to map a discovered application SSID (e.g. "TEST7-5" or "WA2M-5")
// to its parent node callsign (e.g. "TEST7-1" or "WA2M-2") using received node announcements,
// direct RF routes (R R), and the local NODES table.
// Falls back to appEntry.Call itself if no matching parent node entry is present yet.
func ResolveCanonicalNodeForSSID(appEntry transport.NodeEntry, topo transport.TopologySnapshot, announcements map[string]store.NodeAnnounceRecord, discoverSSID int) string {
	appCall := model.NormalizeCall(appEntry.Call)
	appVia := model.NormalizeCall(appEntry.Via)
	base := model.BaseCall(appCall)
	if base == "" {
		return appCall
	}

	// 1. Authoritative KindNodeAnnounce match (another node explicitly advertises this DialCall).
	for node, rec := range announcements {
		n := model.NormalizeCall(node)
		if n != "" && n != appCall && model.NormalizeCall(rec.Announcement.DialCall) == appCall {
			return n
		}
	}

	// 2. Direct 1-hop RF neighbor in local `R R` sharing the same base callsign.
	var best string
	bestRank := 9999
	for _, r := range topo.Routes {
		c := model.NormalizeCall(r.Call)
		if c == "" || c == appCall || model.BaseCall(c) != base {
			continue
		}
		ssid := callSSID(c)
		if ssid == discoverSSID || ssid == 9 || ssid == 10 || ssid == 11 {
			continue
		}
		rank := 0
		if ssid != 2 {
			rank = 1 + ssid
		}
		if appVia != "" && c != appVia {
			rank += 10
		}
		if rank < bestRank {
			bestRank = rank
			best = c
		}
	}
	if best != "" {
		return best
	}

	// 3. Local NetROM NODES table match (skipping application aliases & local-only apps).
	bestRank = 9999
	for _, n := range topo.Nodes {
		c := model.NormalizeCall(n.Call)
		if c == "" || c == appCall || model.BaseCall(c) != base {
			continue
		}
		if isAppAlias(n.Alias) {
			continue // skip application entries like BBS, PIUSER, RMS, CHAT
		}
		nVia := model.NormalizeCall(n.Via)
		// If the discovered -5 SSID is a remote route (appVia != ""), never map it to a local-only
		// application entry (nVia == "") on our own LinBPQ (e.g. BBS:WA2M-1 or PIUSER:WA2M).
		if appVia != "" && nVia == "" {
			continue
		}
		ssid := callSSID(c)
		if ssid == discoverSSID || ssid == 9 || ssid == 10 || ssid == 11 {
			continue // skip threads SSID, legacy chat (-9), RMS (-10), and perf (-11)
		}
		rank := 50 + ssid
		if ssid == 2 {
			rank = 1 // TARPN standard node SSID (-2)
		} else if ssid >= 3 && ssid <= 15 {
			rank = 2 + ssid // secondary TARPN nodes (e.g. N2IRZ-3)
		} else if ssid == 1 {
			rank = 30 // alternate/testnet node SSID (-1, when alias is not BBS)
		} else if ssid == 0 {
			rank = 40
		}
		// Prefer a candidate node reached via the same NetROM next-hop as the -5 entry.
		if appVia != "" && nVia != appVia {
			rank += 100
		}
		if rank < bestRank {
			bestRank = rank
			best = c
		}
	}
	if best != "" {
		return best
	}
	return appCall
}

func callSSID(call string) int {
	call = model.NormalizeCall(call)
	idx := strings.LastIndexByte(call, '-')
	if idx < 0 || idx+1 >= len(call) {
		return 0
	}
	n := 0
	for i := idx + 1; i < len(call); i++ {
		ch := call[i]
		if ch < '0' || ch > '9' {
			return 0
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

// MatchesDiscoverSSID checks whether a NODES entry matches the configured Threads discovery SSID
// and optional alias prefix.
func MatchesDiscoverSSID(entry transport.NodeEntry, localNode, advertiseDialCall string, discoverSSID int, aliasPrefix string) bool {
	if discoverSSID <= 0 {
		return false
	}
	c := model.NormalizeCall(entry.Call)
	local := model.NormalizeCall(localNode)
	adv := model.NormalizeCall(advertiseDialCall)
	if c == "" || c == local {
		return false
	}
	// Never discover our own advertised application SSID (e.g. WA2M-5), even if a neighbor
	// reflects it back to us in a NetROM NODES broadcast!
	if adv != "" && c == adv {
		return false
	}
	// Ignore our own local application SSID (same base callsign with no remote next-hop or via self),
	// while still allowing two distinct nodes operated by the same ham (e.g. N2IRZ-2 and N2IRZ-3) to discover each other.
	via := model.NormalizeCall(entry.Via)
	if model.BaseCall(c) == model.BaseCall(local) && (via == "" || via == local) {
		return false
	}
	if callSSID(c) != discoverSSID {
		return false
	}
	if aliasPrefix != "" {
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(entry.Alias)), strings.ToUpper(strings.TrimSpace(aliasPrefix))) {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeysBool(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
