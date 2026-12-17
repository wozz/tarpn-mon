package syncer

import (
	"context"
	"fmt"
	"io"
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

	// 4. App-level failover: if NODE2-2's tarpn-threads app is down (while LinBPQ still routes),
	// both NODE1-2 and WA2M-2 promote their standby link!
	unhealthyApp := map[string]UnhealthyKind{"NODE2-2": UnhealthyApp}
	plan1Fail := ComputeOverlayPlan("NODE1-2", topo1, knownAll, anns, unhealthyApp)
	if plan1Fail["WA2M-2"].Role != PeerRoleActive {
		t.Fatalf("NODE1-2 expected WA2M-2 promoted to active on NODE2-2 app failure, got %+v", plan1Fail["WA2M-2"])
	}
	planWFail := ComputeOverlayPlan("WA2M-2", topoW, knownAll, anns, unhealthyApp)
	if planWFail["NODE1-2"].Role != PeerRoleActive {
		t.Fatalf("WA2M-2 expected NODE1-2 promoted to active on NODE2-2 app failure, got %+v", planWFail["NODE1-2"])
	}

	// 5. RF-level bottleneck protection: if NODE2-2 is failing on RF/timeout (UnhealthyRF),
	// NODE1-2 MUST NOT promote WA2M-2 (which only routes through NODE2-2), preventing congestion collapse!
	unhealthyRF := map[string]UnhealthyKind{"NODE2-2": UnhealthyRF}
	plan1RF := ComputeOverlayPlan("NODE1-2", topo1, knownAll, anns, unhealthyRF)
	if plan1RF["NODE2-2"].Role != PeerRoleActive {
		t.Fatalf("NODE1-2 expected direct neighbor NODE2-2 to stay active for backoff retries, got %+v", plan1RF["NODE2-2"])
	}
	if plan1RF["WA2M-2"].Role != PeerRoleStandby || plan1RF["WA2M-2"].CoveredBy != "NODE2-2" {
		t.Fatalf("NODE1-2 expected WA2M-2 to stay standby (via NODE2-2) when NODE2-2 has RF timeout, got %+v", plan1RF["WA2M-2"])
	}
	// Same from WA2M-2: NODE1-2 is only reachable behind NODE2-2, so it stays standby!
	planWRF := ComputeOverlayPlan("WA2M-2", topoW, knownAll, anns, unhealthyRF)
	if planWRF["NODE1-2"].Role != PeerRoleStandby || planWRF["NODE1-2"].CoveredBy != "NODE2-2" {
		t.Fatalf("WA2M-2 expected NODE1-2 to stay standby (via NODE2-2) when NODE2-2 has RF timeout, got %+v", planWRF["NODE1-2"])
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

func TestSyncHorizonNewNodeAndSevenDayCutoff(t *testing.T) {
	net := transport.NewMemNetwork()
	dir := t.TempDir()

	now := time.Now().Unix()
	day := int64(86400)

	// Existing node A has 3 months of history:
	//   - old display name (30d ago, latest LWW -> MUST sync to both new & returning nodes)
	//   - 5 ancient chat messages (14d ago -> MUST be skipped by both returning 7d node & new node)
	//   - 4 recent chat messages (2d ago -> MUST sync to returning 7d node, MUST be skipped by brand-new node!)
	stA, err := store.Open(filepath.Join(dir, "a.db"), "NODEA-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stA.Close()
	_ = stA.SetInstalledAt(0)

	seed := []model.Message{
		{ID: model.MsgID{Node: "NODEA-2", Epoch: 1, Seq: 1}, Author: "NODEA", CreatedAt: now - 30*day, Kind: model.KindSetName, Body: "Alice"},
	}
	for i := uint32(2); i <= 6; i++ {
		seed = append(seed, model.Message{
			ID:        model.MsgID{Node: "NODEA-2", Epoch: 1, Seq: i},
			Author:    "NODEA",
			CreatedAt: now - 14*day + int64(i),
			Kind:      model.KindChat,
			Body:      "Two week old chat message",
		})
	}
	for i := uint32(7); i <= 10; i++ {
		seed = append(seed, model.Message{
			ID:        model.MsgID{Node: "NODEA-2", Epoch: 1, Seq: i},
			Author:    "NODEA",
			CreatedAt: now - 2*day + int64(i),
			Kind:      model.KindChat,
			Body:      "Two day old chat message",
		})
	}
	if _, err := stA.InsertMessages(seed); err != nil {
		t.Fatal(err)
	}

	// Brand-new node B installs right now (installed_at = now, default initial_sync_lookback_sec = 0).
	stB, err := store.Open(filepath.Join(dir, "b.db"), "NODEB-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stB.Close()

	// Returning node C was installed 60 days ago and was offline for 3 weeks (default 7-day sync_max_age_sec).
	stC, err := store.Open(filepath.Join(dir, "c.db"), "NODEC-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stC.Close()
	_ = stC.SetInstalledAt(now - 60*day)

	fastOpts := func() Options {
		return Options{
			DiscoveryMode:          DiscoveryModeStatic,
			LingerDuration:         50 * time.Millisecond,
			RelayCoalesce:          15 * time.Millisecond,
			BatchPause:             5 * time.Millisecond,
			GlareDelay:             30 * time.Millisecond,
			InitialBackoff:         80 * time.Millisecond,
			MaxBackoff:             250 * time.Millisecond,
			ReadTimeout:            2 * time.Second,
			SyncMaxAgeSec:          7 * day,
			InitialSyncLookbackSec: 0,
			SyncOnStartup:          true,
		}
	}

	syA := New(stA, net.NodeTransport("NODEA-2"), []transport.PeerConfig{
		{Call: "NODEB-2"},
		{Call: "NODEC-2"},
	}, fastOpts(), nil)
	syB := New(stB, net.NodeTransport("NODEB-2"), []transport.PeerConfig{{Call: "NODEA-2"}}, fastOpts(), nil)
	syC := New(stC, net.NodeTransport("NODEC-2"), []transport.PeerConfig{{Call: "NODEA-2"}}, fastOpts(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = syA.Start(ctx)
	_ = syB.Start(ctx)
	_ = syC.Start(ctx)
	defer syA.Stop()
	defer syB.Stop()
	defer syC.Stop()

	// Wait until all 3 nodes agree on StateHash()!
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if stA.StateHash() == stB.StateHash() && stA.StateHash() == stC.StateHash() {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if stA.StateHash() != stB.StateHash() || stA.StateHash() != stC.StateHash() {
		t.Fatalf("expected matching StateHash after horizon fast-forward: A=%x B=%x C=%x",
			stA.StateHash(), stB.StateHash(), stC.StateHash())
	}

	// Brand-new node B: 0 old chat messages, HAS display name "Alice"!
	threadsB, _ := stB.ListThreads(50)
	namesB, _ := stB.DisplayNames()
	if len(threadsB) != 0 {
		t.Fatalf("brand-new node B should have 0 pre-install chat threads, got %d", len(threadsB))
	}
	if namesB["NODEA"] != "Alice" {
		t.Fatalf("brand-new node B should still receive latest display name Alice, got %+v", namesB)
	}

	// Returning node C (offline 3 weeks): ONLY the 4 chat messages within 7 days + display name "Alice"!
	threadsC, _ := stC.ListThreads(50)
	namesC, _ := stC.DisplayNames()
	if len(threadsC) != 4 {
		t.Fatalf("returning node C should receive exactly 4 chat msgs from last 7d (skipping 14d old), got %d", len(threadsC))
	}
	if namesC["NODEA"] != "Alice" {
		t.Fatalf("returning node C should receive display name Alice, got %+v", namesC)
	}

	// Verify live chat posted AFTER brand-new node B joined syncs cleanly to both B and C!
	if _, err := syA.PostLocalMessage("NODEA", "Welcome to the network!", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tb, _ := stB.ListThreads(50)
		tc, _ := stC.ListThreads(50)
		if len(tb) == 1 && len(tc) == 5 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	tb, _ := stB.ListThreads(50)
	tc, _ := stC.ListThreads(50)
	if len(tb) != 1 || len(tc) != 5 {
		t.Fatalf("expected live post to reach B (1 thread) and C (5 threads), got B=%d C=%d", len(tb), len(tc))
	}
}

func TestWarmLingerBidirectionalZeroReconnects(t *testing.T) {
	net := transport.NewMemNetwork()
	dir := t.TempDir()

	stA, err := store.Open(filepath.Join(dir, "a.db"), "N2IRZ-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stA.Close()
	stB, err := store.Open(filepath.Join(dir, "b.db"), "WA2M-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stB.Close()

	opts := Options{
		DiscoveryMode:  DiscoveryModeStatic,
		LingerDuration: 5 * time.Second,
		RelayCoalesce:  10 * time.Millisecond,
		BatchPause:     5 * time.Millisecond,
		GlareDelay:     200 * time.Millisecond,
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     500 * time.Millisecond,
		ReadTimeout:    2 * time.Second,
		SyncOnStartup:  false,
	}

	syA := New(stA, net.NodeTransport("N2IRZ-2"), []transport.PeerConfig{{Call: "WA2M-2"}}, opts, nil)
	syB := New(stB, net.NodeTransport("WA2M-2"), []transport.PeerConfig{{Call: "N2IRZ-2"}}, opts, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = syA.Start(ctx)
	_ = syB.Start(ctx)
	defer syA.Stop()
	defer syB.Stop()

	waitCount := func(want int) {
		t.Helper()
		dl := time.Now().Add(4 * time.Second)
		for time.Now().Before(dl) {
			ta, _ := stA.ListThreads(50)
			tb, _ := stB.ListThreads(50)
			if len(ta) == want && len(tb) == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		ta, _ := stA.ListThreads(50)
		tb, _ := stB.ListThreads(50)
		t.Fatalf("timed out waiting for %d threads on both nodes (A=%d B=%d)", want, len(ta), len(tb))
	}

	// 1. N2IRZ-2 initiates connection by posting a message.
	if _, err := syA.PostLocalMessage("N2IRZ", "Hey Mike!", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatal(err)
	}
	waitCount(1)

	// 2. WA2M-2 (the RESPONDER!) replies while the circuit is lingering.
	if _, err := syB.PostLocalMessage("WA2M", "Hey Don, loud and clear!", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatal(err)
	}
	waitCount(2)

	// 3. N2IRZ-2 (initiator) replies again.
	if _, err := syA.PostLocalMessage("N2IRZ", "Staying on the same circuit!", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatal(err)
	}
	waitCount(3)

	// 4. WA2M-2 (responder) replies a second time.
	if _, err := syB.PostLocalMessage("WA2M", "Zero reconnects!", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatal(err)
	}
	waitCount(4)

	connects := net.Stats("N2IRZ-2", "WA2M-2").Connects.Load()
	if connects != 1 {
		t.Fatalf("expected exactly 1 connection across 4 back-and-forth messages during linger, got %d", connects)
	}
}

func TestComputeOverlayPlanDiamondAlternatePathAndSameBaseCall(t *testing.T) {
	// Diamond: NODEA-2 -- NODEB-2 (T, UnhealthyRF) -- NODED-2 (T)
	//                 \-- LEGACY-2 (no threads)    --/
	anns := map[string]store.NodeAnnounceRecord{
		"NODEA-2": {Node: "NODEA-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"NODEB-2", "LEGACY-2"}}},
		"NODEB-2": {Node: "NODEB-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"NODEA-2", "NODED-2"}}},
		"NODED-2": {Node: "NODED-2", Announcement: model.NodeAnnouncement{Neighbors: []string{"NODEB-2", "LEGACY-2"}}},
	}
	known := map[string]KnownPeerInfo{
		"NODEB-2": {Call: "NODEB-2", Source: "gossip"},
		"NODED-2": {Call: "NODED-2", Source: "gossip"},
	}
	topoA := transport.TopologySnapshot{
		Routes: []transport.RouteEntry{
			{Call: "NODEB-2", Port: 1, Quality: 200},
			{Call: "LEGACY-2", Port: 2, Quality: 200},
		},
		Nodes: []transport.NodeEntry{
			{Call: "NODED-2", Via: "LEGACY-2", Port: 2, Quality: 170},
		},
	}
	// Even when NODEB-2 has UnhealthyRF, NODED-2 has a genuine alternate RF path via LEGACY-2 -> MUST promote!
	plan := ComputeOverlayPlan("NODEA-2", topoA, known, anns, map[string]UnhealthyKind{"NODEB-2": UnhealthyRF})
	if plan["NODED-2"].Role != PeerRoleActive {
		t.Fatalf("expected NODED-2 active via alternate LEGACY-2 path when NODEB-2 is RF-unhealthy, got %+v", plan["NODED-2"])
	}

	// Same-ham multi-node SSID check: N2IRZ-2 should ignore its own local N2IRZ-5 (Via=="")
	// and WA2M-2 MUST ignore its own reflected WA2M-5 (even with Via=="N2IRZ-2"),
	// while N2IRZ-2 (not advertising N2IRZ-5) can still discover remote N2IRZ-5 via N2IRZ-3.
	if MatchesDiscoverSSID(transport.NodeEntry{Call: "N2IRZ-5", Via: ""}, "N2IRZ-2", "", 5, "") {
		t.Fatalf("expected local N2IRZ-5 (empty Via) to be ignored as self")
	}
	if MatchesDiscoverSSID(transport.NodeEntry{Call: "WA2M-5", Alias: "THWA2M", Via: "N2IRZ-2"}, "WA2M-2", "WA2M-5", 5, "") {
		t.Fatalf("expected reflected own advertise_dial_call WA2M-5 to be ignored as self")
	}
	if !MatchesDiscoverSSID(transport.NodeEntry{Call: "N2IRZ-5", Alias: "THN2IRZ", Via: "N2IRZ-3"}, "N2IRZ-2", "", 5, "") {
		t.Fatalf("expected remote N2IRZ-5 via N2IRZ-3 to be discoverable")
	}

	// ResolveCanonicalNodeForSSID must NEVER map a remote/reflected -5 to local BBS (-1) or PIUSER (-0).
	bb8Nodes := []transport.NodeEntry{
		{Call: "WA2M-1", Alias: "BBS", Via: ""},
		{Call: "WA2M", Alias: "PIUSER", Via: ""},
		{Call: "WA2M-5", Alias: "THWA2M", Via: "N2IRZ-2", Port: 2, Quality: 156},
	}
	if got := ResolveCanonicalNodeForSSID(bb8Nodes[2], transport.TopologySnapshot{Nodes: bb8Nodes}, nil, 5); got != "WA2M-5" {
		t.Fatalf("expected WA2M-5 NOT to resolve to local BBS WA2M-1, got %s", got)
	}
	// Remote N2IRZ-5 via N2IRZ-3 should resolve to N2IRZ-3 even if a local BBS N2IRZ-1 exists.
	donNodes := []transport.NodeEntry{
		{Call: "N2IRZ-1", Alias: "BBS", Via: ""},
		{Call: "N2IRZ-3", Alias: "SHED", Via: "N2IRZ-3", Port: 1, Quality: 200},
		{Call: "N2IRZ-5", Alias: "THN2IRZ", Via: "N2IRZ-3", Port: 1, Quality: 180},
	}
	if got := ResolveCanonicalNodeForSSID(donNodes[2], transport.TopologySnapshot{Nodes: donNodes}, nil, 5); got != "N2IRZ-3" {
		t.Fatalf("expected N2IRZ-5 via N2IRZ-3 to resolve to N2IRZ-3, got %s", got)
	}
	// Testnet TEST7-5 via TEST6-1 should still resolve to TEST7-1 (non-BBS remote node).
	testNodes := []transport.NodeEntry{
		{Call: "TEST7-1", Alias: "TEST7", Via: "TEST6-1", Port: 1, Quality: 170},
		{Call: "TEST7-5", Alias: "THTEST7", Via: "TEST6-1", Port: 1, Quality: 170},
	}
	if got := ResolveCanonicalNodeForSSID(testNodes[1], transport.TopologySnapshot{Nodes: testNodes}, nil, 5); got != "TEST7-1" {
		t.Fatalf("expected TEST7-5 to resolve to TEST7-1, got %s", got)
	}
	// Direct RF route (R R) resolves WA2M-5 -> WA2M-2 even when WA2M-2 is not in NODES yet!
	routeOnlyTopo := transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "WA2M-2", Port: 1, Quality: 200}},
		Nodes:  []transport.NodeEntry{{Call: "WA2M-5", Alias: "THWA2M", Via: "WA2M-2", Port: 1, Quality: 95}},
	}
	if got := ResolveCanonicalNodeForSSID(routeOnlyTopo.Nodes[0], routeOnlyTopo, nil, 5); got != "WA2M-2" {
		t.Fatalf("expected WA2M-5 to resolve to direct route WA2M-2, got %s", got)
	}
	// Authoritative KindNodeAnnounce resolves WA2M-5 -> WA2M-2 even with empty Routes/Nodes.
	wa2mAnn := map[string]store.NodeAnnounceRecord{
		"WA2M-2": {Node: "WA2M-2", Announcement: model.NodeAnnouncement{DialCall: "WA2M-5", DirectConnect: true}},
	}
	if got := ResolveCanonicalNodeForSSID(transport.NodeEntry{Call: "WA2M-5"}, transport.TopologySnapshot{}, wa2mAnn, 5); got != "WA2M-2" {
		t.Fatalf("expected WA2M-5 to resolve via KindNodeAnnounce to WA2M-2, got %s", got)
	}
}

func TestDuplicateDialAliasPeerPurgedOnReconcile(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ko4qjf.db"), "KO4QJF-2")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pre-seed the exact duplicate-peer state observed on KO4QJF-2 / N2IRZ-2:
	// both canonical WA2M-2 and duplicate alias WA2M-5 exist in known_peers.
	_ = st.UpsertKnownPeer(store.KnownPeerRecord{
		PeerNode: "WA2M-2", Command: "TCHAT", Source: "probe", AddedAt: time.Now().Unix(),
	})
	_ = st.UpsertKnownPeer(store.KnownPeerRecord{
		PeerNode: "WA2M-5", DialCall: "WA2M-5", DirectConnect: true, Source: "nodes", AddedAt: time.Now().Unix(),
	})

	net := transport.NewMemNetwork()
	net.SetTopology("KO4QJF-2", transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "WA2M-2", Port: 1, Quality: 200}},
		Nodes: []transport.NodeEntry{
			{Call: "WA2M-1", Alias: "BBS", Via: "WA2M-2", Port: 1, Quality: 50},
			{Call: "WA2M-5", Alias: "THWA2M", Via: "WA2M-2", Port: 1, Quality: 95},
		},
	})

	sy := New(st, net.NodeTransport("KO4QJF-2"), nil, Options{
		DiscoveryMode:        DiscoveryModeAuto,
		DiscoverSSID:         5,
		ProbeDirectNeighbors: boolPtr(false),
		TopologyInterval:     100 * time.Millisecond,
		InitialBackoff:       100 * time.Millisecond,
		SyncOnStartup:        false,
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sy.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sy.Stop()

	time.Sleep(250 * time.Millisecond)

	peers := sy.Status()
	if len(peers) != 1 || peers[0].Call != "WA2M-2" || peers[0].Mode != "l2" {
		t.Fatalf("expected only single deduplicated WA2M-2 L2 peer (WA2M-5 purged), got %+v", peers)
	}
	recs, _ := st.ListKnownPeers()
	for _, r := range recs {
		if r.PeerNode == "WA2M-5" {
			t.Fatalf("expected duplicate alias WA2M-5 deleted from known_peers DB, still present: %+v", r)
		}
	}
}

func TestReflectedSelfSSIDPurgedAndNeverMappedToBBS(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "bb8.db"), "WA2M-2")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pre-seed the exact bogus known_peers row from the reflected-SSID bug.
	if err := st.UpsertKnownPeer(store.KnownPeerRecord{
		PeerNode:      "WA2M-1",
		DialCall:      "WA2M-5",
		DirectConnect: true,
		Command:       "TCHAT",
		Source:        "nodes",
		AddedAt:       time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	net := transport.NewMemNetwork()
	net.SetTopology("WA2M-2", transport.TopologySnapshot{
		Routes: []transport.RouteEntry{{Call: "N2IRZ-2", Port: 2, Quality: 200}},
		Nodes: []transport.NodeEntry{
			{Call: "WA2M-1", Alias: "BBS"},
			{Call: "WA2M", Alias: "PIUSER"},
			{Call: "WA2M-5", Alias: "THWA2M", Via: "N2IRZ-2", Port: 2, Quality: 156},
			{Call: "N2IRZ-2", Alias: "DON", Via: "N2IRZ-2", Port: 2, Quality: 200},
		},
	})

	sy := New(st, net.NodeTransport("WA2M-2"), nil, Options{
		DiscoveryMode:        DiscoveryModeAuto,
		AdvertiseDialCall:    "WA2M-5",
		AdvertiseDirect:      true,
		DiscoverSSID:         5,
		ProbeDirectNeighbors: boolPtr(false),
		TopologyInterval:     100 * time.Millisecond,
		InitialBackoff:       100 * time.Millisecond,
		SyncOnStartup:        false,
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sy.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sy.Stop()

	time.Sleep(250 * time.Millisecond)

	for _, p := range sy.Status() {
		if p.Call == "WA2M-1" || p.Call == "WA2M-5" || p.DialCall == "WA2M-5" {
			t.Fatalf("expected bogus self-peer WA2M-1/WA2M-5 to be purged, still present: %+v", p)
		}
	}
	recs, _ := st.ListKnownPeers()
	for _, r := range recs {
		if r.PeerNode == "WA2M-1" || r.DialCall == "WA2M-5" {
			t.Fatalf("expected WA2M-1 to be deleted from known_peers DB, still present: %+v", r)
		}
	}

	// Also verify probe negative-cache TTL: dialSucceeded+EOF caches full 24h, RF dial timeout caches 15m.
	sy.opts.NegativeCacheTTL = 24 * time.Hour
	before := time.Now().Unix()
	sy.onProbeResult("KO4QJF-2", false, true, io.EOF)
	sy.onProbeResult("NF4L-2", false, false, fmt.Errorf("connect to NF4L-2 timed out"))
	recs, _ = st.ListKnownPeers()
	ttlByPeer := make(map[string]int64)
	for _, r := range recs {
		ttlByPeer[r.PeerNode] = r.NotSupportedUntil - before
	}
	if ttlByPeer["KO4QJF-2"] < 23*3600 {
		t.Fatalf("expected dialSucceeded+EOF stock neighbor to be negative-cached for ~24h, got %ds", ttlByPeer["KO4QJF-2"])
	}
	if ttlByPeer["NF4L-2"] <= 0 || ttlByPeer["NF4L-2"] > 20*60 {
		t.Fatalf("expected RF dial timeout neighbor to be negative-cached for ~15m, got %ds", ttlByPeer["NF4L-2"])
	}
}

func TestSkippedRangesDownstreamPropagationZeroInfiniteLoop(t *testing.T) {
	// Chain: WA2M-2 (old history) <-> N2IRZ-3 (brand-new, gets skipped_ranges) <-> N4RFC-2 (brand-new)
	// Regression test for the bug where N2IRZ-3 had skipped_ranges not in `messages`, causing
	// SelectMessagesForPeer to return empty skipped + empty batch and runInitiatorSession's linger
	// loop to spin infinitely at 100% duty cycle!
	dir := t.TempDir()
	stA, err := store.Open(filepath.Join(dir, "a.db"), "WA2M-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stA.Close()
	stB, err := store.Open(filepath.Join(dir, "b.db"), "N2IRZ-3")
	if err != nil {
		t.Fatal(err)
	}
	defer stB.Close()
	stC, err := store.Open(filepath.Join(dir, "c.db"), "N4RFC-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stC.Close()

	now := time.Now().Unix()
	oldTime := now - 2*24*3600
	var oldMsgs []model.Message
	for i := uint32(1); i <= 10; i++ {
		oldMsgs = append(oldMsgs, model.Message{
			ID:        model.MsgID{Node: "WA2M-2", Epoch: stA.Epoch(), Seq: i},
			Author:    "WA2M",
			CreatedAt: oldTime + int64(i),
			Kind:      model.KindChat,
			Body:      "older history message",
		})
	}
	if _, err := stA.InsertMessages(oldMsgs); err != nil {
		t.Fatal(err)
	}
	// Fresh message on A after install time
	if _, err := stA.CreateLocalMessage("WA2M", "fresh live message", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatal(err)
	}

	net := transport.NewMemNetwork()
	opts := Options{
		DiscoveryMode:          DiscoveryModeStatic,
		LingerDuration:         2 * time.Second,
		RelayCoalesce:          20 * time.Millisecond,
		BatchPause:             5 * time.Millisecond,
		GlareDelay:             50 * time.Millisecond,
		InitialBackoff:         50 * time.Millisecond,
		MaxBackoff:             200 * time.Millisecond,
		ReadTimeout:            2 * time.Second,
		SyncMaxAgeSec:          7 * 24 * 3600,
		InitialSyncLookbackSec: 0,
		SyncOnStartup:          true,
	}

	syA := New(stA, net.NodeTransport("WA2M-2"), []transport.PeerConfig{{Call: "N2IRZ-3"}}, opts, nil)
	syB := New(stB, net.NodeTransport("N2IRZ-3"), []transport.PeerConfig{{Call: "WA2M-2"}, {Call: "N4RFC-2"}}, opts, nil)
	syC := New(stC, net.NodeTransport("N4RFC-2"), []transport.PeerConfig{{Call: "N2IRZ-3"}}, opts, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = syA.Start(ctx)
	_ = syB.Start(ctx)
	_ = syC.Start(ctx)
	defer syA.Stop()
	defer syB.Stop()
	defer syC.Stop()

	// Wait until all 3 nodes converge to identical StateHash (meaning skipped_ranges propagated A -> B -> C!)
	dl := time.Now().Add(4 * time.Second)
	for time.Now().Before(dl) {
		ha, hb, hc := stA.StateHash(), stB.StateHash(), stC.StateHash()
		if ha == hb && hb == hc {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if stA.StateHash() != stB.StateHash() || stB.StateHash() != stC.StateHash() {
		t.Fatalf("expected identical StateHash across A/B/C after skipped_ranges propagation: A=%x B=%x C=%x",
			stA.StateHash(), stB.StateHash(), stC.StateHash())
	}

	// Verify C received only the 1 fresh chat message (not the 10 old ones)
	tc, _ := stC.ListThreads(50)
	if len(tc) != 1 {
		t.Fatalf("expected C to have 1 live thread (10 old skipped), got %d", len(tc))
	}

	// Now verify ZERO continuous traffic during warm linger (the old bug looped infinitely!)
	time.Sleep(150 * time.Millisecond)
	stBC := net.Stats("N2IRZ-3", "N4RFC-2")
	txBefore := stBC.BytesAtoB.Load() + stBC.BytesBtoA.Load()
	time.Sleep(400 * time.Millisecond)
	txAfter := stBC.BytesAtoB.Load() + stBC.BytesBtoA.Load()
	if txAfter != txBefore {
		t.Fatalf("expected 0 idle linger bytes between N2IRZ-3 and N4RFC-2, got +%d bytes (infinite sync loop!)", txAfter-txBefore)
	}
}

func TestPassiveMonitorDoesNotBypassBackoffOnMarginalLink(t *testing.T) {
	dir := t.TempDir()
	stA, err := store.Open(filepath.Join(dir, "a.db"), "WA2M-2")
	if err != nil {
		t.Fatal(err)
	}
	defer stA.Close()

	net := transport.NewMemNetwork()
	net.Cut("WA2M-2", "N2IRZ-2")

	// Production-like InitialBackoff (>= 1s) so passive monitor uses the 5-minute silence threshold.
	opts := Options{
		DiscoveryMode:  DiscoveryModeStatic,
		LingerDuration: 0,
		GlareDelay:     0,
		InitialBackoff: 10 * time.Second,
		MaxBackoff:     5 * time.Minute,
		ReadTimeout:    2 * time.Second,
		SyncOnStartup:  false,
	}
	trA := net.NodeTransport("WA2M-2")
	syA := New(stA, trA, []transport.PeerConfig{{Call: "N2IRZ-2"}}, opts, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = syA.Start(ctx)
	defer syA.Stop()

	// Create a dirty local message so WA2M-2 makes 1 outbound attempt that fails on the cut link.
	if _, err := syA.PostLocalMessage("WA2M", "hello marginal link", "", nil, nil, model.KindChat, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)

	// Simulate N2IRZ-2 transmitting <RR>/ID/NODES frames repeatedly on a marginal link (not silent!).
	for i := 0; i < 6; i++ {
		syA.OnPeerHeard("N2IRZ-2", 2)
		time.Sleep(30 * time.Millisecond)
	}

	syA.mu.Lock()
	pr := syA.peers["N2IRZ-2"]
	fails := pr.consecFails
	backoff := pr.backoff
	syA.mu.Unlock()

	if fails != 1 {
		t.Fatalf("expected exactly 1 failed attempt (no passive-monitor retry storm), got %d", fails)
	}
	if backoff < 20*time.Second {
		t.Fatalf("expected exponential backoff (>=20s) to stay intact, got %v", backoff)
	}

	// Posting additional local chat while N2IRZ-2 is already waiting on backoff MUST NOT
	// cancel its retryTimer and re-dial immediately!
	for i := 0; i < 3; i++ {
		if _, err := syA.PostLocalMessage("WA2M", "chatting with other healthy peers", "", nil, nil, model.KindChat, nil); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(120 * time.Millisecond)
	syA.mu.Lock()
	failsAfterChat := pr.consecFails
	syA.mu.Unlock()
	if failsAfterChat != 1 {
		t.Fatalf("expected new chat NOT to cancel failing peer backoff (still 1 fail), got %d", failsAfterChat)
	}

	// Manual TriggerSync MUST still override backoff and attempt immediately!
	syA.TriggerSync("N2IRZ-2")
	time.Sleep(120 * time.Millisecond)
	syA.mu.Lock()
	failsAfterManual := pr.consecFails
	syA.mu.Unlock()
	if failsAfterManual != 2 {
		t.Fatalf("expected manual TriggerSync to override backoff (2 fails), got %d", failsAfterManual)
	}
}
