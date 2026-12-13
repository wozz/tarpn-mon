package model

import "testing"

func TestRangeSetCoalesceAndDiff(t *testing.T) {
	var rs RangeSet
	rs.Add(1)
	rs.Add(2)
	rs.Add(5)
	rs.Add(4)
	rs.Add(3)
	if len(rs) != 1 || rs[0] != (Range{1, 5}) {
		t.Fatalf("expected [(1..5)], got %+v", rs)
	}

	// Simulate live-over-backlog gap: have 1..5 and 10..12
	rs.AddRange(10, 12)
	if len(rs) != 2 {
		t.Fatalf("expected 2 intervals, got %+v", rs)
	}
	if !rs.Contains(11) || rs.Contains(7) {
		t.Fatalf("unexpected contains check")
	}

	var remote RangeSet
	remote.AddRange(1, 3)
	remote.Add(11)

	diff := rs.Difference(remote)
	want := RangeSet{{4, 5}, {10, 10}, {12, 12}}
	if !diff.Equal(want) {
		t.Fatalf("diff got %+v, want %+v", diff, want)
	}

	capped := rs.CapRecent(4)
	wantCap := RangeSet{{5, 5}, {10, 12}}
	if !capped.Equal(wantCap) {
		t.Fatalf("cap got %+v, want %+v", capped, wantCap)
	}
}

func TestVectorClockHashDeterminism(t *testing.T) {
	a := VectorClock{
		{Node: "TEST1-1", Epoch: 1}: {{1, 10}},
		{Node: "TEST2-1", Epoch: 2}: {{1, 5}, {8, 9}},
	}
	b := VectorClock{
		{Node: "TEST2-1", Epoch: 2}: {{1, 5}, {8, 9}},
		{Node: "TEST1-1", Epoch: 1}: {{1, 10}},
	}
	if a.StateHash() != b.StateHash() {
		t.Fatalf("state hashes should be deterministic regardless of map insertion order")
	}
	b.Add(MsgID{Node: "TEST2-1", Epoch: 2, Seq: 6})
	if a.StateHash() == b.StateHash() {
		t.Fatalf("state hashes should differ after mutation")
	}
}
