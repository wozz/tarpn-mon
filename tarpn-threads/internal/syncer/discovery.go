package syncer

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"sort"
	"time"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/store"
	"tarpn-threads/internal/transport"
)

const (
	DiscoveryModeAuto   = "auto"
	DiscoveryModeStatic = "static"
)

// DiscoveryMode returns the active routing mode ("auto" or "static").
func (s *Syncer) DiscoveryMode() string {
	return s.opts.DiscoveryMode
}

// Topology returns the most recently queried local LinBPQ ROUTES/NODES snapshot (0 RF TX).
func (s *Syncer) Topology() transport.TopologySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastTopo
}

// RefreshTopologyNow queries local LinBPQ ROUTES/NODES immediately (0 RF TX) and reconciles overlay peers.
func (s *Syncer) RefreshTopologyNow(ctx context.Context) (transport.TopologySnapshot, error) {
	tp, ok := s.transport.(transport.TopologyProvider)
	if !ok {
		return s.Topology(), nil
	}
	topo, err := tp.QueryTopology(ctx)
	if err != nil {
		return s.Topology(), err
	}
	s.mu.Lock()
	s.lastTopo = topo
	s.mu.Unlock()
	if s.opts.DiscoveryMode == DiscoveryModeAuto {
		s.reconcileTopology()
	}
	return topo, nil
}

// AddManualPeer adds a seed/manual peer in auto mode, persists it, and immediately reconciles + syncs.
func (s *Syncer) AddManualPeer(cfg transport.PeerConfig) error {
	if s.opts.DiscoveryMode == DiscoveryModeStatic {
		return fmt.Errorf("discovery mode is static; edit config.json to manage peers")
	}
	cfg = cfg.Normalized()
	if cfg.Call == "" {
		return fmt.Errorf("peer callsign is required")
	}
	if cfg.Call == s.store.LocalNode() {
		return fmt.Errorf("cannot add local node %s as peer", cfg.Call)
	}
	dialCall := cfg.DialCall
	if dialCall == cfg.Call && !cfg.DirectConnect {
		dialCall = ""
	}
	rec := store.KnownPeerRecord{
		PeerNode:      cfg.Call,
		DialCall:      dialCall,
		DirectConnect: cfg.DirectConnect,
		Command:       cfg.Command,
		Source:        "manual",
		AddedAt:       time.Now().Unix(),
	}
	if err := s.store.UpsertKnownPeer(rec); err != nil {
		return err
	}
	s.reconcileTopology()
	s.TriggerSync(cfg.Call)
	return nil
}

// RemovePeer deletes a peer from the persisted known_peers table in auto mode and reconciles.
func (s *Syncer) RemovePeer(call string) error {
	if s.opts.DiscoveryMode == DiscoveryModeStatic {
		return fmt.Errorf("discovery mode is static; edit config.json to manage peers")
	}
	call = model.NormalizeCall(call)
	if call == "" {
		return fmt.Errorf("peer callsign is required")
	}
	if err := s.store.DeleteKnownPeer(call); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.staticSeeds, call)
	if pr, ok := s.peers[call]; ok {
		if pr.retryTimer != nil {
			pr.retryTimer.Stop()
			pr.retryTimer = nil
		}
		if pr.glareTimer != nil {
			pr.glareTimer.Stop()
			pr.glareTimer = nil
		}
		if pr.outboundCancel != nil {
			pr.outboundCancel()
		}
		delete(s.peers, call)
		s.rebuildPeerListLocked()
	}
	s.mu.Unlock()
	s.reconcileTopology()
	return nil
}

// ProbeDirectNeighborsNow clears negative probe caches for direct RF neighbors and schedules probes.
func (s *Syncer) ProbeDirectNeighborsNow() error {
	if s.opts.DiscoveryMode == DiscoveryModeStatic {
		return fmt.Errorf("discovery mode is static")
	}
	s.mu.Lock()
	routes := append([]transport.RouteEntry(nil), s.lastTopo.Routes...)
	s.mu.Unlock()
	for _, r := range routes {
		if s.store.IsPeerUnsupported(r.Call, time.Now().Unix()) {
			_ = s.store.DeleteKnownPeer(r.Call)
		}
	}
	s.reconcileTopology()
	return nil
}

func (s *Syncer) discoveryLoop(ctx context.Context) {
	// Brief startup settle so LinBPQ / MemNetwork listeners are ready.
	settle := 1500 * time.Millisecond
	if s.opts.InitialBackoff < time.Second {
		settle = 20 * time.Millisecond
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(settle):
	}

	s.refreshAndReconcile(ctx)

	interval := s.opts.TopologyInterval
	if interval <= 0 {
		interval = 60 * time.Second
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()

	minTriggerGap := 5 * time.Second
	if s.opts.InitialBackoff < time.Second {
		minTriggerGap = 50 * time.Millisecond
	}
	lastRefresh := time.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			lastRefresh = time.Now()
			s.refreshAndReconcile(ctx)
		case <-s.topoTriggerCh:
			if time.Since(lastRefresh) < minTriggerGap {
				continue
			}
			lastRefresh = time.Now()
			s.refreshAndReconcile(ctx)
		}
	}
}

func (s *Syncer) refreshAndReconcile(ctx context.Context) {
	hasTopoProvider := false
	gotValidTopo := false
	if tp, ok := s.transport.(transport.TopologyProvider); ok {
		hasTopoProvider = true
		qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		topo, err := tp.QueryTopology(qctx)
		cancel()
		if err != nil {
			s.log.Warn("local LinBPQ topology query failed", "err", err)
		} else {
			gotValidTopo = true
			s.mu.Lock()
			// Never wipe a known non-empty route table with an unexpectedly empty snapshot.
			if len(topo.Routes) > 0 || len(s.lastTopo.Routes) == 0 {
				s.lastTopo = topo
			} else if len(topo.Nodes) > 0 {
				s.lastTopo.Nodes = topo.Nodes
				s.lastTopo.At = topo.At
			}
			s.mu.Unlock()
		}
	}
	if !hasTopoProvider || gotValidTopo {
		s.maybeEmitLocalAnnouncement()
	}
	s.reconcileTopology()
}

// maybeEmitLocalAnnouncement posts a KindNodeAnnounce control record only on first boot or
// when our direct 1-hop RF neighbor list or advertised dial target changes.
func (s *Syncer) maybeEmitLocalAnnouncement() {
	if s.opts.DiscoveryMode != DiscoveryModeAuto {
		return
	}
	s.mu.Lock()
	routes := append([]transport.RouteEntry(nil), s.lastTopo.Routes...)
	s.mu.Unlock()

	localNode := s.store.LocalNode()
	nbrs := make([]string, 0, len(routes))
	for _, r := range routes {
		c := model.NormalizeCall(r.Call)
		if c != "" && c != localNode {
			nbrs = append(nbrs, c)
		}
	}
	desired := model.NodeAnnouncement{
		DialCall:      s.opts.AdvertiseDialCall,
		DirectConnect: s.opts.AdvertiseDirect,
		Neighbors:     nbrs,
	}.Normalized()

	anns, err := s.store.NodeAnnouncements()
	if err != nil {
		return
	}
	if prev, ok := anns[localNode]; ok {
		if prev.Announcement.Equal(desired) {
			return // Unchanged — 0 bytes!
		}
		// Never flap a previously non-empty neighbor list down to empty due to a transient glitch.
		if len(prev.Announcement.Neighbors) > 0 && len(desired.Neighbors) == 0 {
			return
		}
	} else if len(desired.Neighbors) == 0 && desired.DialCall == "" {
		// Wait until at least one RF route is visible before emitting our very first announcement.
		if _, hasTP := s.transport.(transport.TopologyProvider); hasTP {
			return
		}
	}
	body, err := model.EncodeNodeAnnouncement(desired)
	if err != nil {
		s.log.Warn("failed to encode node announcement", "err", err)
		return
	}
	msg, err := s.store.CreateLocalMessage(model.BaseCall(localNode), body, "", nil, nil, model.KindNodeAnnounce, nil)
	if err != nil {
		s.log.Warn("failed to store node announcement", "err", err)
		return
	}
	s.log.Info("emitted KindNodeAnnounce", "node", localNode, "dial", desired.DialCall, "neighbors", desired.Neighbors)
	s.emitNewMessages([]model.Message{msg})
	s.notifyPeersOfNewData("", 0)
}

// reconcileTopology merges all known Threads peer sources, runs ComputeOverlayPlan, updates peerRuntimes,
// and optionally schedules one-shot probes for unconfirmed direct RF neighbors.
func (s *Syncer) reconcileTopology() {
	if s.opts.DiscoveryMode != DiscoveryModeAuto {
		return
	}
	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}

	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()

	now := time.Now().Unix()
	localNode := s.store.LocalNode()

	s.mu.Lock()
	topo := s.lastTopo
	staticSeeds := make(map[string]transport.PeerConfig, len(s.staticSeeds))
	for k, v := range s.staticSeeds {
		staticSeeds[k] = v
	}
	unhealthy := make(map[string]UnhealthyKind)
	for call, pr := range s.peers {
		if pr.role != PeerRoleProbe && pr.consecFails >= s.opts.UnhealthyAfterFails {
			kind := pr.lastFailKind
			if kind == UnhealthyNone {
				kind = UnhealthyRF
			}
			unhealthy[call] = kind
		}
	}
	s.mu.Unlock()

	known := make(map[string]KnownPeerInfo)

	// 1. Seed peers from config.json (when explicitly combined with discovery.mode = "auto").
	for call, p := range staticSeeds {
		if call == localNode {
			continue
		}
		known[call] = KnownPeerInfo{
			Call:          call,
			DialCall:      p.DialCall,
			DirectConnect: p.DirectConnect,
			Command:       p.Command,
			Source:        "manual",
			DirectAddr:    p.DirectAddr,
		}
	}

	// Load in-band KindNodeAnnounce gossip records up front so we can resolve and deduplicate
	// any temporary -5 application-SSID alias peers (e.g. WA2M-5 -> WA2M-2) before planning.
	anns, _ := s.store.NodeAnnouncements()
	advDial := model.NormalizeCall(s.opts.AdvertiseDialCall)

	aliasOwners := make(map[string]string)
	for node, rec := range anns {
		n := model.NormalizeCall(node)
		dc := model.NormalizeCall(rec.Announcement.DialCall)
		if n != "" && dc != "" && dc != n {
			aliasOwners[dc] = n
		}
	}

	// 2. Persisted known_peers from SQLite (manual, inbound, nodes, gossip, probe).
	var purgePeers []string
	if recs, err := s.store.ListKnownPeers(); err == nil {
		// First pass: learn dial_call -> canonical peer mappings from existing known_peers
		// and check if any persisted -5 SSID entry can now resolve to a canonical parent node.
		for _, r := range recs {
			if r.Source == "unsupported" || r.PeerNode == localNode {
				continue
			}
			dc := model.NormalizeCall(r.DialCall)
			if dc != "" && dc != r.PeerNode && dc != advDial {
				if _, exists := aliasOwners[dc]; !exists {
					aliasOwners[dc] = r.PeerNode
				}
			}
			if s.opts.DiscoverSSID > 0 && callSSID(r.PeerNode) == s.opts.DiscoverSSID {
				if _, exists := aliasOwners[r.PeerNode]; !exists {
					ne := transport.NodeEntry{Call: r.PeerNode}
					for _, tn := range topo.Nodes {
						if model.NormalizeCall(tn.Call) == r.PeerNode {
							ne = tn
							break
						}
					}
					if resolved := ResolveCanonicalNodeForSSID(ne, topo, anns, s.opts.DiscoverSSID); resolved != "" && resolved != r.PeerNode && resolved != localNode {
						aliasOwners[r.PeerNode] = resolved
					}
				}
			}
		}

		for _, r := range recs {
			if r.PeerNode == localNode || (advDial != "" && model.NormalizeCall(r.DialCall) == advDial) {
				_ = s.store.DeleteKnownPeer(r.PeerNode)
				purgePeers = append(purgePeers, r.PeerNode)
				s.log.Info("removed self-referencing peer from known_peers", "peer", r.PeerNode, "dial", r.DialCall)
				continue
			}
			if r.NotSupportedUntil > now && r.Source == "unsupported" {
				continue
			}
			if r.Source == "unsupported" {
				continue
			}
			if owner, isAlias := aliasOwners[r.PeerNode]; isAlias && owner != "" && owner != r.PeerNode {
				_ = s.store.DeleteKnownPeer(r.PeerNode)
				purgePeers = append(purgePeers, r.PeerNode)
				s.log.Info("removed duplicate dial-alias peer from known_peers", "alias", r.PeerNode, "canonical", owner)
				if owner != localNode {
					if cur, exists := known[owner]; !exists {
						known[owner] = KnownPeerInfo{
							Call:          owner,
							DialCall:      r.PeerNode,
							DirectConnect: true,
							Command:       r.Command,
							Source:        r.Source,
						}
						_ = s.store.UpsertKnownPeer(store.KnownPeerRecord{
							PeerNode:      owner,
							DialCall:      r.PeerNode,
							DirectConnect: true,
							Command:       r.Command,
							Source:        r.Source,
							AddedAt:       now,
						})
					} else if cur.DialCall == "" {
						cur.DialCall = r.PeerNode
						cur.DirectConnect = true
						known[owner] = cur
					}
				}
				continue
			}
			if _, exists := known[r.PeerNode]; !exists {
				known[r.PeerNode] = KnownPeerInfo{
					Call:          r.PeerNode,
					DialCall:      r.DialCall,
					DirectConnect: r.DirectConnect,
					Command:       r.Command,
					Source:        r.Source,
				}
			}
		}
	}

	// 3. In-band KindNodeAnnounce gossip records.
	for node, rec := range anns {
		if node == localNode {
			continue
		}
		info, exists := known[node]
		if !exists {
			info = KnownPeerInfo{
				Call:    node,
				Source:  "gossip",
				Command: "TCHAT",
			}
		}
		if rec.Announcement.DialCall != "" {
			info.DialCall = rec.Announcement.DialCall
			info.DirectConnect = rec.Announcement.DirectConnect
		}
		if rec.Announcement.Command != "" {
			info.Command = rec.Announcement.Command
		}
		known[node] = info
		if !exists {
			_ = s.store.UpsertKnownPeer(store.KnownPeerRecord{
				PeerNode:      node,
				DialCall:      info.DialCall,
				DirectConnect: info.DirectConnect,
				Command:       info.Command,
				Source:        "gossip",
				AddedAt:       now,
			})
		}
	}

	// 4. LinBPQ NODES routable SSID discovery (e.g. WA2M-5 / TEST7-5) — 0 RF TX!
	if s.opts.DiscoverSSID > 0 {
		for _, ne := range topo.Nodes {
			if !MatchesDiscoverSSID(ne, localNode, advDial, s.opts.DiscoverSSID, s.opts.DiscoverAliasPrefix) {
				continue
			}
			if s.store.IsPeerUnsupported(ne.Call, now) {
				continue
			}
			canonical := ResolveCanonicalNodeForSSID(ne, topo, anns, s.opts.DiscoverSSID)
			if canonical == localNode {
				continue
			}
			// Extra guard against reflected self-SSID when advertise_dial_call wasn't configured:
			// if the discovered -5 shares our base callsign, require a distinct remote parent node
			// in NODES/ROUTES rather than falling back to the -5 itself.
			if model.BaseCall(ne.Call) == model.BaseCall(localNode) && canonical == model.NormalizeCall(ne.Call) {
				continue
			}
			if s.store.IsPeerUnsupported(canonical, now) {
				continue
			}
			info, exists := known[canonical]
			if !exists {
				info = KnownPeerInfo{
					Call:          canonical,
					DialCall:      ne.Call,
					DirectConnect: true,
					Source:        "nodes",
				}
				known[canonical] = info
				_ = s.store.UpsertKnownPeer(store.KnownPeerRecord{
					PeerNode:      canonical,
					DialCall:      ne.Call,
					DirectConnect: true,
					Source:        "nodes",
					AddedAt:       now,
				})
				s.log.Info("discovered Threads peer from local NODES table", "node", canonical, "dial", ne.Call, "alias", ne.Alias, "via", ne.Via, "qual", ne.Quality)
			} else if info.DialCall == "" {
				info.DialCall = ne.Call
				info.DirectConnect = true
				known[canonical] = info
			}
		}
	}

	// 5. Run least-hop overlay pruner (pure local calculation, 0 RF TX).
	plan := ComputeOverlayPlan(localNode, topo, known, anns, unhealthy)

	type dialTask struct {
		call  string
		delay time.Duration
	}
	var toSchedule []dialTask

	s.mu.Lock()
	for _, call := range purgePeers {
		if pr, ok := s.peers[call]; ok {
			if pr.retryTimer != nil {
				pr.retryTimer.Stop()
				pr.retryTimer = nil
			}
			if pr.glareTimer != nil {
				pr.glareTimer.Stop()
				pr.glareTimer = nil
			}
			if pr.outboundCancel != nil {
				pr.outboundCancel()
			}
			delete(s.peers, call)
		}
	}
	for call, dec := range plan {
		pr, exists := s.peers[call]
		if !exists {
			pr = &peerRuntime{
				cfg:       dec.Config,
				role:      dec.Role,
				source:    dec.Source,
				coveredBy: dec.CoveredBy,
				quality:   dec.Quality,
				nudgeCh:   make(chan struct{}, 1),
				backoff:   s.opts.InitialBackoff,
			}
			s.peers[call] = pr
			if dec.Role == PeerRoleActive {
				toSchedule = append(toSchedule, dialTask{
					call:  call,
					delay: s.discoveryDialDelay(call, dec),
				})
			}
			continue
		}

		prevRole := pr.role
		pr.cfg = dec.Config
		pr.role = dec.Role
		if dec.Source != "" {
			pr.source = dec.Source
		}
		pr.coveredBy = dec.CoveredBy
		pr.quality = dec.Quality

		if prevRole != PeerRoleStandby && dec.Role == PeerRoleStandby {
			// Demoted to standby: stop scheduled retries/glare timers; let any active session finish politely.
			if pr.retryTimer != nil {
				pr.retryTimer.Stop()
				pr.retryTimer = nil
			}
			if pr.glareTimer != nil {
				pr.glareTimer.Stop()
				pr.glareTimer = nil
			}
			s.log.Info("demoted multi-hop peer to standby", "peer", call, "covered_by", dec.CoveredBy)
		} else if (prevRole == PeerRoleStandby || prevRole == PeerRoleProbe) && dec.Role == PeerRoleActive {
			s.log.Info("promoted peer to active", "peer", call, "mode", dec.Config.Mode, "port", dec.Config.Port, "dial", dec.Config.DialCall)
			pr.backoff = s.opts.InitialBackoff
			toSchedule = append(toSchedule, dialTask{
				call:  call,
				delay: s.discoveryDialDelay(call, dec),
			})
		}
	}

	// 6. Optional one-shot direct RF neighbor probing for unknown 1-hop ROUTES neighbors.
	if s.opts.probeDirectEnabled() {
		for _, r := range topo.Routes {
			c := model.NormalizeCall(r.Call)
			if c == "" || c == localNode {
				continue
			}
			if _, isKnown := plan[c]; isKnown {
				continue
			}
			if _, exists := s.peers[c]; exists {
				continue
			}
			if s.store.IsPeerUnsupported(c, now) {
				continue
			}
			pr := &peerRuntime{
				cfg: transport.PeerConfig{
					Call:    c,
					Mode:    "l2",
					Port:    r.Port,
					Command: "TCHAT",
				}.Normalized(),
				role:    PeerRoleProbe,
				source:  "probe",
				quality: r.Quality,
				nudgeCh: make(chan struct{}, 1),
				backoff: s.opts.InitialBackoff,
			}
			s.peers[c] = pr
			s.log.Info("scheduling one-shot TCHAT probe for direct RF neighbor", "neighbor", c, "port", r.Port)
			delay := time.Duration(100+rand.Intn(300)) * time.Millisecond
			if localNode > c && s.opts.GlareDelay > 0 {
				delay = s.opts.GlareDelay
			}
			toSchedule = append(toSchedule, dialTask{call: c, delay: delay})
		}
	}

	s.rebuildPeerListLocked()
	s.mu.Unlock()

	for _, t := range toSchedule {
		_ = s.store.MarkPeerDirty(t.call, true)
		s.scheduleOutbound(t.call, t.delay, false)
	}
}

func (s *Syncer) discoveryDialDelay(call string, dec OverlayDecision) time.Duration {
	if s.opts.InitialBackoff < time.Second {
		// Fast unit-test timing.
		if s.store.LocalNode() > call && s.opts.GlareDelay > 0 {
			return s.opts.GlareDelay
		}
		return time.Duration(15+rand.Intn(25)) * time.Millisecond
	}
	// Direct L2 neighbors dial promptly (with normal glare tie-break).
	if dec.Config.Mode == "l2" {
		if s.store.LocalNode() > call && s.opts.GlareDelay > 0 {
			return s.opts.GlareDelay
		}
		return time.Duration(200+rand.Intn(500)) * time.Millisecond
	}
	// Multi-hop NetROM peers: closer (higher-quality) nodes dial slightly earlier so direct neighbors
	// have time to gossip and avoid a multi-hop thundering herd on slow links.
	extra := time.Duration(0)
	if dec.Quality > 0 && dec.Quality < 255 {
		sec := (255 - dec.Quality) / 25
		if sec > 10 {
			sec = 10
		}
		extra = time.Duration(sec) * time.Second
	}
	delay := time.Duration(500+rand.Intn(1000))*time.Millisecond + extra
	if s.store.LocalNode() > call && s.opts.GlareDelay > 0 {
		delay += s.opts.GlareDelay / 2
	}
	return delay
}

func (s *Syncer) onProbeResult(call string, succeeded bool, dialSucceeded bool, probeErr error) {
	now := time.Now().Unix()
	if succeeded {
		_ = s.store.UpsertKnownPeer(store.KnownPeerRecord{
			PeerNode: call,
			Command:  "TCHAT",
			Source:   "probe",
			AddedAt:  now,
		})
		s.log.Info("direct RF neighbor confirmed tarpn-threads support", "peer", call)
		go s.reconcileTopology()
		return
	}

	ttl := s.opts.NegativeCacheTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	// Only shorten the negative cache TTL to 15m if the RF link itself failed/timed out before
	// confirming whether the remote node speaks tarpn-threads.
	// If LinBPQ explicitly rejected TCHAT (ErrAppUnavailable) OR TCHAT connected and closed cleanly
	// with EOF / non-Threads output (stock TARPN without tarpn-threads), keep the full 24h TTL!
	rfTransient := false
	if !dialSucceeded {
		if !errors.Is(probeErr, transport.ErrAppUnavailable) {
			rfTransient = true
		}
	} else if probeErr != nil {
		var netErr net.Error
		if errors.Is(probeErr, context.DeadlineExceeded) ||
			errors.Is(probeErr, context.Canceled) ||
			(errors.As(probeErr, &netErr) && netErr.Timeout()) {
			rfTransient = true
		}
	}
	if rfTransient && ttl > 15*time.Minute {
		ttl = 15 * time.Minute
	}
	_ = s.store.MarkPeerUnsupported(call, now+int64(ttl.Seconds()))
	s.log.Info("direct RF neighbor does not support tarpn-threads; cached negative result", "neighbor", call, "ttl", ttl, "err", probeErr)

	s.mu.Lock()
	if pr, ok := s.peers[call]; ok && pr.role == PeerRoleProbe && !pr.active {
		delete(s.peers, call)
		s.rebuildPeerListLocked()
	}
	s.mu.Unlock()
}

func (s *Syncer) onRemoteIdentityLearned(dialedPeer, actualNode string, cfg transport.PeerConfig) {
	actualNode = model.NormalizeCall(actualNode)
	if s.opts.DiscoveryMode != DiscoveryModeAuto || actualNode == "" || actualNode == s.store.LocalNode() {
		return
	}
	if actualNode == dialedPeer {
		return
	}
	_ = s.store.UpsertKnownPeer(store.KnownPeerRecord{
		PeerNode:      actualNode,
		DialCall:      cfg.DialCall,
		DirectConnect: cfg.DirectConnect,
		Command:       cfg.Command,
		Source:        "nodes",
		AddedAt:       time.Now().Unix(),
	})
	// Clean up temporary alias peer entry if we had dialed by SSID before knowing canonical node call.
	_ = s.store.DeleteKnownPeer(dialedPeer)
	s.mu.Lock()
	if pr, ok := s.peers[dialedPeer]; ok && !pr.active {
		delete(s.peers, dialedPeer)
		s.rebuildPeerListLocked()
	}
	s.mu.Unlock()
	go s.reconcileTopology()
}

func (s *Syncer) registerInboundPeer(peerCall string) *peerRuntime {
	peerCall = model.NormalizeCall(peerCall)
	now := time.Now().Unix()
	_ = s.store.UpsertKnownPeer(store.KnownPeerRecord{
		PeerNode: peerCall,
		Command:  "TCHAT",
		Source:   "inbound",
		AddedAt:  now,
	})
	s.mu.Lock()
	pr, ok := s.peers[peerCall]
	if !ok {
		pr = &peerRuntime{
			cfg:     transport.PeerConfig{Call: peerCall}.Normalized(),
			role:    PeerRoleActive,
			source:  "inbound",
			nudgeCh: make(chan struct{}, 1),
			backoff: s.opts.InitialBackoff,
		}
		s.peers[peerCall] = pr
		s.rebuildPeerListLocked()
	} else if pr.role == PeerRoleProbe {
		pr.role = PeerRoleActive
		pr.source = "inbound"
	}
	s.mu.Unlock()
	s.log.Info("auto-registered inbound Threads peer", "peer", peerCall)
	return pr
}

func (s *Syncer) rebuildPeerListLocked() {
	list := make([]string, 0, len(s.peers))
	for call := range s.peers {
		list = append(list, call)
	}
	sort.Strings(list)
	s.peerList = list
}

func (s *Syncer) triggerTopologyRefresh() {
	if s.opts.DiscoveryMode != DiscoveryModeAuto || s.topoTriggerCh == nil {
		return
	}
	select {
	case s.topoTriggerCh <- struct{}{}:
	default:
	}
}
