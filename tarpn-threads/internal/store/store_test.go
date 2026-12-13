package store

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"tarpn-threads/internal/model"
)

func TestStoreThreadingOrphansAndPriority(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "threads.db")

	st, err := Open(dbPath, "TEST1-1")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	// Create root message
	root, err := st.CreateLocalMessage("TEST1", "Anyone on 2m?", "2m check-in", nil, nil, 0, nil)
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	if root.ID.Seq != 1 {
		t.Fatalf("expected seq 1, got %d", root.ID.Seq)
	}

	// Insert an out-of-order orphan reply whose root does not exist yet
	missingRoot := model.MsgID{Node: "TEST2-1", Epoch: 0x2222, Seq: 1}
	orphanReply := model.Message{
		ID:         model.MsgID{Node: "TEST3-1", Epoch: 0x3333, Seq: 1},
		Author:     "TEST3",
		CreatedAt:  time.Now().Unix(),
		ThreadRoot: &missingRoot,
		ReplyTo:    &missingRoot,
		Body:       "Arrived before root!",
		ExtBlob:    []byte{0x09, 0x01, 0x42},
	}
	ins, err := st.InsertMessages([]model.Message{orphanReply})
	if err != nil || len(ins) != 1 {
		t.Fatalf("insert orphan: ins=%d err=%v", len(ins), err)
	}

	threads, err := st.ListThreads(50)
	if err != nil {
		t.Fatalf("list threads: %v", err)
	}
	if len(threads) != 2 {
		t.Fatalf("expected 2 threads (1 real + 1 orphan), got %d", len(threads))
	}

	// Now deliver the missing root and confirm orphan snaps into place
	root2 := model.Message{
		ID:        missingRoot,
		Author:    "TEST2",
		CreatedAt: time.Now().Unix() - 10,
		Body:      "Delayed root arrives!",
	}
	if _, err := st.InsertMessages([]model.Message{root2}); err != nil {
		t.Fatalf("insert root2: %v", err)
	}
	r, _, replies, err := st.GetThread(missingRoot)
	if err != nil || r == nil || len(replies) != 1 {
		t.Fatalf("expected snapped thread with 1 reply, got r=%v replies=%d err=%v", r, len(replies), err)
	}
	if !bytes.Equal(replies[0].ExtBlob, []byte{0x09, 0x01, 0x42}) {
		t.Fatalf("ext_blob not preserved: %x", replies[0].ExtBlob)
	}

	// Reopen DB and verify epoch & nextSeq persisted cleanly
	origEpoch := st.Epoch()
	st.Close()

	st2, err := Open(dbPath, "TEST1-1")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	if st2.Epoch() != origEpoch {
		t.Fatalf("epoch changed across reopen: got %x want %x", st2.Epoch(), origEpoch)
	}
	m2, err := st2.CreateLocalMessage("TEST1", "Second post", "", &root.ID, &root.ID, 0, nil)
	if err != nil || m2.ID.Seq != 2 {
		t.Fatalf("expected seq 2 after reopen, got %+v err=%v", m2, err)
	}
}

func TestStoreLivePreemptsBacklog(t *testing.T) {
	st, err := Open(":memory:", "TEST1-1")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().Unix()
	var oldMsgs []model.Message
	for i := uint32(1); i <= 10; i++ {
		oldMsgs = append(oldMsgs, model.Message{
			ID:        model.MsgID{Node: "TEST2-1", Epoch: 1, Seq: i},
			Author:    "TEST2",
			CreatedAt: now - 7200 + int64(i),
			Body:      "Old backlog message from two hours ago",
		})
	}
	if _, err := st.InsertMessages(oldMsgs); err != nil {
		t.Fatal(err)
	}
	// Backdate received_at on those backlog messages directly to simulate genuine old backlog
	if _, err := st.db.Exec(`UPDATE messages SET received_at = created_at WHERE origin_node = 'TEST2-1'`); err != nil {
		t.Fatal(err)
	}
	// Create a brand new live message
	live, err := st.CreateLocalMessage("TEST1", "Urgent live message!", "", nil, nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}

	missing := st.LocalClock()
	batch, _, hasMore, err := st.SelectMessagesForPeer(missing, 1800, 0, 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMore {
		t.Fatalf("expected hasMore=true")
	}
	foundLive := false
	for _, m := range batch {
		if m.ID == live.ID {
			foundLive = true
		}
	}
	if !foundLive {
		t.Fatalf("expected live message %v to be included in first priority batch %+v", live.ID, batch)
	}
}

func TestControlMessagesDisplayNameAndThreadTitle(t *testing.T) {
	st, err := Open(":memory:", "TEST1-1")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Start an untitled chat message
	root, err := st.CreateLocalMessage("TEST1", "Anyone building a 70cm yagi?", "", nil, nil, model.KindChat, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Set display name via control message, then update it later
	if _, err := st.CreateLocalMessage("TEST1", "Michael", "", nil, nil, model.KindSetName, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateLocalMessage("TEST1", "Mike", "", nil, nil, model.KindSetName, nil); err != nil {
		t.Fatal(err)
	}
	names, err := st.DisplayNames()
	if err != nil || names["TEST1"] != "Mike" {
		t.Fatalf("expected LWW display name 'Mike', got %+v err=%v", names, err)
	}

	// Title the thread after it was started via KindSetThreadTitle
	if _, err := st.CreateLocalMessage("TEST2", "70cm Yagi Build", "", &root.ID, nil, model.KindSetThreadTitle, nil); err != nil {
		t.Fatal(err)
	}
	_, title, _, err := st.GetThread(root.ID)
	if err != nil || title != "70cm Yagi Build" {
		t.Fatalf("expected post-hoc thread title '70cm Yagi Build', got %q err=%v", title, err)
	}

	threads, err := st.ListThreads(50)
	if err != nil || len(threads) != 1 || threads[0].Title != "70cm Yagi Build" {
		t.Fatalf("expected ListThreads to include effective title and hide control messages, got %+v err=%v", threads, err)
	}
}

func TestStoreSyncHorizonPreservesLatestControlState(t *testing.T) {
	st, err := Open(":memory:", "WA2M-2")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().Unix()
	day := int64(86400)
	annBody, _ := model.EncodeNodeAnnouncement(model.NodeAnnouncement{DialCall: "WA2M-5", DirectConnect: true, Neighbors: []string{"NF4L-2"}})

	msgs := []model.Message{
		// Superseded old display name (30 days ago) -> should be skipped
		{ID: model.MsgID{Node: "WA2M-2", Epoch: 1, Seq: 1}, Author: "WA2M", CreatedAt: now - 30*day, Kind: model.KindSetName, Body: "Michael"},
		// Latest display name (20 days ago) -> MUST still sync even though > 7 days old!
		{ID: model.MsgID{Node: "WA2M-2", Epoch: 1, Seq: 2}, Author: "WA2M", CreatedAt: now - 20*day, Kind: model.KindSetName, Body: "Mike"},
		// Latest node announce (20 days ago) -> MUST still sync!
		{ID: model.MsgID{Node: "WA2M-2", Epoch: 1, Seq: 3}, Author: "WA2M", CreatedAt: now - 20*day, Kind: model.KindNodeAnnounce, Body: annBody},
		// Old chat (10 days ago) -> should be skipped under 7-day cutoff
		{ID: model.MsgID{Node: "WA2M-2", Epoch: 1, Seq: 4}, Author: "WA2M", CreatedAt: now - 10*day, Kind: model.KindChat, Body: "Ancient chat"},
		// Recent chat (2 days ago) -> should sync under 7-day cutoff
		{ID: model.MsgID{Node: "WA2M-2", Epoch: 1, Seq: 5}, Author: "WA2M", CreatedAt: now - 2*day, Kind: model.KindChat, Body: "Recent chat"},
	}
	if _, err := st.InsertMessages(msgs); err != nil {
		t.Fatal(err)
	}

	batch, skipped, hasMore, err := st.SelectMessagesForPeer(st.LocalClock(), 1800, now-7*day, 25, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if hasMore {
		t.Fatalf("expected hasMore=false")
	}
	gotIDs := map[uint32]bool{}
	for _, m := range batch {
		gotIDs[m.ID.Seq] = true
	}
	if !gotIDs[2] || !gotIDs[3] || !gotIDs[5] || gotIDs[1] || gotIDs[4] {
		t.Fatalf("expected seqs {2,3,5} eligible and {1,4} skipped, got batch=%v skipped=%+v", gotIDs, skipped)
	}
	orig := model.Origin{Node: "WA2M-2", Epoch: 1}
	if !skipped[orig].Contains(1) || !skipped[orig].Contains(4) || skipped[orig].Contains(2) || skipped[orig].Contains(5) {
		t.Fatalf("unexpected skipped ranges: %+v", skipped)
	}
}
