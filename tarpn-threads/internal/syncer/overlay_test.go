package syncer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/store"
	"tarpn-threads/internal/transport"
)

func TestComputeOverlayPlanUserChainAndFailover(t *testing.T) {
	// Topology: NODE1-2 (T) -- NODE2-2 (T) -- NODE3-2 (stock, no threads) -- WA2M-2 (T, advertises WA2M-5)
	anns := map[string]store.NodeAnnounceRecord{
		"NODE1-2": {Node: "NODE1-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"NODE2-2"}}},
		"NODE2-2": {Node: "NODE2-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"NODE1-2", "NODE3-2"}}},
		"WA2M-2":  {Node: "WA2M-2", Announcement: model.NodeAnnouncement{DialCall: "WA2M-5", DirectConnect: true, Neighbors: []string{"NODE3-2"}}},
	}
	knownAll := map[string]KnownPeerInfo{
		"NODE1-2": {Call: "NODE1-2", Source: "gossip"},
		"NODE2-2": {Call: "NODE2-2", Source: "gossip"},
		"WA2M-2":  {Call: "WA2M-2", DialCall: "WA2M-5", DirectConnect: true, Source: "nodes"},
	}

	// 1. From NODE1-2: NODE2-2 active L2 p4 (testing NPA port 4!), WA2M-2 standby via NODE2-2.
	topo1 := transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "NODE2-2", Port: 4, Quality: 200}},
		Nodes: []transport.NodeEntry{
			{Call: "NODE2-2", Alias: "NODE2", Via: "NODE2-2", Port: 4, Quality: 200},
			{Call: "NODE3-2", Alias: "NODE3", Via: "NODE2-2", Port: 4, Quality: 170},
			{Call: "WA2M-2", Alias: "MIKE", Via: "NODE2-2", Port: 4, Quality: 130},
			{Call: "WA2M-5", Alias: "THWA2M", Via: "NODE2-2", Port: 4, Quality: 130},
		},
	}
	plan1 := ComputeOverlayPlan("NODE1-2", topo1, knownAll, anns, nil)
	if plan1["NODE2-2"].Role != PeerRoleActive || plan1["NODE2-2"].Config.Mode != "l2" || plan1["NODE2-2"].Config.Port != 4 {
		t.Fatalf("NODE1-2 expected NODE2-2 active L2 p4, got %+v", plan1["NODE2-2"])
	}
	if plan1["WA2M-2"].Role != PeerRoleStandby || plan1["WA2M-2"].CoveredBy != "NODE2-2" {
		t.Fatalf("NODE1-2 expected WA2M-2 standby via NODE2-2, got %+v", plan1["WA2M-2"])
	}

	// 2. From NODE2-2: NODE1-2 active L2 p1, WA2M-2 active NetROM direct WA2M-5 (traversing stock NODE3-2).
	topo2 := transport.TopologySnapshot{
		Routes: []transport.RouteEntry{
			{Call: "NODE1-2", Port: 1, Quality: 200},
			{Call: "NODE3-2", Port: 2, Quality: 200},
		},
		Nodes: []transport.NodeEntry{
			{Call: "WA2M-5", Alias: "THWA2M", Via: "NODE3-2", Port: 2, Quality: 170},
		},
	}
	plan2 := ComputeOverlayPlan("NODE2-2", topo2, knownAll, anns, nil)
	if plan2["NODE1-2"].Role != PeerRoleActive || plan2["NODE1-2"].Config.Port != 1 {
		t.Fatalf("NODE2-2 expected NODE1-2 active L2 p1, got %+v", plan2["NODE1-2"])
	}
	if plan2["WA2M-2"].Role != PeerRoleActive || plan2["WA2M-2"].Config.DialCall != "WA2M-5" || !plan2["WA2M-2"].Config.DirectConnect {
		t.Fatalf("NODE2-2 expected WA2M-2 active direct WA2M-5, got %+v", plan2["WA2M-2"])
	}

	// 3. From WA2M-2: NODE2-2 active NetROM, NODE1-2 standby via NODE2-2!
	topoW := transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "NODE3-2", Port: 1, Quality: 200}},
		Nodes: []transport.NodeEntry{
			{Call: "NODE2-2", Alias: "NODE2", Via: "NODE3-2", Port: 1, Quality: 170},
			{Call: "NODE1-2", Alias: "NODE1", Via: "NODE3-2", Port: 1, Quality: 130},
		},
	}
	planW := ComputeOverlayPlan("WA2M-2", topoW, knownAll, anns, nil)
	if planW["NODE2-2"].Role != PeerRoleActive {
		t.Fatalf("WA2M-2 expected NODE2-2 active, got %+v", planW["NODE2-2"])
	}
	if planW["NODE1-2"].Role != PeerRoleStandby || planW["NODE1-2"].CoveredBy != "NODE2-2" {
		t.Fatalf("WA2M-2 expected NODE1-2 standby via NODE2-2, got %+v", planW["NODE1-2"])
	}

	// 4. Failover: if NODE2-2 daemon goes unhealthy, both NODE1-2 and WA2M-2 promote their standby link!
	unhealthy := map[string]bool{"NODE2-2": true}
	plan1Fail := ComputeOverlayPlan("NODE1-2", topo1, knownAll, anns, unhealthy)
	if plan1Fail["WA2M-2"].Role != PeerRoleActive {
		t.Fatalf("NODE1-2 expected WA2M-2 promoted to active on NODE2-2 failure, got %+v", plan1Fail["WA2M-2"])
	}
	planWFail := ComputeOverlayPlan("WA2M-2", topoW, knownAll, anns, unhealthy)
	if planWFail["NODE1-2"].Role != PeerRoleActive {
		t.Fatalf("WA2M-2 expected NODE1-2 promoted to active on NODE2-2 failure, got %+v", planWFail["NODE1-2"])
	}
}

func TestComputeOverlayPlanTwoLegacyHopsAndYBranch(t *testing.T) {
	// WA2M-2 -- LEGACYB -- LEGACYA -- NODE2-2 (T) -- NODE1-2 (T)
	//                               \-- NODE4-2 (T)
	anns := map[string]store.NodeAnnounceRecord{
		"NODE1-2": {Node: "NODE1-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"NODE2-2"}}},
		"NODE2-2": {Node: "NODE2-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"NODE1-2", "LEGACYA-2"}}},
		"NODE4-2": {Node: "NODE4-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"LEGACYA-2"}}},
		"WA2M-2":  {Node: "WA2M-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"LEGACYB-2"}}},
	}
	known := map[string]KnownPeerInfo{
		"NODE1-2": {Call: "NODE1-2", Source: "gossip"},
		"NODE2-2": {Call: "NODE2-2", Source: "gossip"},
		"NODE4-2": {Call: "NODE4-2", Source: "gossip"},
	}
	topoW := transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "LEGACYB-2", Port: 1, Quality: 200}},
		Nodes: []transport.NodeEntry{
			{Call: "NODE2-2", Via: "LEGACYB-2", Port: 1, Quality: 150},
			{Call: "NODE4-2", Via: "LEGACYB-2", Port: 1, Quality: 150},
			{Call: "NODE1-2", Via: "LEGACYB-2", Port: 1, Quality: 110},
		},
	}
	plan := ComputeOverlayPlan("WA2M-2", topoW, known, anns, nil)
	if plan["NODE2-2"].Role != PeerRoleActive || plan["NODE4-2"].Role != PeerRoleActive {
		t.Fatalf("expected both Y-branch gateways NODE2-2 and NODE4-2 active, got node2=%+v node4=%+v", plan["NODE2-2"], plan["NODE4-2"])
	}
	if plan["NODE1-2"].Role != PeerRoleStandby || plan["NODE1-2"].CoveredBy != "NODE2-2" {
		t.Fatalf("expected NODE1-2 pruned behind NODE2-2 even across 2 legacy hops, got %+v", plan["NODE1-2"])
	}
}

func TestAutoDiscoverySSIDBootstrapAndLeastHopConvergence(t *testing.T) {
	// Zero static peers configured anywhere!
	// Topology: NODE1-2 (T) -- NODE2-2 (T) -- NODE3-2 (stock) -- WA2M-2 (T, advertises WA2M-5).
	// Even with ProbeDirectNeighbors=false, NODE1-2 and NODE2-2 discover WA2M-5 from NODES,
	// exchange KindNodeAnnounce, and automatically converge to least-hop syncing:
	//   NODE1-2 <-> NODE2-2 <-> WA2M-2 (with NODE1-2 <-> WA2M-2 demoted to standby!).
	net := transport.NewMemNetwork()
	net.RegisterAlias("WA2M-5", "WA2M-2")

	net.SetTopology("NODE1-2", transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "NODE2-2", Port: 1, Quality: 200}},
		Nodes: []transport.NodeEntry{
			{Call: "NODE2-2", Alias: "NODE2", Via: "NODE2-2", Port: 1, Quality: 200},
			{Call: "WA2M-2", Alias: "MIKE", Via: "NODE2-2", Port: 1, Quality: 130},
			{Call: "WA2M-5", Alias: "THWA2M", Via: "NODE2-2", Port: 1, Quality: 130},
		},
	})
	net.SetTopology("NODE2-2", transport.TopologySnapshot{
		Routes: []transport.RouteEntry{
			{Call: "NODE1-2", Port: 1, Quality: 200},
			{Call: "NODE3-2", Port: 2, Quality: 200},
		},
		Nodes: []transport.NodeEntry{
			{Call: "NODE1-2", Alias: "NODE1", Via: "NODE1-2", Port: 1, Quality: 200},
			{Call: "WA2M-2", Alias: "MIKE", Via: "NODE3-2", Port: 2, Quality: 170},
			{Call: "WA2M-5", Alias: "THWA2M", Via: "NODE3-2", Port: 2, Quality: 170},
		},
	})
	net.SetTopology("WA2M-2", transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "NODE3-2", Port: 1, Quality: 200}},
		Nodes: []transport.NodeEntry{
			{Call: "NODE2-2", Alias: "NODE2", Via: "NODE3-2", Port: 1, Quality: 170},
			{Call: "NODE1-2", Alias: "NODE1", Via: "NODE3-2", Port: 1, Quality: 130},
		},
	})

	dir := t.TempDir()
	st1, _ := store.Open(filepath.Join(dir, "n1.db"), "NODE1-2")
	st2, _ := store.Open(filepath.Join(dir, "n2.db"), "NODE2-2")
	stW, _ := store.Open(filepath.Join(dir, "nw.db"), "WA2M-2")
	defer st1.Close()
	defer st2.Close()
	defer stW.Close()

	baseOpts := func(advDial string, advDirect bool) Options {
		return Options{
			DiscoveryMode:        DiscoveryModeAuto,
			AdvertiseDialCall:    advDial,
			AdvertiseDirect:      advDirect,
			DiscoverSSID:         5,
			ProbeDirectNeighbors: boolPtr(false),
			TopologyInterval:     200 * time.Millisecond,
			LingerDuration:       80 * time.Millisecond,
			RelayCoalesce:        20 * time.Millisecond,
			BatchPause:           5 * time.Millisecond,
			GlareDelay:           40 * time.Millisecond,
			InitialBackoff:       100 * time.Millisecond,
			MaxBackoff:           400 * time.Millisecond,
			ReadTimeout:          2 * time.Second,
			SyncOnStartup:        true,
		}
	}

	sy1 := New(st1, net.NodeTransport("NODE1-2"), nil, baseOpts("", false), nil)
	sy2 := New(st2, net.NodeTransport("NODE2-2"), nil, baseOpts("", false), nil)
	syW := New(stW, net.NodeTransport("WA2M-2"), nil, baseOpts("WA2M-5", true), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = sy1.Start(ctx)
	_ = sy2.Start(ctx)
	_ = syW.Start(ctx)
	defer sy1.Stop()
	defer sy2.Stop()
	defer syW.Stop()

	// Wait for all 3 nodes to exchange announcements and prune NODE1-2 <-> WA2M-2 to standby!
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		p1 := statusByCall(sy1.Status())
		pW := statusByCall(syW.Status())
		if p1["NODE2-2"].Role == PeerRoleActive &&
			p1["WA2M-2"].Role == PeerRoleStandby &&
			p1["WA2M-2"].CoveredBy == "NODE2-2" &&
			pW["NODE2-2"].Role == PeerRoleActive &&
			pW["NODE1-2"].Role == PeerRoleStandby &&
			pW["NODE1-2"].CoveredBy == "NODE2-2" &&
			!p1["WA2M-2"].Active && !pW["NODE1-2"].Active {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	p1 := statusByCall(sy1.Status())
	pW := statusByCall(syW.Status())
	if p1["NODE2-2"].Role != PeerRoleActive || p1["WA2M-2"].Role != PeerRoleStandby {
		t.Fatalf("NODE1-2 failed to converge to least-hop routing: %+v", p1)
	}
	if pW["NODE2-2"].Role != PeerRoleActive || pW["NODE1-2"].Role != PeerRoleStandby {
		t.Fatalf("WA2M-2 failed to converge to least-hop routing: %+v", pW)
	}

	// Snapshot direct NODE1-2 <-> WA2M-2 connects & bytes, then post a new chat message on NODE1-2.
	// Verify it reaches WA2M-2 strictly via NODE2-2 with ZERO direct NODE1-2 <-> WA2M-2 traffic!
	time.Sleep(150 * time.Millisecond)
	directBefore := net.Stats("NODE1-2", "WA2M-2").Connects.Load()
	bytesBefore := net.Stats("NODE1-2", "WA2M-2").BytesAtoB.Load() + net.Stats("NODE1-2", "WA2M-2").BytesBtoA.Load()

	if _, err := sy1.PostLocalMessage("NODE1", "least-hop test message!", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatalf("post failed: %v", err)
	}

	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		threads, _ := stW.ListThreads(20)
		if len(threads) == 1 && threads[0].Root != nil && threads[0].Root.Body == "least-hop test message!" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	threads, _ := stW.ListThreads(20)
	if len(threads) != 1 || threads[0].Root == nil || threads[0].Root.Body != "least-hop test message!" {
		t.Fatalf("expected message to reach WA2M-2 via NODE2-2, got threads=%+v", threads)
	}

	directAfter := net.Stats("NODE1-2", "WA2M-2").Connects.Load()
	bytesAfter := net.Stats("NODE1-2", "WA2M-2").BytesAtoB.Load() + net.Stats("NODE1-2", "WA2M-2").BytesBtoA.Load()
	if directAfter != directBefore || bytesAfter != bytesBefore {
		t.Fatalf("expected ZERO direct NODE1-2 <-> WA2M-2 traffic after pruning, got connects %d->%d bytes %d->%d",
			directBefore, directAfter, bytesBefore, bytesAfter)
	}
}

func TestStaticModeDisablesAutoDiscoveryAndAnnounce(t *testing.T) {
	net := transport.NewMemNetwork()
	net.RegisterAlias("WA2M-5", "WA2M-2")
	net.SetTopology("NODE1-2", transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "NODE2-2", Port: 1, Quality: 200}},
		Nodes:  []transport.NodeEntry{{Call: "WA2M-5", Alias: "THWA2M", Via: "NODE2-2", Port: 1, Quality: 150}},
	})

	dir := t.TempDir()
	st1, _ := store.Open(filepath.Join(dir, "s1.db"), "NODE1-2")
	defer st1.Close()

	sy1 := New(st1, net.NodeTransport("NODE1-2"), []transport.PeerConfig{
		{Call: "NODE2-2", Mode: "l2", Port: 1, Command: "TCHAT"},
	}, Options{
		DiscoveryMode:    DiscoveryModeStatic,
		TopologyInterval: 50 * time.Millisecond,
		InitialBackoff:   100 * time.Millisecond,
		SyncOnStartup:    false,
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = sy1.Start(ctx)
	defer sy1.Stop()

	time.Sleep(150 * time.Millisecond)

	if sy1.DiscoveryMode() != DiscoveryModeStatic {
		t.Fatalf("expected static mode, got %s", sy1.DiscoveryMode())
	}
	peers := sy1.Status()
	if len(peers) != 1 || peers[0].Call != "NODE2-2" || peers[0].Role != PeerRoleStatic {
		t.Fatalf("expected only static peer NODE2-2, got %+v", peers)
	}
	anns, _ := st1.NodeAnnouncements()
	if len(anns) != 0 {
		t.Fatalf("expected zero KindNodeAnnounce in static mode, got %+v", anns)
	}
	if err := sy1.AddManualPeer(transport.PeerConfig{Call: "WA2M-2"}); err == nil {
		t.Fatalf("expected AddManualPeer to fail in static mode")
	}
}

func statusByCall(list []PeerStatus) map[string]PeerStatus {
	out := make(map[string]PeerStatus, len(list))
	for _, p := range list {
		out[p.Call] = p
	}
	return out
}
