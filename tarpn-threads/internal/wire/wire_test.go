package wire

import (
	"bytes"
	"fmt"
	"testing"

	"tarpn-threads/internal/model"
)

func TestBase91RoundTrip(t *testing.T) {
	inputs := [][]byte{
		{},
		{0},
		{0xFF, 0x00, 0x0D, 0x0A, 0x01, 0x7F},
		[]byte("Hello TARPN packet radio at 300 baud!"),
	}
	big := make([]byte, 1024)
	for i := range big {
		big[i] = byte(i * 37)
	}
	inputs = append(inputs, big)

	for _, in := range inputs {
		enc := Base91Encode(in)
		for _, c := range enc {
			if c == '\r' || c == '\n' || c == 0 || c == ' ' || c >= 0x7f {
				t.Fatalf("unsafe wire char 0x%02x in base91 output", c)
			}
		}
		dec, err := Base91Decode(enc)
		if err != nil {
			t.Fatalf("decode err: %v", err)
		}
		if !bytes.Equal(in, dec) {
			t.Fatalf("mismatch for len %d", len(in))
		}
	}
}

func TestVersionNegotiation(t *testing.T) {
	v, caps, err := Negotiate(1, 2, CapDeflate|CapDeflateDictV1, 1, 1, CapDeflate)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if v != 1 || caps != CapDeflate {
		t.Fatalf("got v=%d caps=%x, want v=1 caps=%x", v, caps, CapDeflate)
	}
	if _, _, err := Negotiate(2, 3, 0, 1, 1, 0); err == nil {
		t.Fatalf("expected version mismatch error")
	}
}

func TestBatchCodecThreadingAndForwardCompat(t *testing.T) {
	rootID := model.MsgID{Node: "WA2M-1", Epoch: 0x1234, Seq: 1}
	reply1ID := model.MsgID{Node: "K4KDE-1", Epoch: 0x5678, Seq: 1}
	extData := []byte{0x01, 0x04, 'F', 'M', '1', '5'} // hypothetical v2 TLV grid square

	msgs := []model.Message{
		{
			ID:        rootID,
			Author:    "WA2M",
			CreatedAt: 1765000000,
			Subject:   "2m Yagi Build",
			Body:      "Hey everyone, got the 2m yagi mounted on the mast and SWR is 1.2:1!",
		},
		{
			ID:         reply1ID,
			Author:     "K4KDE",
			CreatedAt:  1765000060,
			ThreadRoot: &rootID,
			Body:       "Nice work! How is the signal quality on the north link now?",
		},
		{
			ID:         model.MsgID{Node: "WA2M-1", Epoch: 0x1234, Seq: 2},
			Author:     "N2IRZ", // visiting operator -> differs from origin base
			CreatedAt:  1765000120,
			ThreadRoot: &rootID,
			ReplyTo:    &reply1ID,
			Kind:       0,
			Body:       "Retries dropped from 15% down to 1% at 1200 baud, copying solid!",
			ExtBlob:    extData,
		},
		{
			// Future unknown message kind preserved end-to-end
			ID:         model.MsgID{Node: "WA2M-1", Epoch: 0x1234, Seq: 3},
			Author:     "WA2M",
			CreatedAt:  1765000180,
			ThreadRoot: &rootID,
			Kind:       7,
			Body:       "",
			ExtBlob:    []byte{0x02, 0x02, 0xAA, 0xBB},
		},
	}

	line, err := EncodeLine(Frame{
		Type:     FrameMsgBatch,
		MsgBatch: &MsgBatch{HasMore: true, Messages: msgs},
	}, DefaultCaps)
	if err != nil {
		t.Fatalf("encode err: %v", err)
	}

	rawTextLen := 0
	for _, m := range msgs {
		rawTextLen += len(m.Subject) + len(m.Body) + len(m.ExtBlob)
	}
	t.Logf("4-message threaded batch: raw text=%dB -> on-air wire=%dB (%.1f%% of raw)",
		rawTextLen, len(line), float64(len(line))*100/float64(rawTextLen))

	dec, err := DecodeLine(line)
	if err != nil {
		t.Fatalf("decode err: %v", err)
	}
	if dec.Type != FrameMsgBatch || dec.MsgBatch == nil || !dec.MsgBatch.HasMore {
		t.Fatalf("unexpected decoded frame header: %+v", dec)
	}
	if len(dec.MsgBatch.Messages) != len(msgs) {
		t.Fatalf("got %d msgs, want %d", len(dec.MsgBatch.Messages), len(msgs))
	}
	for i, want := range msgs {
		got := dec.MsgBatch.Messages[i]
		if got.ID != want.ID || got.Author != want.Author || got.CreatedAt != want.CreatedAt ||
			got.Subject != want.Subject || got.Body != want.Body || got.Kind != want.Kind ||
			!bytes.Equal(got.ExtBlob, want.ExtBlob) {
			t.Fatalf("msg[%d] mismatch:\ngot:  %+v\nwant: %+v", i, got, want)
		}
		if (got.ThreadRoot == nil) != (want.ThreadRoot == nil) || (got.ThreadRoot != nil && *got.ThreadRoot != *want.ThreadRoot) {
			t.Fatalf("msg[%d] thread_root mismatch: got %v want %v", i, got.ThreadRoot, want.ThreadRoot)
		}
		if (got.ReplyTo == nil) != (want.ReplyTo == nil) || (got.ReplyTo != nil && *got.ReplyTo != *want.ReplyTo) {
			t.Fatalf("msg[%d] reply_to mismatch: got %v want %v", i, got.ReplyTo, want.ReplyTo)
		}
	}

	// Verify CRC corruption detection.
	corrupt := append([]byte(nil), line...)
	corrupt[len(corrupt)/2] ^= 0x01
	if _, err := DecodeLine(corrupt); err == nil {
		t.Fatalf("expected error on corrupted frame")
	}

	// Verify non-frame LinBPQ banner returns ErrNotAFrame.
	if _, err := DecodeLine([]byte("*** Connected to NODE2\r\n")); err != ErrNotAFrame {
		t.Fatalf("expected ErrNotAFrame, got %v", err)
	}
}

func TestSingleMessageAndBacklogWireBudget(t *testing.T) {
	single := []model.Message{{
		ID:        model.MsgID{Node: "WA2M-1", Epoch: 1, Seq: 42},
		Author:    "WA2M",
		CreatedAt: 1765000000,
		Body:      "Hey Bob, did you get the 2m yagi pointed north yet?",
	}}
	line, err := EncodeLine(Frame{Type: FrameMsgBatch, MsgBatch: &MsgBatch{Messages: single}}, DefaultCaps)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Single 51B message -> %dB total on wire (incl. prefix, CRC16, Base91, CR)", len(line))

	// 20-message partition backlog
	backlog := make([]model.Message, 20)
	root := model.MsgID{Node: "TEST1-1", Epoch: 1, Seq: 1}
	for i := range backlog {
		var tr *model.MsgID
		if i > 0 {
			tr = &root
		}
		backlog[i] = model.Message{
			ID:         model.MsgID{Node: fmt.Sprintf("TEST%d-1", (i%4)+1), Epoch: 1, Seq: uint32(i/4 + 1)},
			Author:     fmt.Sprintf("TEST%d", (i%4)+1),
			CreatedAt:  1765000000 + int64(i*45),
			ThreadRoot: tr,
			Body:       fmt.Sprintf("Checking link status on port %d after the rain, retries look good and signal is solid 73", (i%3)+1),
		}
	}
	bline, err := EncodeLine(Frame{Type: FrameMsgBatch, MsgBatch: &MsgBatch{Messages: backlog}}, DefaultCaps)
	if err != nil {
		t.Fatal(err)
	}
	raw := 0
	for _, m := range backlog {
		raw += len(m.Body)
	}
	t.Logf("20-msg backlog: raw body=%dB -> on-air wire=%dB (%.1f B/msg, %.1f%% of raw)",
		raw, len(bline), float64(len(bline))/20.0, float64(len(bline))*100/float64(raw))
}

func TestSyncHorizonWireRoundTrip(t *testing.T) {
	vc := model.VectorClock{
		{Node: "WA2M-2", Epoch: 1}: {{Start: 1, End: 500}},
	}
	svLine, err := EncodeLine(Frame{
		Type: FrameStateVec,
		StateVec: &StateVec{
			HasNegotiation:  true,
			NegotiatedProto: 1,
			NegotiatedCaps:  DefaultCaps,
			Node:            "WA2M-2",
			Epoch:           1,
			Clock:           vc,
			SyncSince:       1790000000,
		},
	}, DefaultCaps)
	if err != nil {
		t.Fatal(err)
	}
	gotSV, err := DecodeLine(svLine)
	if err != nil {
		t.Fatal(err)
	}
	if gotSV.StateVec == nil || gotSV.StateVec.SyncSince != 1790000000 {
		t.Fatalf("expected SyncSince=1790000000, got %+v", gotSV.StateVec)
	}

	okLine, err := EncodeLine(Frame{
		Type: FrameOK,
		OK: &OK{
			NegotiatedProto: 1,
			NegotiatedCaps:  DefaultCaps,
			Node:            "WA2M-2",
			Epoch:           1,
			Skipped:         vc,
		},
	}, DefaultCaps)
	if err != nil {
		t.Fatal(err)
	}
	gotOK, err := DecodeLine(okLine)
	if err != nil {
		t.Fatal(err)
	}
	if gotOK.OK == nil || gotOK.OK.Skipped[model.Origin{Node: "WA2M-2", Epoch: 1}].Count() != 500 {
		t.Fatalf("expected Skipped 1..500, got %+v", gotOK.OK)
	}
}
