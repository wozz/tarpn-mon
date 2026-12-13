package model

import (
	"crypto/sha256"
	"encoding/binary"
	"sort"
)

// Range is an inclusive sequence interval [Start, End] with 1 <= Start <= End.
type Range struct {
	Start uint32 `json:"start"`
	End   uint32 `json:"end"`
}

// RangeSet is a sorted, minimal (coalesced) slice of disjoint inclusive ranges.
type RangeSet []Range

func (rs *RangeSet) Add(seq uint32) {
	if seq == 0 {
		return
	}
	rs.AddRange(seq, seq)
}

func (rs *RangeSet) AddRange(start, end uint32) {
	if start == 0 {
		start = 1
	}
	if end < start {
		return
	}
	cur := append(*rs, Range{Start: start, End: end})
	sort.Slice(cur, func(i, j int) bool {
		if cur[i].Start != cur[j].Start {
			return cur[i].Start < cur[j].Start
		}
		return cur[i].End < cur[j].End
	})
	out := cur[:0]
	for _, r := range cur {
		if len(out) == 0 {
			out = append(out, r)
			continue
		}
		last := &out[len(out)-1]
		if uint64(r.Start) <= uint64(last.End)+1 {
			if r.End > last.End {
				last.End = r.End
			}
		} else {
			out = append(out, r)
		}
	}
	*rs = out
}

func (rs RangeSet) Contains(seq uint32) bool {
	if seq == 0 {
		return false
	}
	idx := sort.Search(len(rs), func(i int) bool {
		return rs[i].End >= seq
	})
	return idx < len(rs) && rs[idx].Start <= seq
}

func (rs RangeSet) Max() uint32 {
	if len(rs) == 0 {
		return 0
	}
	return rs[len(rs)-1].End
}

func (rs RangeSet) Count() uint64 {
	var total uint64
	for _, r := range rs {
		total += uint64(r.End-r.Start) + 1
	}
	return total
}

func (rs RangeSet) Clone() RangeSet {
	if len(rs) == 0 {
		return nil
	}
	out := make(RangeSet, len(rs))
	copy(out, rs)
	return out
}

func (rs RangeSet) Equal(other RangeSet) bool {
	if len(rs) != len(other) {
		return false
	}
	for i := range rs {
		if rs[i] != other[i] {
			return false
		}
	}
	return true
}

func (rs RangeSet) Union(other RangeSet) RangeSet {
	out := rs.Clone()
	for _, r := range other {
		out.AddRange(r.Start, r.End)
	}
	return out
}

// Difference returns all sequences present in rs that are NOT present in other.
func (rs RangeSet) Difference(other RangeSet) RangeSet {
	if len(rs) == 0 {
		return nil
	}
	if len(other) == 0 {
		return rs.Clone()
	}
	var out RangeSet
	j := 0
	for _, a := range rs {
		curStart := a.Start
		for j < len(other) && other[j].End < curStart {
			j++
		}
		for k := j; k < len(other) && other[k].Start <= a.End; k++ {
			b := other[k]
			if b.Start > curStart {
				out = append(out, Range{Start: curStart, End: b.Start - 1})
			}
			if b.End >= a.End {
				curStart = 0
				break
			}
			curStart = b.End + 1
		}
		if curStart != 0 && curStart <= a.End {
			out = append(out, Range{Start: curStart, End: a.End})
		}
	}
	return out
}

// CapRecent returns a subset containing at most the newest maxItems sequences.
func (rs RangeSet) CapRecent(maxItems uint32) RangeSet {
	if maxItems == 0 || len(rs) == 0 {
		return nil
	}
	rem := uint64(maxItems)
	var rev []Range
	for i := len(rs) - 1; i >= 0 && rem > 0; i-- {
		r := rs[i]
		size := uint64(r.End-r.Start) + 1
		if size <= rem {
			rev = append(rev, r)
			rem -= size
		} else {
			start := uint32(uint64(r.End) - rem + 1)
			rev = append(rev, Range{Start: start, End: r.End})
			rem = 0
		}
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// VectorClock maps each (Origin) to its coalesced RangeSet of known sequence numbers.
type VectorClock map[Origin]RangeSet

func (vc VectorClock) Clone() VectorClock {
	out := make(VectorClock, len(vc))
	for k, v := range vc {
		if len(v) > 0 {
			out[k] = v.Clone()
		}
	}
	return out
}

func (vc VectorClock) Add(id MsgID) {
	o := id.Origin()
	rs := vc[o]
	rs.Add(id.Seq)
	vc[o] = rs
}

func (vc VectorClock) Merge(other VectorClock) {
	for o, rs := range other {
		cur := vc[o]
		for _, r := range rs {
			cur.AddRange(r.Start, r.End)
		}
		if len(cur) > 0 {
			vc[o] = cur
		}
	}
}

// Diff returns all sequences present in vc that are missing from remote.
func (vc VectorClock) Diff(remote VectorClock) VectorClock {
	out := make(VectorClock)
	for o, localRS := range vc {
		diff := localRS.Difference(remote[o])
		if len(diff) > 0 {
			out[o] = diff
		}
	}
	return out
}

// StateHash returns a deterministic 8-byte digest of the entire VectorClock.
func (vc VectorClock) StateHash() [8]byte {
	origins := make([]Origin, 0, len(vc))
	for o, rs := range vc {
		if len(rs) > 0 {
			origins = append(origins, o)
		}
	}
	sort.Slice(origins, func(i, j int) bool {
		if origins[i].Node != origins[j].Node {
			return origins[i].Node < origins[j].Node
		}
		return origins[i].Epoch < origins[j].Epoch
	})

	h := sha256.New()
	var buf [8]byte
	for _, o := range origins {
		h.Write([]byte(o.Node))
		h.Write([]byte{0})
		binary.BigEndian.PutUint16(buf[:2], o.Epoch)
		h.Write(buf[:2])
		rs := vc[o]
		binary.BigEndian.PutUint32(buf[:4], uint32(len(rs)))
		h.Write(buf[:4])
		for _, r := range rs {
			binary.BigEndian.PutUint32(buf[:4], r.Start)
			binary.BigEndian.PutUint32(buf[4:8], r.End)
			h.Write(buf[:8])
		}
	}
	sum := h.Sum(nil)
	var out [8]byte
	copy(out[:], sum[:8])
	return out
}
