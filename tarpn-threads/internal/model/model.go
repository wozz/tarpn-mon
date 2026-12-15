package model

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	// KindChat is a normal user text message (0 bytes on wire).
	KindChat uint8 = 0
	// KindSetName sets the display name for Author (Body = display name, <= 32B).
	KindSetName uint8 = 1
	// KindSetThreadTitle sets/updates the title of ThreadRoot (Body = title, <= 64B).
	KindSetThreadTitle uint8 = 2
	// KindNodeAnnounce advertises a tarpn-threads node's dial target and direct RF neighbors.
	KindNodeAnnounce uint8 = 3
	// KindEditMessage replaces the displayed body of ReplyTo (must match original Author).
	KindEditMessage uint8 = 4

	// MaxDisplayNameBytes caps operator display names.
	MaxDisplayNameBytes = 32
	// MaxSubjectBytes caps optional thread titles.
	MaxSubjectBytes = 64
	// MaxNodeAnnounceBytes caps KindNodeAnnounce JSON payloads.
	MaxNodeAnnounceBytes = 512
	// MaxPayloadBytes caps len(Body)+len(ExtBlob) to protect 300-baud links.
	MaxPayloadBytes = 2048
)

// NodeAnnouncement is the compact JSON payload of a KindNodeAnnounce control message.
type NodeAnnouncement struct {
	DialCall      string   `json:"d,omitempty"` // optional direct-connect SSID (e.g. "WA2M-5")
	DirectConnect bool     `json:"x,omitempty"` // true if connecting to DialCall enters tarpn-threads directly
	Command       string   `json:"c,omitempty"` // remote command when DirectConnect is false (empty => "TCHAT")
	Neighbors     []string `json:"n,omitempty"` // sorted direct 1-hop RF neighbor node callsigns
}

// Normalized returns a canonical copy of a NodeAnnouncement.
func (a NodeAnnouncement) Normalized() NodeAnnouncement {
	out := NodeAnnouncement{
		DialCall:      NormalizeCall(a.DialCall),
		DirectConnect: a.DirectConnect,
		Command:       strings.TrimSpace(a.Command),
	}
	if out.Command == "TCHAT" {
		out.Command = ""
	}
	if len(a.Neighbors) > 0 {
		seen := make(map[string]struct{}, len(a.Neighbors))
		for _, n := range a.Neighbors {
			cn := NormalizeCall(n)
			if cn == "" {
				continue
			}
			if _, ok := seen[cn]; !ok {
				seen[cn] = struct{}{}
				out.Neighbors = append(out.Neighbors, cn)
			}
		}
		sort.Strings(out.Neighbors)
	}
	return out
}

// Equal reports whether two normalized NodeAnnouncements carry identical routing data.
func (a NodeAnnouncement) Equal(b NodeAnnouncement) bool {
	na, nb := a.Normalized(), b.Normalized()
	if na.DialCall != nb.DialCall || na.DirectConnect != nb.DirectConnect || na.Command != nb.Command {
		return false
	}
	if len(na.Neighbors) != len(nb.Neighbors) {
		return false
	}
	for i := range na.Neighbors {
		if na.Neighbors[i] != nb.Neighbors[i] {
			return false
		}
	}
	return true
}

// EncodeNodeAnnouncement serializes a canonical NodeAnnouncement for a KindNodeAnnounce body.
func EncodeNodeAnnouncement(a NodeAnnouncement) (string, error) {
	b, err := json.Marshal(a.Normalized())
	if err != nil {
		return "", err
	}
	if len(b) > MaxNodeAnnounceBytes {
		return "", fmt.Errorf("node announcement exceeds %d bytes", MaxNodeAnnounceBytes)
	}
	return string(b), nil
}

// ParseNodeAnnouncement decodes a KindNodeAnnounce body.
func ParseNodeAnnouncement(body string) (NodeAnnouncement, error) {
	var a NodeAnnouncement
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		return NodeAnnouncement{}, fmt.Errorf("invalid node announcement json: %w", err)
	}
	return a.Normalized(), nil
}

// Origin uniquely identifies a sequence stream produced by one node incarnation.
type Origin struct {
	Node  string `json:"node"`
	Epoch uint16 `json:"epoch"`
}

func (o Origin) String() string {
	return fmt.Sprintf("%s:%04x", o.Node, o.Epoch)
}

// MsgID is the immutable globally unique identifier of a message.
type MsgID struct {
	Node  string `json:"node"`
	Epoch uint16 `json:"epoch"`
	Seq   uint32 `json:"seq"`
}

func (id MsgID) Origin() Origin {
	return Origin{Node: id.Node, Epoch: id.Epoch}
}

func (id MsgID) IsZero() bool {
	return id.Node == "" && id.Epoch == 0 && id.Seq == 0
}

func (id MsgID) String() string {
	return fmt.Sprintf("%s:%04x:%d", id.Node, id.Epoch, id.Seq)
}

// ParseMsgID parses "NODE:EEEE:SEQ".
func ParseMsgID(s string) (MsgID, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return MsgID{}, fmt.Errorf("invalid message id %q", s)
	}
	node := NormalizeCall(parts[0])
	if node == "" {
		return MsgID{}, fmt.Errorf("empty node in message id %q", s)
	}
	ep, err := strconv.ParseUint(parts[1], 16, 16)
	if err != nil {
		return MsgID{}, fmt.Errorf("invalid epoch in message id %q: %w", s, err)
	}
	seq, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil || seq == 0 {
		return MsgID{}, fmt.Errorf("invalid seq in message id %q", s)
	}
	return MsgID{Node: node, Epoch: uint16(ep), Seq: uint32(seq)}, nil
}

// Message represents an immutable event in tarpn-threads.
type Message struct {
	ID         MsgID  `json:"id"`
	Author     string `json:"author"`
	CreatedAt  int64  `json:"created_at"`
	ReceivedAt int64  `json:"received_at,omitempty"`
	ThreadRoot *MsgID `json:"thread_root,omitempty"`
	ReplyTo    *MsgID `json:"reply_to,omitempty"`
	Subject    string `json:"subject,omitempty"`
	Kind       uint8  `json:"kind"`
	Body       string `json:"body"`
	// ExtBlob carries opaque TLV extensions for forward compatibility across older nodes.
	ExtBlob []byte `json:"ext_blob,omitempty"`
	// View-only resolved edit metadata (not persisted on the wire; original body stays immutable in DB).
	EditedAt     int64  `json:"edited_at,omitempty"`
	OriginalBody string `json:"original_body,omitempty"`
}

// Validate checks bounds and canonicalizes callsigns.
func (m *Message) Validate() error {
	m.ID.Node = NormalizeCall(m.ID.Node)
	if m.ID.Node == "" || m.ID.Seq == 0 {
		return fmt.Errorf("message missing valid id")
	}
	m.Author = NormalizeCall(m.Author)
	if m.Author == "" {
		m.Author = BaseCall(m.ID.Node)
	}
	if m.ThreadRoot != nil {
		m.ThreadRoot.Node = NormalizeCall(m.ThreadRoot.Node)
		if m.ThreadRoot.IsZero() || m.ThreadRoot.Seq == 0 {
			return fmt.Errorf("invalid thread_root")
		}
	}
	if m.ReplyTo != nil {
		m.ReplyTo.Node = NormalizeCall(m.ReplyTo.Node)
		if m.ReplyTo.IsZero() || m.ReplyTo.Seq == 0 {
			return fmt.Errorf("invalid reply_to")
		}
		if m.ThreadRoot == nil {
			// A direct reply_to without thread_root implicitly threads under reply_to.
			cp := *m.ReplyTo
			m.ThreadRoot = &cp
		}
	}
	if len(m.Subject) > MaxSubjectBytes {
		return fmt.Errorf("subject exceeds %d bytes", MaxSubjectBytes)
	}
	if len(m.Body)+len(m.ExtBlob) > MaxPayloadBytes {
		return fmt.Errorf("payload exceeds %d bytes", MaxPayloadBytes)
	}
	switch m.Kind {
	case KindChat:
		if strings.TrimSpace(m.Body) == "" {
			return fmt.Errorf("empty chat body")
		}
	case KindSetName:
		m.Body = strings.TrimSpace(m.Body)
		if len(m.Body) > MaxDisplayNameBytes {
			return fmt.Errorf("display name exceeds %d bytes", MaxDisplayNameBytes)
		}
		m.ThreadRoot = nil
		m.ReplyTo = nil
		m.Subject = ""
	case KindSetThreadTitle:
		m.Body = strings.TrimSpace(m.Body)
		if m.ThreadRoot == nil {
			return fmt.Errorf("thread title control message requires thread_root")
		}
		if len(m.Body) > MaxSubjectBytes {
			return fmt.Errorf("thread title exceeds %d bytes", MaxSubjectBytes)
		}
		m.ReplyTo = nil
		m.Subject = ""
	case KindNodeAnnounce:
		m.Body = strings.TrimSpace(m.Body)
		if len(m.Body) > MaxNodeAnnounceBytes {
			return fmt.Errorf("node announcement exceeds %d bytes", MaxNodeAnnounceBytes)
		}
		if _, err := ParseNodeAnnouncement(m.Body); err != nil {
			return err
		}
		m.ThreadRoot = nil
		m.ReplyTo = nil
		m.Subject = ""
	case KindEditMessage:
		if m.ReplyTo == nil {
			return fmt.Errorf("edit control message requires reply_to")
		}
		if strings.TrimSpace(m.Body) == "" {
			return fmt.Errorf("empty edit body")
		}
		m.Subject = ""
	}
	return nil
}

// NormalizeCall uppercases and trims an amateur radio callsign.
func NormalizeCall(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

// BaseCall strips any -SSID suffix from a callsign (e.g. "WA2M-1" -> "WA2M").
func BaseCall(call string) string {
	c := NormalizeCall(call)
	if idx := strings.IndexByte(c, '-'); idx >= 0 {
		return c[:idx]
	}
	return c
}
