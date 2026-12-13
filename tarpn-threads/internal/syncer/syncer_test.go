package syncer

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"tarpn-threads/internal/store"
	"tarpn-threads/internal/transport"
	"tarpn-threads/internal/wire"
)

func fastOpts() Options {
	return Options{
		ProtoMin:          1,
		ProtoMax:          1,
		Caps:              wire.DefaultCaps,
		LingerDuration:    150 * time.Millisecond,
		RelayCoalesce:     50 * time.Millisecond,
		BatchPause:        0,
		GlareDelay:        120 * time.Millisecond,
		InitialBackoff:    100 * time.Millisecond,
		MaxBackoff:        1 * time.Second,
		ReadTimeout:       5 * time.Second,
		LiveWindowSec:     1800,
		MaxBatchMsgs:      10,
		MaxBatchBytes:     2048,
		SyncOnStartup:     true,
		DisablePeriodicAE: true,
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestDiamondDedupPartitionHealZeroIdleAndExtPassthrough(t *testing.T) {
	// Diamond topology:
	//     N1
	//    /  \
	//   N2  N3
	//    \  /
	//     N4
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	netw := transport.NewMemNetwork()
	adj := map[string][]string{
		"TEST1-1": {"TEST2-1", "TEST3-1"},
		"TEST2-1": {"TEST1-1", "TEST4-1"},
		"TEST3-1": {"TEST1-1", "TEST4-1"},
		"TEST4-1": {"TEST2-1", "TEST3-1"},
	}

	stores := make(map[string]*store.Store)
	syncers := make(map[string]*Syncer)
	for node, peers := range adj {
		st, err := store.Open(":memory:", node)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		stores[node] = st

		var pcfgs []transport.PeerConfig
		for _, p := range peers {
			pcfgs = append(pcfgs, transport.PeerConfig{Call: p})
		}
		sy := New(st, netw.NodeTransport(node), pcfgs, fastOpts(), nil)
		if err := sy.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer sy.Stop()
		syncers[node] = sy
	}

	// Let initial empty startup sync settle and linger close.
	time.Sleep(450 * time.Millisecond)

	// 1. ZERO IDLE TRAFFIC TEST
	snapBytes := func() int64 {
		var tot int64
		for _, pair := range [][2]string{{"TEST1-1", "TEST2-1"}, {"TEST1-1", "TEST3-1"}, {"TEST2-1", "TEST4-1"}, {"TEST3-1", "TEST4-1"}} {
			st := netw.Stats(pair[0], pair[1])
			tot += st.BytesAtoB.Load() + st.BytesBtoA.Load()
		}
		return tot
	}
	bBefore := snapBytes()
	time.Sleep(400 * time.Millisecond)
	bAfter := snapBytes()
	if bAfter != bBefore {
		t.Fatalf("expected 0 idle bytes, got %d extra bytes", bAfter-bBefore)
	}

	// 2. THREADING + REPLY_TO + FORWARD-COMPATIBLE EXT PASSTHROUGH
	extV2 := []byte{0x01, 0x06, 'F', 'M', '1', '5', 'a', 'b'}
	root, err := syncers["TEST1-1"].PostLocalMessage("TEST1", "Starting a thread on 2m propagation", "2m Prop", nil, nil, 0, extV2)
	if err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 3*time.Second, func() bool {
		m, _ := stores["TEST4-1"].GetMessage(root.ID)
		return m != nil
	}, "root message reaches N4 across diamond")

	gotOnN4, _ := stores["TEST4-1"].GetMessage(root.ID)
	if !bytes.Equal(gotOnN4.ExtBlob, extV2) {
		t.Fatalf("ext_blob dropped across hops: got %x want %x", gotOnN4.ExtBlob, extV2)
	}

	// Reply from N4, then targeted reply_to from N2
	r1, err := syncers["TEST4-1"].PostLocalMessage("TEST4", "Signals are S9+20 here!", "", &root.ID, nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		m, _ := stores["TEST2-1"].GetMessage(r1.ID)
		return m != nil
	}, "reply r1 reaches N2")

	r2, err := syncers["TEST2-1"].PostLocalMessage("TEST2", "Copy that TEST4, what antenna are you using?", "", &root.ID, &r1.ID, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		h := stores["TEST1-1"].StateHash()
		return stores["TEST2-1"].StateHash() == h &&
			stores["TEST3-1"].StateHash() == h &&
			stores["TEST4-1"].StateHash() == h
	}, "all 4 diamond nodes converge on threaded messages")

	_, _, replies, _ := stores["TEST3-1"].GetThread(root.ID)
	foundR2 := false
	for _, rep := range replies {
		if rep.ID == r2.ID && rep.ReplyTo != nil && *rep.ReplyTo == r1.ID {
			foundR2 = true
		}
	}
	if len(replies) != 2 || !foundR2 {
		t.Fatalf("expected 2 replies including r2 with reply_to=%v on N3, got %+v", r1.ID, replies)
	}

	// 3. PARTITION & PASSIVE HEAL TEST (split N4 completely from both N2 and N3!)
	time.Sleep(350 * time.Millisecond) // allow linger to close
	netw.Cut("TEST2-1", "TEST4-1")
	netw.Cut("TEST3-1", "TEST4-1")

	// Post 12 messages on the west side (N1) and 5 messages on the isolated east side (N4)
	for i := 0; i < 12; i++ {
		if _, err := syncers["TEST1-1"].PostLocalMessage("TEST1", fmt.Sprintf("West partition msg #%d", i), "", &root.ID, nil, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := syncers["TEST4-1"].PostLocalMessage("TEST4", fmt.Sprintf("Isolated N4 msg #%d", i), "", &root.ID, nil, 0, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Verify west side converged among N1/N2/N3 while N4 remained isolated.
	waitUntil(t, 3*time.Second, func() bool {
		return stores["TEST2-1"].StateHash() == stores["TEST1-1"].StateHash() &&
			stores["TEST3-1"].StateHash() == stores["TEST1-1"].StateHash()
	}, "west side converges during partition")
	if stores["TEST4-1"].StateHash() == stores["TEST1-1"].StateHash() {
		t.Fatalf("N4 should still be partitioned")
	}

	// Heal links (fires passive monitor OnPeerHeard!)
	netw.Heal("TEST2-1", "TEST4-1")
	netw.Heal("TEST3-1", "TEST4-1")

	waitUntil(t, 5*time.Second, func() bool {
		h := stores["TEST1-1"].StateHash()
		return stores["TEST2-1"].StateHash() == h &&
			stores["TEST3-1"].StateHash() == h &&
			stores["TEST4-1"].StateHash() == h
	}, "all 4 nodes converge after partition heal")

	allN1, _ := stores["TEST1-1"].GetAllMessages()
	allN4, _ := stores["TEST4-1"].GetAllMessages()
	if len(allN1) != 20 || len(allN4) != 20 {
		t.Fatalf("expected 20 total messages on all nodes, got N1=%d N4=%d", len(allN1), len(allN4))
	}
	t.Logf("Total wire bytes across all 4 links for 20 msgs + partition heal: %d bytes", snapBytes())
}

func TestVersionNegotiationFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	netw := transport.NewMemNetwork()
	st1, _ := store.Open(":memory:", "TEST1-1")
	st2, _ := store.Open(":memory:", "TEST2-1")
	defer st1.Close()
	defer st2.Close()

	// Node 1 speaks proto 1..2 with DictV1; Node 2 is an older node speaking proto 1..1 with plain deflate only.
	o1 := fastOpts()
	o1.ProtoMin, o1.ProtoMax, o1.Caps = 1, 2, wire.CapDeflate|wire.CapDeflateDictV1
	o2 := fastOpts()
	o2.ProtoMin, o2.ProtoMax, o2.Caps = 1, 1, wire.CapDeflate

	sy1 := New(st1, netw.NodeTransport("TEST1-1"), []transport.PeerConfig{{Call: "TEST2-1"}}, o1, nil)
	sy2 := New(st2, netw.NodeTransport("TEST2-1"), []transport.PeerConfig{{Call: "TEST1-1"}}, o2, nil)
	_ = sy1.Start(ctx)
	_ = sy2.Start(ctx)
	defer sy1.Stop()
	defer sy2.Stop()

	msg, err := sy1.PostLocalMessage("TEST1", "Mixed version sync works!", "", nil, nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		m, _ := st2.GetMessage(msg.ID)
		return m != nil
	}, "v2 node syncs cleanly with v1 node")

	statuses := sy1.Status()
	if len(statuses) != 1 || statuses[0].NegotiatedVer != 1 || statuses[0].NegotiatedCaps != wire.CapDeflate {
		t.Fatalf("unexpected negotiated version/caps: %+v", statuses)
	}
}
