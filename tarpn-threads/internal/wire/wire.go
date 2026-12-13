package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"tarpn-threads/internal/model"
)

const (
	ProtoMin uint8 = 1
	ProtoMax uint8 = 1

	// Negotiated hop capabilities.
	CapDeflate       uint32 = 1 << 0
	CapDeflateDictV1 uint32 = 1 << 1
	CapBinary        uint32 = 1 << 2 // reserved for future 8-bit clean transports
	CapSyncHorizon   uint32 = 1 << 3 // supports StateVec.SyncSince and OK.Skipped

	DefaultCaps uint32 = CapDeflate | CapDeflateDictV1 | CapSyncHorizon

	FramePrefix      = '!'
	MaxRawFrameBytes = 32768
)

const (
	FrameHello    uint8 = 1
	FrameOK       uint8 = 2
	FrameStateVec uint8 = 3
	FrameMsgBatch uint8 = 4
	FrameAck      uint8 = 5
	FrameBye      uint8 = 6
	FrameErr      uint8 = 7
)

const (
	FrameFlagDeflate       uint8 = 1 << 0
	FrameFlagDeflateDictV1 uint8 = 1 << 1
)

const (
	MsgFlagHasThreadRoot uint8 = 1 << 0
	MsgFlagHasReplyTo    uint8 = 1 << 1
	MsgFlagHasSubject    uint8 = 1 << 2
	MsgFlagAuthorDiffers uint8 = 1 << 3
	MsgFlagHasKind       uint8 = 1 << 4
	MsgFlagHasExt        uint8 = 1 << 5
)

const (
	ErrCodeUnsupportedVersion uint8 = 1
	ErrCodeBadFrame           uint8 = 2
	ErrCodeBusy               uint8 = 3
)

var (
	ErrNotAFrame     = errors.New("line is not a protocol frame")
	ErrBadCRC        = errors.New("frame crc mismatch")
	ErrTruncated     = errors.New("truncated frame")
	ErrFrameTooLarge = errors.New("frame exceeds maximum size")
)

type Hello struct {
	ProtoMin  uint8
	ProtoMax  uint8
	Caps      uint32
	Node      string
	Epoch     uint16
	StateHash [8]byte
}

type OK struct {
	NegotiatedProto uint8
	NegotiatedCaps  uint32
	Node            string
	Epoch           uint16
	StateHash       [8]byte
	Skipped         model.VectorClock // optional ranges skipped due to peer/local sync horizon
}

type StateVec struct {
	HasNegotiation  bool
	NegotiatedProto uint8
	NegotiatedCaps  uint32
	Node            string
	Epoch           uint16
	Clock           model.VectorClock
	SyncSince       int64 // optional min created_at Unix timestamp for KindChat backlog
}

type MsgBatch struct {
	HasMore  bool
	Messages []model.Message
}

type Ack struct {
	StateHash [8]byte
	Accepted  model.VectorClock
}

type Bye struct{}

type ErrFrame struct {
	Code    uint8
	Message string
}

// Frame is the decoded wire frame envelope.
type Frame struct {
	Type     uint8
	Hello    *Hello
	OK       *OK
	StateVec *StateVec
	MsgBatch *MsgBatch
	Ack      *Ack
	Bye      *Bye
	Err      *ErrFrame
}

// Negotiate computes the highest mutually supported protocol version and capability bitmask.
func Negotiate(localMin, localMax uint8, localCaps uint32, remoteMin, remoteMax uint8, remoteCaps uint32) (uint8, uint32, error) {
	minV := localMin
	if remoteMin > minV {
		minV = remoteMin
	}
	maxV := localMax
	if remoteMax < maxV {
		maxV = remoteMax
	}
	if minV > maxV {
		return 0, 0, fmt.Errorf("incompatible protocol versions local=[%d..%d] remote=[%d..%d]", localMin, localMax, remoteMin, remoteMax)
	}
	return maxV, localCaps & remoteCaps, nil
}

// EncodeLine encodes a frame into an ASCII-safe wire line `!<base91>\r`.
// negotiatedCaps determines whether compression may be applied (FrameHello is never compressed).
func EncodeLine(f Frame, negotiatedCaps uint32) ([]byte, error) {
	var body []byte
	var err error
	allowCompress := true

	switch f.Type {
	case FrameHello:
		allowCompress = false
		body, err = encodeHello(f.Hello)
	case FrameOK:
		body, err = encodeOK(f.OK)
	case FrameStateVec:
		body, err = encodeStateVec(f.StateVec)
	case FrameMsgBatch:
		body, err = encodeMsgBatch(f.MsgBatch)
	case FrameAck:
		body, err = encodeAck(f.Ack)
	case FrameBye:
		allowCompress = false
		body = nil
	case FrameErr:
		allowCompress = false
		body, err = encodeErr(f.Err)
	default:
		return nil, fmt.Errorf("unknown frame type %d", f.Type)
	}
	if err != nil {
		return nil, err
	}
	if len(body) > MaxRawFrameBytes {
		return nil, ErrFrameTooLarge
	}

	var flags uint8
	payload := body
	if allowCompress && len(body) >= 24 {
		if negotiatedCaps&CapDeflateDictV1 != 0 {
			if c, cerr := compressDeflate(body, true); cerr == nil && len(c) < len(payload) {
				payload = c
				flags = FrameFlagDeflateDictV1
			}
		} else if negotiatedCaps&CapDeflate != 0 {
			if c, cerr := compressDeflate(body, false); cerr == nil && len(c) < len(payload) {
				payload = c
				flags = FrameFlagDeflate
			}
		}
	}

	inner := make([]byte, 2+len(payload)+2)
	inner[0] = f.Type
	inner[1] = flags
	copy(inner[2:], payload)
	crc := CRC16CCITT(inner[:2+len(payload)])
	binary.BigEndian.PutUint16(inner[2+len(payload):], crc)

	enc := Base91Encode(inner)
	// Terminate with CRLF so LinBPQ CMDPORT (HOST) flushes immediately to RF;
	// LinBPQ strips LF on the air, so RF still carries only a single CR.
	line := make([]byte, 1+len(enc)+2)
	line[0] = FramePrefix
	copy(line[1:], enc)
	line[len(line)-2] = '\r'
	line[len(line)-1] = '\n'
	return line, nil
}

// DecodeLine parses a wire line (with or without trailing CR/LF).
// Returns ErrNotAFrame for non-protocol lines (such as LinBPQ banners/CTEXT).
func DecodeLine(line []byte) (Frame, error) {
	trimmed := bytes.TrimRight(line, "\r\n")
	if len(trimmed) < 2 || trimmed[0] != FramePrefix {
		return Frame{}, ErrNotAFrame
	}
	inner, err := Base91Decode(trimmed[1:])
	if err != nil {
		return Frame{}, err
	}
	if len(inner) < 4 {
		return Frame{}, ErrTruncated
	}
	wantCRC := binary.BigEndian.Uint16(inner[len(inner)-2:])
	gotCRC := CRC16CCITT(inner[:len(inner)-2])
	if wantCRC != gotCRC {
		return Frame{}, ErrBadCRC
	}

	ftype := inner[0]
	flags := inner[1]
	payload := inner[2 : len(inner)-2]

	switch {
	case flags&FrameFlagDeflateDictV1 != 0:
		payload, err = decompressDeflate(payload, true, MaxRawFrameBytes)
		if err != nil {
			return Frame{}, err
		}
	case flags&FrameFlagDeflate != 0:
		payload, err = decompressDeflate(payload, false, MaxRawFrameBytes)
		if err != nil {
			return Frame{}, err
		}
	}

	out := Frame{Type: ftype}
	switch ftype {
	case FrameHello:
		h, err := decodeHello(payload)
		if err != nil {
			return Frame{}, err
		}
		out.Hello = h
	case FrameOK:
		ok, err := decodeOK(payload)
		if err != nil {
			return Frame{}, err
		}
		out.OK = ok
	case FrameStateVec:
		sv, err := decodeStateVec(payload)
		if err != nil {
			return Frame{}, err
		}
		out.StateVec = sv
	case FrameMsgBatch:
		mb, err := decodeMsgBatch(payload)
		if err != nil {
			return Frame{}, err
		}
		out.MsgBatch = mb
	case FrameAck:
		ack, err := decodeAck(payload)
		if err != nil {
			return Frame{}, err
		}
		out.Ack = ack
	case FrameBye:
		out.Bye = &Bye{}
	case FrameErr:
		ef, err := decodeErr(payload)
		if err != nil {
			return Frame{}, err
		}
		out.Err = ef
	default:
		return Frame{}, fmt.Errorf("unknown frame type %d", ftype)
	}
	return out, nil
}

// --- low-level binary helpers ---

type writer struct {
	buf bytes.Buffer
}

func (w *writer) u8(v uint8) { w.buf.WriteByte(v) }
func (w *writer) u16(v uint16) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	w.buf.Write(b[:])
}
func (w *writer) uvar(v uint64) {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(b[:], v)
	w.buf.Write(b[:n])
}
func (w *writer) svar(v int64) {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutVarint(b[:], v)
	w.buf.Write(b[:n])
}
func (w *writer) bytes(p []byte) {
	w.uvar(uint64(len(p)))
	w.buf.Write(p)
}
func (w *writer) str(s string) {
	w.uvar(uint64(len(s)))
	w.buf.WriteString(s)
}

type reader struct {
	b []byte
}

func (r *reader) u8() (uint8, error) {
	if len(r.b) < 1 {
		return 0, ErrTruncated
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v, nil
}
func (r *reader) u16() (uint16, error) {
	if len(r.b) < 2 {
		return 0, ErrTruncated
	}
	v := binary.BigEndian.Uint16(r.b[:2])
	r.b = r.b[2:]
	return v, nil
}
func (r *reader) uvar() (uint64, error) {
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		return 0, ErrTruncated
	}
	r.b = r.b[n:]
	return v, nil
}
func (r *reader) svar() (int64, error) {
	v, n := binary.Varint(r.b)
	if n <= 0 {
		return 0, ErrTruncated
	}
	r.b = r.b[n:]
	return v, nil
}
func (r *reader) fixed(n int) ([]byte, error) {
	if len(r.b) < n {
		return nil, ErrTruncated
	}
	out := make([]byte, n)
	copy(out, r.b[:n])
	r.b = r.b[n:]
	return out, nil
}
func (r *reader) bytes(maxLen int) ([]byte, error) {
	n, err := r.uvar()
	if err != nil {
		return nil, err
	}
	if n > uint64(maxLen) || n > uint64(len(r.b)) {
		return nil, ErrTruncated
	}
	out := make([]byte, n)
	copy(out, r.b[:n])
	r.b = r.b[n:]
	return out, nil
}
func (r *reader) str(maxLen int) (string, error) {
	p, err := r.bytes(maxLen)
	if err != nil {
		return "", err
	}
	return string(p), nil
}

// --- frame encoders/decoders ---

func encodeHello(h *Hello) ([]byte, error) {
	if h == nil {
		return nil, errors.New("nil Hello")
	}
	var w writer
	w.u8(h.ProtoMin)
	w.u8(h.ProtoMax)
	w.uvar(uint64(h.Caps))
	w.str(model.NormalizeCall(h.Node))
	w.u16(h.Epoch)
	w.buf.Write(h.StateHash[:])
	return w.buf.Bytes(), nil
}

func decodeHello(b []byte) (*Hello, error) {
	r := &reader{b: b}
	pmin, err := r.u8()
	if err != nil {
		return nil, err
	}
	pmax, err := r.u8()
	if err != nil {
		return nil, err
	}
	caps, err := r.uvar()
	if err != nil {
		return nil, err
	}
	node, err := r.str(16)
	if err != nil {
		return nil, err
	}
	epoch, err := r.u16()
	if err != nil {
		return nil, err
	}
	sh, err := r.fixed(8)
	if err != nil {
		return nil, err
	}
	h := &Hello{
		ProtoMin: pmin,
		ProtoMax: pmax,
		Caps:     uint32(caps),
		Node:     model.NormalizeCall(node),
		Epoch:    epoch,
	}
	copy(h.StateHash[:], sh)
	return h, nil
}

func encodeOK(ok *OK) ([]byte, error) {
	if ok == nil {
		return nil, errors.New("nil OK")
	}
	var w writer
	w.u8(ok.NegotiatedProto)
	w.uvar(uint64(ok.NegotiatedCaps))
	w.str(model.NormalizeCall(ok.Node))
	w.u16(ok.Epoch)
	w.buf.Write(ok.StateHash[:])
	if len(ok.Skipped) > 0 {
		writeVectorClock(&w, ok.Skipped)
	}
	return w.buf.Bytes(), nil
}

func decodeOK(b []byte) (*OK, error) {
	r := &reader{b: b}
	proto, err := r.u8()
	if err != nil {
		return nil, err
	}
	caps, err := r.uvar()
	if err != nil {
		return nil, err
	}
	node, err := r.str(16)
	if err != nil {
		return nil, err
	}
	epoch, err := r.u16()
	if err != nil {
		return nil, err
	}
	sh, err := r.fixed(8)
	if err != nil {
		return nil, err
	}
	ok := &OK{
		NegotiatedProto: proto,
		NegotiatedCaps:  uint32(caps),
		Node:            model.NormalizeCall(node),
		Epoch:           epoch,
	}
	copy(ok.StateHash[:], sh)
	if len(r.b) > 0 {
		skipped, err := readVectorClock(r)
		if err != nil {
			return nil, err
		}
		ok.Skipped = skipped
	}
	return ok, nil
}

func writeVectorClock(w *writer, vc model.VectorClock) {
	origins := make([]model.Origin, 0, len(vc))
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
	w.uvar(uint64(len(origins)))
	for _, o := range origins {
		w.str(o.Node)
		w.u16(o.Epoch)
		rs := vc[o]
		w.uvar(uint64(len(rs)))
		var prevEnd uint32
		for i, rg := range rs {
			if i == 0 {
				w.uvar(uint64(rg.Start))
			} else {
				w.uvar(uint64(rg.Start - prevEnd))
			}
			w.uvar(uint64(rg.End - rg.Start))
			prevEnd = rg.End
		}
	}
}

func readVectorClock(r *reader) (model.VectorClock, error) {
	nOrigins, err := r.uvar()
	if err != nil {
		return nil, err
	}
	if nOrigins > 4096 {
		return nil, ErrFrameTooLarge
	}
	vc := make(model.VectorClock, nOrigins)
	for i := uint64(0); i < nOrigins; i++ {
		node, err := r.str(16)
		if err != nil {
			return nil, err
		}
		epoch, err := r.u16()
		if err != nil {
			return nil, err
		}
		nRanges, err := r.uvar()
		if err != nil {
			return nil, err
		}
		if nRanges > 4096 {
			return nil, ErrFrameTooLarge
		}
		var rs model.RangeSet
		var prevEnd uint32
		for j := uint64(0); j < nRanges; j++ {
			delta, err := r.uvar()
			if err != nil {
				return nil, err
			}
			span, err := r.uvar()
			if err != nil {
				return nil, err
			}
			var start uint32
			if j == 0 {
				start = uint32(delta)
			} else {
				start = prevEnd + uint32(delta)
			}
			end := start + uint32(span)
			rs.AddRange(start, end)
			prevEnd = end
		}
		vc[model.Origin{Node: model.NormalizeCall(node), Epoch: epoch}] = rs
	}
	return vc, nil
}

func encodeStateVec(sv *StateVec) ([]byte, error) {
	if sv == nil {
		return nil, errors.New("nil StateVec")
	}
	var w writer
	if sv.HasNegotiation {
		w.u8(1)
		w.u8(sv.NegotiatedProto)
		w.uvar(uint64(sv.NegotiatedCaps))
		w.str(model.NormalizeCall(sv.Node))
		w.u16(sv.Epoch)
	} else {
		w.u8(0)
	}
	writeVectorClock(&w, sv.Clock)
	if sv.SyncSince > 0 {
		w.uvar(uint64(sv.SyncSince))
	}
	return w.buf.Bytes(), nil
}

func decodeStateVec(b []byte) (*StateVec, error) {
	r := &reader{b: b}
	hasNeg, err := r.u8()
	if err != nil {
		return nil, err
	}
	sv := &StateVec{HasNegotiation: hasNeg != 0}
	if sv.HasNegotiation {
		proto, err := r.u8()
		if err != nil {
			return nil, err
		}
		caps, err := r.uvar()
		if err != nil {
			return nil, err
		}
		node, err := r.str(16)
		if err != nil {
			return nil, err
		}
		epoch, err := r.u16()
		if err != nil {
			return nil, err
		}
		sv.NegotiatedProto = proto
		sv.NegotiatedCaps = uint32(caps)
		sv.Node = model.NormalizeCall(node)
		sv.Epoch = epoch
	}
	vc, err := readVectorClock(r)
	if err != nil {
		return nil, err
	}
	sv.Clock = vc
	if len(r.b) > 0 {
		since, err := r.uvar()
		if err != nil {
			return nil, err
		}
		sv.SyncSince = int64(since)
	}
	return sv, nil
}

func encodeMsgBatch(mb *MsgBatch) ([]byte, error) {
	if mb == nil {
		return nil, errors.New("nil MsgBatch")
	}
	var w writer
	if mb.HasMore {
		w.u8(1)
	} else {
		w.u8(0)
	}

	// Build intern tables for Origins and differing Authors.
	originIdx := make(map[model.Origin]uint64)
	var origins []model.Origin
	addOrigin := func(o model.Origin) uint64 {
		o.Node = model.NormalizeCall(o.Node)
		if idx, ok := originIdx[o]; ok {
			return idx
		}
		idx := uint64(len(origins))
		originIdx[o] = idx
		origins = append(origins, o)
		return idx
	}

	authorIdx := make(map[string]uint64)
	var authors []string
	addAuthor := func(a string) uint64 {
		a = model.NormalizeCall(a)
		if idx, ok := authorIdx[a]; ok {
			return idx
		}
		idx := uint64(len(authors))
		authorIdx[a] = idx
		authors = append(authors, a)
		return idx
	}

	var baseTS int64
	if len(mb.Messages) > 0 {
		baseTS = mb.Messages[0].CreatedAt
		for _, m := range mb.Messages[1:] {
			if m.CreatedAt < baseTS {
				baseTS = m.CreatedAt
			}
		}
	}
	for _, m := range mb.Messages {
		addOrigin(m.ID.Origin())
		if m.ThreadRoot != nil {
			addOrigin(m.ThreadRoot.Origin())
		}
		if m.ReplyTo != nil {
			addOrigin(m.ReplyTo.Origin())
		}
		normAuthor := model.NormalizeCall(m.Author)
		if normAuthor != "" && normAuthor != model.BaseCall(m.ID.Node) {
			addAuthor(normAuthor)
		}
	}

	w.svar(baseTS)
	w.uvar(uint64(len(origins)))
	for _, o := range origins {
		w.str(o.Node)
		w.u16(o.Epoch)
	}
	w.uvar(uint64(len(authors)))
	for _, a := range authors {
		w.str(a)
	}

	w.uvar(uint64(len(mb.Messages)))
	lastSeq := make(map[uint64]int64)
	for _, m := range mb.Messages {
		oidx := addOrigin(m.ID.Origin())
		normAuthor := model.NormalizeCall(m.Author)
		authorDiffers := normAuthor != "" && normAuthor != model.BaseCall(m.ID.Node)

		var flags uint8
		if m.ThreadRoot != nil {
			flags |= MsgFlagHasThreadRoot
		}
		if m.ReplyTo != nil {
			flags |= MsgFlagHasReplyTo
		}
		if m.Subject != "" {
			flags |= MsgFlagHasSubject
		}
		if authorDiffers {
			flags |= MsgFlagAuthorDiffers
		}
		if m.Kind != 0 {
			flags |= MsgFlagHasKind
		}
		if len(m.ExtBlob) > 0 {
			flags |= MsgFlagHasExt
		}

		w.u8(flags)
		w.uvar(oidx)
		seqDelta := int64(m.ID.Seq) - lastSeq[oidx]
		lastSeq[oidx] = int64(m.ID.Seq)
		w.svar(seqDelta)
		w.svar(m.CreatedAt - baseTS)

		if m.ThreadRoot != nil {
			w.uvar(addOrigin(m.ThreadRoot.Origin()))
			w.uvar(uint64(m.ThreadRoot.Seq))
		}
		if m.ReplyTo != nil {
			w.uvar(addOrigin(m.ReplyTo.Origin()))
			w.uvar(uint64(m.ReplyTo.Seq))
		}
		if authorDiffers {
			w.uvar(addAuthor(normAuthor))
		}
		if m.Kind != 0 {
			w.u8(m.Kind)
		}
		if m.Subject != "" {
			w.str(m.Subject)
		}
		w.str(m.Body)
		if len(m.ExtBlob) > 0 {
			w.bytes(m.ExtBlob)
		}
	}
	return w.buf.Bytes(), nil
}

func decodeMsgBatch(b []byte) (*MsgBatch, error) {
	r := &reader{b: b}
	hasMore, err := r.u8()
	if err != nil {
		return nil, err
	}
	baseTS, err := r.svar()
	if err != nil {
		return nil, err
	}
	nOrigins, err := r.uvar()
	if err != nil {
		return nil, err
	}
	if nOrigins > 4096 {
		return nil, ErrFrameTooLarge
	}
	origins := make([]model.Origin, nOrigins)
	for i := uint64(0); i < nOrigins; i++ {
		node, err := r.str(16)
		if err != nil {
			return nil, err
		}
		epoch, err := r.u16()
		if err != nil {
			return nil, err
		}
		origins[i] = model.Origin{Node: model.NormalizeCall(node), Epoch: epoch}
	}
	nAuthors, err := r.uvar()
	if err != nil {
		return nil, err
	}
	if nAuthors > 4096 {
		return nil, ErrFrameTooLarge
	}
	authors := make([]string, nAuthors)
	for i := uint64(0); i < nAuthors; i++ {
		a, err := r.str(16)
		if err != nil {
			return nil, err
		}
		authors[i] = model.NormalizeCall(a)
	}

	nMsgs, err := r.uvar()
	if err != nil {
		return nil, err
	}
	if nMsgs > 2048 {
		return nil, ErrFrameTooLarge
	}
	msgs := make([]model.Message, 0, nMsgs)
	lastSeq := make(map[uint64]int64)
	for i := uint64(0); i < nMsgs; i++ {
		flags, err := r.u8()
		if err != nil {
			return nil, err
		}
		oidx, err := r.uvar()
		if err != nil || oidx >= nOrigins {
			return nil, ErrTruncated
		}
		seqDelta, err := r.svar()
		if err != nil {
			return nil, err
		}
		seq := lastSeq[oidx] + seqDelta
		if seq <= 0 {
			return nil, fmt.Errorf("invalid decoded seq %d", seq)
		}
		lastSeq[oidx] = seq

		tsDelta, err := r.svar()
		if err != nil {
			return nil, err
		}

		orig := origins[oidx]
		m := model.Message{
			ID:        model.MsgID{Node: orig.Node, Epoch: orig.Epoch, Seq: uint32(seq)},
			Author:    model.BaseCall(orig.Node),
			CreatedAt: baseTS + tsDelta,
		}

		if flags&MsgFlagHasThreadRoot != 0 {
			trIdx, err := r.uvar()
			if err != nil || trIdx >= nOrigins {
				return nil, ErrTruncated
			}
			trSeq, err := r.uvar()
			if err != nil {
				return nil, err
			}
			trOrig := origins[trIdx]
			m.ThreadRoot = &model.MsgID{Node: trOrig.Node, Epoch: trOrig.Epoch, Seq: uint32(trSeq)}
		}
		if flags&MsgFlagHasReplyTo != 0 {
			rtIdx, err := r.uvar()
			if err != nil || rtIdx >= nOrigins {
				return nil, ErrTruncated
			}
			rtSeq, err := r.uvar()
			if err != nil {
				return nil, err
			}
			rtOrig := origins[rtIdx]
			m.ReplyTo = &model.MsgID{Node: rtOrig.Node, Epoch: rtOrig.Epoch, Seq: uint32(rtSeq)}
		}
		if flags&MsgFlagAuthorDiffers != 0 {
			aIdx, err := r.uvar()
			if err != nil || aIdx >= nAuthors {
				return nil, ErrTruncated
			}
			m.Author = authors[aIdx]
		}
		if flags&MsgFlagHasKind != 0 {
			k, err := r.u8()
			if err != nil {
				return nil, err
			}
			m.Kind = k
		}
		if flags&MsgFlagHasSubject != 0 {
			subj, err := r.str(model.MaxSubjectBytes)
			if err != nil {
				return nil, err
			}
			m.Subject = subj
		}
		body, err := r.str(model.MaxPayloadBytes)
		if err != nil {
			return nil, err
		}
		m.Body = body
		if flags&MsgFlagHasExt != 0 {
			ext, err := r.bytes(model.MaxPayloadBytes)
			if err != nil {
				return nil, err
			}
			m.ExtBlob = ext
		}
		if err := m.Validate(); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return &MsgBatch{
		HasMore:  hasMore != 0,
		Messages: msgs,
	}, nil
}

func encodeAck(a *Ack) ([]byte, error) {
	if a == nil {
		return nil, errors.New("nil Ack")
	}
	var w writer
	w.buf.Write(a.StateHash[:])
	writeVectorClock(&w, a.Accepted)
	return w.buf.Bytes(), nil
}

func decodeAck(b []byte) (*Ack, error) {
	r := &reader{b: b}
	sh, err := r.fixed(8)
	if err != nil {
		return nil, err
	}
	vc, err := readVectorClock(r)
	if err != nil {
		return nil, err
	}
	a := &Ack{Accepted: vc}
	copy(a.StateHash[:], sh)
	return a, nil
}

func encodeErr(ef *ErrFrame) ([]byte, error) {
	if ef == nil {
		return nil, errors.New("nil ErrFrame")
	}
	var w writer
	w.u8(ef.Code)
	w.str(ef.Message)
	return w.buf.Bytes(), nil
}

func decodeErr(b []byte) (*ErrFrame, error) {
	r := &reader{b: b}
	code, err := r.u8()
	if err != nil {
		return nil, err
	}
	msg, err := r.str(128)
	if err != nil {
		return nil, err
	}
	return &ErrFrame{Code: code, Message: msg}, nil
}
