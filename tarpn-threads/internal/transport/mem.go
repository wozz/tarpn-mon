package transport

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"tarpn-threads/internal/model"
)

// MemLinkStats tracks exact wire bytes exchanged over an in-memory link in tests.
type MemLinkStats struct {
	BytesAtoB atomic.Int64
	BytesBtoA atomic.Int64
	Connects  atomic.Int64
}

// MemNetwork is an in-memory multi-node transport with cut/heal partitions and byte counters.
type MemNetwork struct {
	mu       sync.RWMutex
	handlers map[string]func(Conn)
	aliases  map[string]string // optional routable SSID (e.g. "WA2M-5") -> canonical nodeCall ("WA2M-2")
	topos    map[string]TopologySnapshot
	cutLinks map[string]bool
	stats    map[string]*MemLinkStats
	onHeard  map[string]func(call string, port int)
}

func NewMemNetwork() *MemNetwork {
	return &MemNetwork{
		handlers: make(map[string]func(Conn)),
		aliases:  make(map[string]string),
		topos:    make(map[string]TopologySnapshot),
		cutLinks: make(map[string]bool),
		stats:    make(map[string]*MemLinkStats),
		onHeard:  make(map[string]func(call string, port int)),
	}
}

// RegisterAlias maps an application SSID (e.g. "WA2M-5") to a node's handler ("WA2M-2").
func (n *MemNetwork) RegisterAlias(aliasCall, nodeCall string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.aliases[model.NormalizeCall(aliasCall)] = model.NormalizeCall(nodeCall)
}

// SetTopology configures the local ROUTES/NODES snapshot returned by QueryTopology for nodeCall.
func (n *MemNetwork) SetTopology(nodeCall string, topo TopologySnapshot) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.topos[model.NormalizeCall(nodeCall)] = topo
}

func linkKey(a, b string) string {
	a, b = model.NormalizeCall(a), model.NormalizeCall(b)
	if a < b {
		return a + "<->" + b
	}
	return b + "<->" + a
}

func (n *MemNetwork) Cut(a, b string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cutLinks[linkKey(a, b)] = true
}

func (n *MemNetwork) Heal(a, b string) {
	n.mu.Lock()
	delete(n.cutLinks, linkKey(a, b))
	a, b = model.NormalizeCall(a), model.NormalizeCall(b)
	ha := n.onHeard[a]
	hb := n.onHeard[b]
	n.mu.Unlock()

	// Simulate passive RF beacon heard upon link recovery!
	if ha != nil {
		go ha(b, 1)
	}
	if hb != nil {
		go hb(a, 1)
	}
}

func (n *MemNetwork) Stats(a, b string) *MemLinkStats {
	k := linkKey(a, b)
	n.mu.Lock()
	defer n.mu.Unlock()
	st, ok := n.stats[k]
	if !ok {
		st = &MemLinkStats{}
		n.stats[k] = st
	}
	return st
}

func (n *MemNetwork) NodeTransport(nodeCall string) *MemNodeTransport {
	return &MemNodeTransport{
		net:      n,
		nodeCall: model.NormalizeCall(nodeCall),
	}
}

// MemNodeTransport implements Transport for a single node inside MemNetwork.
type MemNodeTransport struct {
	net      *MemNetwork
	nodeCall string
}

func (t *MemNodeTransport) Listen(ctx context.Context, onConn func(Conn)) error {
	t.net.mu.Lock()
	t.net.handlers[t.nodeCall] = onConn
	t.net.mu.Unlock()
	<-ctx.Done()
	t.net.mu.Lock()
	delete(t.net.handlers, t.nodeCall)
	t.net.mu.Unlock()
	return nil
}

func (t *MemNodeTransport) StartMonitor(ctx context.Context, onHeard func(call string, port int)) {
	t.net.mu.Lock()
	t.net.onHeard[t.nodeCall] = onHeard
	t.net.mu.Unlock()
}

func (t *MemNodeTransport) QueryTopology(ctx context.Context) (TopologySnapshot, error) {
	t.net.mu.RLock()
	topo, ok := t.net.topos[t.nodeCall]
	t.net.mu.RUnlock()
	if !ok {
		return TopologySnapshot{}, nil
	}
	return topo, nil
}

func (t *MemNodeTransport) Dial(ctx context.Context, peer PeerConfig) (Conn, error) {
	peer = peer.Normalized()
	target := peer.DialCall
	if target == "" {
		target = peer.Call
	}

	t.net.mu.RLock()
	if resolved, ok := t.net.aliases[target]; ok {
		target = resolved
	} else if resolved, ok := t.net.aliases[peer.Call]; ok {
		target = resolved
	}
	k := linkKey(t.nodeCall, target)
	cut := t.net.cutLinks[k]
	handler := t.net.handlers[target]
	t.net.mu.RUnlock()

	if cut {
		return nil, fmt.Errorf("link %s is down", k)
	}
	if handler == nil {
		return nil, fmt.Errorf("%w: node %s is offline", ErrAppUnavailable, target)
	}

	st := t.net.Stats(t.nodeCall, target)
	st.Connects.Add(1)

	c1, c2 := net.Pipe()
	aToB := t.nodeCall < target
	wc1 := &countingConn{Conn: c1, net: t.net, key: k, txCounter: &st.BytesAtoB}
	wc2 := &countingConn{Conn: c2, net: t.net, key: k, txCounter: &st.BytesBtoA}
	if !aToB {
		wc1.txCounter = &st.BytesBtoA
		wc2.txCounter = &st.BytesAtoB
	}

	go handler(NewLineConn(wc2, nil, t.nodeCall, nil))
	return NewLineConn(wc1, nil, target, nil), nil
}

type countingConn struct {
	net.Conn
	net       *MemNetwork
	key       string
	txCounter *atomic.Int64
}

func (c *countingConn) Write(p []byte) (int, error) {
	c.net.mu.RLock()
	cut := c.net.cutLinks[c.key]
	c.net.mu.RUnlock()
	if cut {
		_ = c.Conn.Close()
		return 0, fmt.Errorf("link %s cut during write", c.key)
	}
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.txCounter.Add(int64(n))
	}
	return n, err
}
