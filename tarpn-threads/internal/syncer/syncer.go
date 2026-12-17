package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/store"
	"tarpn-threads/internal/transport"
	"tarpn-threads/internal/wire"
)

// errPeerBye is returned internally when a peer sends a clean FrameBye while we start a new linger round.
var errPeerBye = errors.New("peer closed session with BYE")

// Options tunes syncer timers, batch budgets, and discovery/overlay routing.
type Options struct {
	ProtoMin          uint8
	ProtoMax          uint8
	Caps              uint32
	LingerDuration    time.Duration // Keep warm connection open after sync for live bursts (0 = close immediately)
	RelayCoalesce     time.Duration // Wait briefly before relaying remote messages to batch bursts
	BatchPause        time.Duration // Polite pause between large backlog chunks on slow links
	GlareDelay        time.Duration // Wait time for lexicographically larger callsign on passive heal
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	ReadTimeout       time.Duration
	LiveWindowSec          int64
	SyncMaxAgeSec          int64 // Max age of KindChat messages pushed over RF (default 7d = 604800; <0 = unlimited)
	InitialSyncLookbackSec int64 // New-node lookback before installed_at (default 0 = since install; <0 = use SyncMaxAgeSec)
	MaxBatchMsgs           int
	MaxBatchBytes          int
	SyncOnStartup     bool
	DisablePeriodicAE bool // Keep true for strict zero-idle RF traffic

	// Discovery & least-hop overlay routing options.
	// DiscoveryMode: "auto" (default when no static peers) or "static" (hand-edited peers only, disables all auto-discovery/pruning).
	DiscoveryMode        string
	AdvertiseDialCall    string        // Optional local routable SSID (e.g. "WA2M-5") announced in KindNodeAnnounce
	AdvertiseDirect      bool          // True if connecting to AdvertiseDialCall enters tarpn-threads directly without TCHAT
	DiscoverSSID         int           // Routable SSID to auto-discover in local LinBPQ NODES (default 5; -1 disables)
	DiscoverAliasPrefix  string        // Optional NetROM alias prefix filter for DiscoverSSID (e.g. "TH")
	ProbeDirectNeighbors *bool         // One-shot TCHAT probe for unknown direct ROUTES neighbors (default true in auto mode)
	TopologyInterval     time.Duration // Local LinBPQ R R / N refresh interval (0 RF TX; default 60s)
	NegativeCacheTTL     time.Duration // Negative probe cache TTL (default 24h)
	UnhealthyAfterFails  int           // Consecutive outbound failures before failing over to standby peers (default 2)
}

func boolPtr(v bool) *bool { return &v }

func DefaultOptions() Options {
	return Options{
		ProtoMin:             wire.ProtoMin,
		ProtoMax:             wire.ProtoMax,
		Caps:                 wire.DefaultCaps,
		LingerDuration:         15 * time.Minute,
		RelayCoalesce:        1500 * time.Millisecond,
		BatchPause:           500 * time.Millisecond,
		GlareDelay:             15 * time.Second,
		InitialBackoff:         30 * time.Second,
		MaxBackoff:             60 * time.Minute,
		ReadTimeout:            240 * time.Second,
		LiveWindowSec:          1800,
		SyncMaxAgeSec:          7 * 24 * 3600,
		InitialSyncLookbackSec: 0,
		MaxBatchMsgs:           25,
		MaxBatchBytes:        3072,
		SyncOnStartup:        true,
		DisablePeriodicAE:    true,
		DiscoverSSID:         5,
		ProbeDirectNeighbors: boolPtr(true),
		TopologyInterval:     60 * time.Second,
		NegativeCacheTTL:     24 * time.Hour,
		UnhealthyAfterFails:  2,
	}
}

func (o Options) withDefaults(hasStaticPeers bool) Options {
	d := DefaultOptions()
	if o.ProtoMin == 0 {
		o.ProtoMin = d.ProtoMin
	}
	if o.ProtoMax == 0 {
		o.ProtoMax = d.ProtoMax
	}
	if o.Caps == 0 {
		o.Caps = d.Caps
	}
	if o.InitialBackoff == 0 {
		o.InitialBackoff = d.InitialBackoff
	}
	if o.MaxBackoff == 0 {
		o.MaxBackoff = d.MaxBackoff
	}
	if o.ReadTimeout == 0 {
		o.ReadTimeout = d.ReadTimeout
	}
	if o.LiveWindowSec == 0 {
		o.LiveWindowSec = d.LiveWindowSec
	}
	if o.SyncMaxAgeSec == 0 {
		o.SyncMaxAgeSec = d.SyncMaxAgeSec
	} else if o.SyncMaxAgeSec < 0 {
		o.SyncMaxAgeSec = 0 // explicitly unlimited
	}
	if o.MaxBatchMsgs == 0 {
		o.MaxBatchMsgs = d.MaxBatchMsgs
	}
	if o.MaxBatchBytes == 0 {
		o.MaxBatchBytes = d.MaxBatchBytes
	}
	if o.DiscoveryMode == "" {
		if hasStaticPeers {
			o.DiscoveryMode = DiscoveryModeStatic
		} else {
			o.DiscoveryMode = DiscoveryModeAuto
		}
	}
	if o.DiscoverSSID == 0 {
		o.DiscoverSSID = d.DiscoverSSID
	} else if o.DiscoverSSID < 0 {
		o.DiscoverSSID = 0 // explicitly disabled
	}
	if o.ProbeDirectNeighbors == nil {
		o.ProbeDirectNeighbors = d.ProbeDirectNeighbors
	}
	if o.TopologyInterval == 0 {
		o.TopologyInterval = d.TopologyInterval
	}
	if o.NegativeCacheTTL == 0 {
		o.NegativeCacheTTL = d.NegativeCacheTTL
	}
	if o.UnhealthyAfterFails <= 0 {
		o.UnhealthyAfterFails = d.UnhealthyAfterFails
	}
	o.AdvertiseDialCall = model.NormalizeCall(o.AdvertiseDialCall)
	return o
}

func (o Options) probeDirectEnabled() bool {
	return o.ProbeDirectNeighbors != nil && *o.ProbeDirectNeighbors
}

// PeerStatus is exposed via HTTP/WS status endpoints.
type PeerStatus struct {
	Call           string `json:"call"`
	DialCall       string `json:"dial_call,omitempty"`
	DirectConnect  bool   `json:"direct_connect,omitempty"`
	Mode           string `json:"mode"`
	Port           int    `json:"port,omitempty"`
	Role           string `json:"role"`
	Source         string `json:"source,omitempty"`
	CoveredBy      string `json:"covered_by,omitempty"`
	Quality        int    `json:"quality,omitempty"`
	Active         bool   `json:"active"`
	Dirty          bool   `json:"dirty"`
	PendingOut     uint64 `json:"pending_out"`
	LastSyncAt     int64  `json:"last_sync_at"`
	TxBytes        int64  `json:"tx_bytes"`
	RxBytes        int64  `json:"rx_bytes"`
	SyncCount      int64  `json:"sync_count"`
	LastError      string `json:"last_error,omitempty"`
	NegotiatedVer  uint8  `json:"negotiated_ver,omitempty"`
	NegotiatedCaps uint32 `json:"negotiated_caps,omitempty"`
}

type peerRuntime struct {
	cfg            transport.PeerConfig
	role           string
	source         string
	coveredBy      string
	quality        int
	consecFails    int
	lastFailKind   UnhealthyKind
	active         bool
	activeID       uint64
	nextID         uint64
	dialing        bool
	outboundCancel context.CancelFunc
	nudgeCh        chan struct{} // wakes an active lingering session when new messages arrive
	backoff        time.Duration
	lastHeardAt    time.Time
	lastAttemptAt  time.Time
	retryTimer     *time.Timer
	glareTimer     *time.Timer
	negProto       uint8
	negCaps        uint32
}

// Syncer orchestrates store-and-forward anti-entropy across peers.
type Syncer struct {
	store     *store.Store
	transport transport.Transport
	opts      Options
	log       *slog.Logger

	mu            sync.Mutex
	reconcileMu   sync.Mutex
	peers         map[string]*peerRuntime
	peerList      []string
	staticSeeds   map[string]transport.PeerConfig
	lastTopo      transport.TopologySnapshot
	topoTriggerCh chan struct{}
	onNewMsg      []func([]model.Message)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func New(st *store.Store, tr transport.Transport, peers []transport.PeerConfig, opts Options, log *slog.Logger) *Syncer {
	if log == nil {
		log = slog.Default()
	}
	effOpts := opts.withDefaults(len(peers) > 0)
	s := &Syncer{
		store:         st,
		transport:     tr,
		opts:          effOpts,
		log:           log,
		peers:         make(map[string]*peerRuntime, len(peers)),
		staticSeeds:   make(map[string]transport.PeerConfig, len(peers)),
		topoTriggerCh: make(chan struct{}, 1),
	}
	initRole := PeerRoleStatic
	initSrc := "static"
	if effOpts.DiscoveryMode == DiscoveryModeAuto {
		initRole = PeerRoleActive
		initSrc = "manual"
	}
	for _, p := range peers {
		p = p.Normalized()
		if p.Call == "" || p.Call == st.LocalNode() {
			continue
		}
		if _, exists := s.peers[p.Call]; exists {
			continue
		}
		s.staticSeeds[p.Call] = p
		s.peers[p.Call] = &peerRuntime{
			cfg:     p,
			role:    initRole,
			source:  initSrc,
			nudgeCh: make(chan struct{}, 1),
			backoff: s.opts.InitialBackoff,
		}
		s.peerList = append(s.peerList, p.Call)
	}
	return s
}

// SubscribeNewMessages registers a callback fired whenever local or remote messages are stored.
func (s *Syncer) SubscribeNewMessages(fn func([]model.Message)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onNewMsg = append(s.onNewMsg, fn)
}

func (s *Syncer) emitNewMessages(msgs []model.Message) {
	if len(msgs) == 0 {
		return
	}
	hasAnnounce := false
	for _, m := range msgs {
		if m.Kind == model.KindNodeAnnounce && m.ID.Node != s.store.LocalNode() {
			hasAnnounce = true
			break
		}
	}
	s.mu.Lock()
	subs := append([]func([]model.Message){}, s.onNewMsg...)
	s.mu.Unlock()
	for _, fn := range subs {
		fn(msgs)
	}
	if hasAnnounce && s.opts.DiscoveryMode == DiscoveryModeAuto {
		go s.reconcileTopology()
	}
}

// Start launches the inbound listener, passive RF monitor, and optional startup sync.
func (s *Syncer) Start(parent context.Context) error {
	s.ctx, s.cancel = context.WithCancel(parent)

	// Start inbound CMDPORT listener.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.transport.Listen(s.ctx, func(c transport.Conn) {
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handleInbound(c)
			}()
		}); err != nil && s.ctx.Err() == nil {
			s.log.Error("transport listen exited", "err", err)
		}
	}()

	// Start passive RF monitor (0 RF TX) for automatic link-heal detection.
	s.transport.StartMonitor(s.ctx, s.OnPeerHeard)

	// In auto mode, launch local LinBPQ topology refresh & least-hop overlay discovery loop (0 idle RF TX).
	if s.opts.DiscoveryMode == DiscoveryModeAuto {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.discoveryLoop(s.ctx)
		}()
	}

	if s.opts.SyncOnStartup {
		s.mu.Lock()
		var calls []string
		for _, call := range s.peerList {
			if pr := s.peers[call]; pr != nil && pr.role != PeerRoleStandby && pr.role != PeerRoleProbe {
				calls = append(calls, call)
			}
		}
		s.mu.Unlock()
		for _, call := range calls {
			_ = s.store.MarkPeerDirty(call, true)
			// Use deterministic glare tie-breaker on startup as well.
			delay := time.Duration(100+rand.Intn(300)) * time.Millisecond
			if s.store.LocalNode() > call && s.opts.GlareDelay > 0 {
				delay = s.opts.GlareDelay
			}
			s.scheduleOutbound(call, delay, false)
		}
	}
	return nil
}

// Stop shuts down active sessions and listeners gracefully.
func (s *Syncer) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Lock()
	for _, pr := range s.peers {
		if pr.retryTimer != nil {
			pr.retryTimer.Stop()
		}
		if pr.glareTimer != nil {
			pr.glareTimer.Stop()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// PostLocalMessage creates a new locally-authored message and immediately triggers neighbor sync.
func (s *Syncer) PostLocalMessage(author, body, subject string, threadRoot, replyTo *model.MsgID, kind uint8, extBlob []byte) (model.Message, error) {
	msg, err := s.store.CreateLocalMessage(author, body, subject, threadRoot, replyTo, kind, extBlob)
	if err != nil {
		return model.Message{}, err
	}
	s.emitNewMessages([]model.Message{msg})
	s.notifyPeersOfNewData("", 0)
	return msg, nil
}

// TriggerSync manually triggers an immediate sync attempt with a specific peer (or all active peers if empty).
func (s *Syncer) TriggerSync(peerCall string) {
	peerCall = model.NormalizeCall(peerCall)
	s.mu.Lock()
	var targets []string
	if peerCall == "" {
		for _, call := range s.peerList {
			if pr := s.peers[call]; pr != nil && pr.role != PeerRoleStandby && pr.role != PeerRoleProbe {
				targets = append(targets, call)
			}
		}
	} else if _, ok := s.peers[peerCall]; ok {
		targets = []string{peerCall}
	}
	s.mu.Unlock()

	for _, p := range targets {
		_ = s.store.MarkPeerDirty(p, true)
		s.nudgeOrDial(p, 0, true)
	}
}

// OnPeerHeard is invoked by the passive RF monitor when a station is heard on air.
func (s *Syncer) OnPeerHeard(call string, port int) {
	call = model.NormalizeCall(call)
	if call == "" || call == s.store.LocalNode() {
		return
	}
	now := time.Now()
	s.mu.Lock()
	pr, ok := s.peers[call]
	if !ok {
		s.mu.Unlock()
		// Unknown station heard on RF: in auto mode, nudge local LinBPQ ROUTES/NODES refresh (0 RF TX).
		if s.opts.DiscoveryMode == DiscoveryModeAuto {
			s.triggerTopologyRefresh()
		}
		return
	}
	if pr.role == PeerRoleStandby || pr.role == PeerRoleProbe {
		pr.lastHeardAt = now
		s.mu.Unlock()
		return
	}
	// For direct L2 peers, only accept frames actually heard on that neighbor's RF port.
	if pr.cfg.Mode == "l2" && pr.cfg.Port > 0 && port > 0 && port != pr.cfg.Port {
		s.mu.Unlock()
		return
	}
	prevHeard := pr.lastHeardAt
	pr.lastHeardAt = now
	if pr.active {
		s.mu.Unlock()
		return
	}
	// A genuine link-heal transition requires the peer to have been truly silent/offline
	// (default >= 5 minutes on real RF links; immediate in fast unit tests where InitialBackoff < 1s).
	// On a live-but-marginal link where the peer regularly sends <RR>/ID/NODES every 20-90s,
	// prevHeard stays recent so onPeerHeard NEVER resets exponential backoff or floods <CON REQ>s!
	silentThreshold := 5 * time.Minute
	minAttemptGap := s.opts.InitialBackoff
	if s.opts.InitialBackoff < time.Second {
		silentThreshold = 0
		minAttemptGap = 0
	}
	wasSilent := prevHeard.IsZero() || now.Sub(prevHeard) >= silentThreshold
	tooSoonAfterAttempt := !pr.lastAttemptAt.IsZero() && now.Sub(pr.lastAttemptAt) < minAttemptGap
	if !wasSilent || tooSoonAfterAttempt {
		s.mu.Unlock()
		return
	}
	// If we've already attempted and failed recently without an actual silence outage, respect backoff.
	if pr.consecFails > 0 && prevHeard.IsZero() && !pr.lastAttemptAt.IsZero() && now.Sub(pr.lastAttemptAt) < pr.backoff {
		s.mu.Unlock()
		return
	}
	// True link heal detected — reset backoff!
	pr.backoff = s.opts.InitialBackoff
	s.mu.Unlock()

	st := s.store.GetPeerStats(call)
	missing := s.store.LocalClock().Diff(s.store.PeerKnown(call))
	if !st.Dirty && len(missing) == 0 {
		return // Already in sync — ZERO RF TX!
	}

	s.log.Info("passive RF monitor heard dirty peer after silence, scheduling heal sync", "peer", call, "port", port)
	// Glare avoidance: lexicographically smaller callsign initiates first.
	delay := time.Duration(100+rand.Intn(300)) * time.Millisecond
	if s.store.LocalNode() > call && s.opts.GlareDelay > 0 {
		delay = s.opts.GlareDelay
	}
	s.scheduleOutbound(call, delay, true)
}

// Status returns per-peer sync and traffic metrics.
func (s *Syncer) Status() []PeerStatus {
	localClock := s.store.LocalClock()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]PeerStatus, 0, len(s.peerList))
	for _, call := range s.peerList {
		pr := s.peers[call]
		ps := s.store.GetPeerStats(call)
		diff := localClock.Diff(s.store.PeerKnown(call))
		var pending uint64
		for _, rs := range diff {
			pending += rs.Count()
		}
		out = append(out, PeerStatus{
			Call:           call,
			DialCall:       pr.cfg.DialCall,
			DirectConnect:  pr.cfg.DirectConnect,
			Mode:           pr.cfg.Mode,
			Port:           pr.cfg.Port,
			Role:           pr.role,
			Source:         pr.source,
			CoveredBy:      pr.coveredBy,
			Quality:        pr.quality,
			Active:         pr.active,
			Dirty:          ps.Dirty || pending > 0,
			PendingOut:     pending,
			LastSyncAt:     ps.LastSyncAt,
			TxBytes:        ps.TxBytes,
			RxBytes:        ps.RxBytes,
			SyncCount:      ps.SyncCount,
			LastError:      ps.LastError,
			NegotiatedVer:  pr.negProto,
			NegotiatedCaps: pr.negCaps,
		})
	}
	return out
}

func (s *Syncer) notifyPeersOfNewData(excludePeer string, coalesce time.Duration) {
	localClock := s.store.LocalClock()
	s.mu.Lock()
	var targets []string
	for _, call := range s.peerList {
		if pr := s.peers[call]; pr != nil && pr.role != PeerRoleStandby && pr.role != PeerRoleProbe {
			targets = append(targets, call)
		}
	}
	s.mu.Unlock()

	for _, call := range targets {
		if call == excludePeer {
			continue
		}
		diff := localClock.Diff(s.store.PeerKnown(call))
		if len(diff) == 0 {
			continue
		}
		_ = s.store.MarkPeerDirty(call, true)
		s.nudgeOrDial(call, coalesce, false)
	}
}

func (s *Syncer) nudgeOrDial(call string, delay time.Duration, force bool) {
	s.mu.Lock()
	pr, ok := s.peers[call]
	if !ok {
		s.mu.Unlock()
		return
	}
	if pr.active {
		select {
		case pr.nudgeCh <- struct{}{}:
		default:
		}
		s.mu.Unlock()
		return
	}
	if force {
		pr.backoff = s.opts.InitialBackoff
	} else if pr.consecFails > 0 && pr.retryTimer != nil {
		// Peer is already marked dirty and waiting on exponential backoff; do not
		// cancel its backoff timer and re-hammer a failing RF link on every new chat line.
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.scheduleOutbound(call, delay, false)
}

func (s *Syncer) scheduleOutbound(call string, delay time.Duration, isGlare bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}
	pr, ok := s.peers[call]
	if !ok || pr.active {
		return
	}
	if isGlare {
		if pr.glareTimer != nil {
			return // already scheduled
		}
		pr.glareTimer = time.AfterFunc(delay, func() {
			s.mu.Lock()
			pr.glareTimer = nil
			s.mu.Unlock()
			s.startOutbound(call)
		})
		return
	}
	if pr.retryTimer != nil {
		pr.retryTimer.Stop()
	}
	if delay <= 0 {
		pr.retryTimer = nil
		go s.startOutbound(call)
		return
	}
	pr.retryTimer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		pr.retryTimer = nil
		s.mu.Unlock()
		s.startOutbound(call)
	})
}

func (s *Syncer) startOutbound(call string) {
	s.mu.Lock()
	if s.ctx == nil || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	pr, ok := s.peers[call]
	if !ok || pr.active || pr.role == PeerRoleStandby {
		s.mu.Unlock()
		return
	}
	// Cancel any pending timers for this peer.
	if pr.retryTimer != nil {
		pr.retryTimer.Stop()
		pr.retryTimer = nil
	}
	if pr.glareTimer != nil {
		pr.glareTimer.Stop()
		pr.glareTimer = nil
	}
	sessCtx, sessCancel := context.WithCancel(s.ctx)
	pr.nextID++
	myID := pr.nextID
	pr.active = true
	pr.activeID = myID
	pr.dialing = true
	pr.lastAttemptAt = time.Now()
	pr.outboundCancel = sessCancel
	cfg := pr.cfg
	isProbe := pr.role == PeerRoleProbe
	s.mu.Unlock()

	s.wg.Add(1)
	defer s.wg.Done()

	var txBytes, rxBytes int64
	var syncErr error
	var dialSucceeded bool

	// Always check if new data arrived for this peer while the session was closing.
	defer func() {
		s.mu.Lock()
		stillActiveRole := pr.role != PeerRoleStandby && pr.role != PeerRoleProbe
		s.mu.Unlock()
		if stillActiveRole && syncErr == nil && s.ctx.Err() == nil && len(s.store.LocalClock().Diff(s.store.PeerKnown(call))) > 0 {
			s.scheduleOutbound(call, 1500*time.Millisecond, false)
		}
	}()

	defer func() {
		sessCancel()
		var needReconcile bool
		s.mu.Lock()
		// Only clear active state if we are still the owning session (not superseded by a yielded inbound session).
		superseded := pr.activeID != myID
		if !superseded {
			pr.active = false
			pr.dialing = false
			pr.outboundCancel = nil
		}
		if superseded {
			s.mu.Unlock()
			return
		}
		if isProbe && pr.role == PeerRoleProbe {
			succeeded := syncErr == nil || s.store.GetPeerStats(call).SyncCount > 0
			s.mu.Unlock()
			s.onProbeResult(call, succeeded, dialSucceeded, syncErr)
			return
		}
		if syncErr == nil {
			wasUnhealthy := pr.consecFails >= s.opts.UnhealthyAfterFails
			pr.consecFails = 0
			pr.lastFailKind = UnhealthyNone
			pr.backoff = s.opts.InitialBackoff
			if wasUnhealthy && s.opts.DiscoveryMode == DiscoveryModeAuto {
				needReconcile = true
			}
		} else if !s.store.GetPeerStats(call).Dirty && len(s.store.LocalClock().Diff(s.store.PeerKnown(call))) == 0 {
			// Already synced during this session before a benign linger EOF; stay idle!
			wasUnhealthy := pr.consecFails >= s.opts.UnhealthyAfterFails
			pr.consecFails = 0
			pr.lastFailKind = UnhealthyNone
			pr.backoff = s.opts.InitialBackoff
			syncErr = nil
			if wasUnhealthy && s.opts.DiscoveryMode == DiscoveryModeAuto {
				needReconcile = true
			}
		} else {
			prevFailKind := pr.lastFailKind
			if errors.Is(syncErr, transport.ErrAppUnavailable) {
				pr.lastFailKind = UnhealthyApp
			} else {
				pr.lastFailKind = UnhealthyRF
			}
			pr.consecFails++
			if s.opts.DiscoveryMode == DiscoveryModeAuto &&
				(pr.consecFails == s.opts.UnhealthyAfterFails ||
					(pr.consecFails > s.opts.UnhealthyAfterFails && prevFailKind != pr.lastFailKind)) {
				needReconcile = true
			}
			// Exponential backoff on failed RF dial/sync so we don't hammer a dead link.
			// Larger callsign adds glare delay so two peers never lockstep-collide on retries.
			delay := pr.backoff
			if s.store.LocalNode() > call && s.opts.GlareDelay > 0 {
				delay += s.opts.GlareDelay
			}
			pr.backoff *= 2
			if pr.backoff > s.opts.MaxBackoff {
				pr.backoff = s.opts.MaxBackoff
			}
			if s.ctx.Err() == nil && pr.role != PeerRoleStandby {
				if pr.retryTimer != nil {
					pr.retryTimer.Stop()
				}
				pr.retryTimer = time.AfterFunc(delay, func() {
					s.mu.Lock()
					pr.retryTimer = nil
					s.mu.Unlock()
					s.startOutbound(call)
				})
			}
		}
		s.mu.Unlock()

		if syncErr != nil {
			_ = s.store.RecordPeerTraffic(call, txBytes, rxBytes, false, syncErr.Error())
		} else {
			_ = s.store.RecordPeerTraffic(call, txBytes, rxBytes, true, "")
		}
		if needReconcile {
			go s.reconcileTopology()
		}
	}()

	conn, err := s.transport.Dial(sessCtx, cfg)
	s.mu.Lock()
	pr.dialing = false
	s.mu.Unlock()
	if err != nil {
		syncErr = err
		if !errors.Is(err, context.Canceled) {
			s.log.Info("outbound dial failed", "peer", call, "dial", cfg.DialCall, "mode", cfg.Mode, "port", cfg.Port, "err", err)
		}
		return
	}
	dialSucceeded = true
	defer conn.Close()

	txBytes, rxBytes, syncErr = s.runInitiatorSession(sessCtx, call, pr, conn)
	if syncErr != nil && !errors.Is(syncErr, context.Canceled) {
		s.log.Info("initiator session ended with error", "peer", call, "tx", txBytes, "rx", rxBytes, "err", syncErr)
	}
}

func (s *Syncer) handleInbound(conn transport.Conn) {
	defer conn.Close()
	sessCtx := s.ctx
	if sessCtx == nil {
		return
	}

	// Immediately pause any pending glare/retry timer (and cancel an in-flight outbound dial to the same peer)
	// so it cannot keep hammering a slow half-duplex RF link while we wait for the peer's initial HELLO.
	if hint := model.NormalizeCall(conn.PeerHint()); hint != "" {
		hintBase := model.BaseCall(hint)
		hasSSID := strings.Contains(hint, "-")
		s.mu.Lock()
		baseMatches := 0
		for call := range s.peers {
			if model.BaseCall(call) == hintBase {
				baseMatches++
			}
		}
		for call, pr := range s.peers {
			exact := call == hint
			uniqueBase := !hasSSID && model.BaseCall(call) == hintBase && baseMatches == 1
			if exact || model.BaseCall(call) == hintBase {
				if pr.glareTimer != nil {
					pr.glareTimer.Stop()
					pr.glareTimer = nil
				}
				if pr.retryTimer != nil {
					pr.retryTimer.Stop()
					pr.retryTimer = nil
				}
				if (exact || uniqueBase) && pr.active && pr.dialing && pr.outboundCancel != nil {
					pr.outboundCancel()
				}
			}
		}
		s.mu.Unlock()
	}

	// Read initial FrameHello to identify peer and negotiate protocol/caps.
	readCtx, cancel := context.WithTimeout(sessCtx, s.opts.ReadTimeout)
	f, rx, err := conn.ReadFrame(readCtx)
	cancel()
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.log.Info("inbound initial HELLO read failed", "peer_hint", conn.PeerHint(), "err", err)
		}
		return
	}
	if f.Type != wire.FrameHello || f.Hello == nil {
		_, _ = conn.WriteFrame(sessCtx, wire.Frame{
			Type: wire.FrameErr,
			Err:  &wire.ErrFrame{Code: wire.ErrCodeBadFrame, Message: "expected HELLO"},
		}, 0)
		return
	}

	peerCall := model.NormalizeCall(f.Hello.Node)
	if peerCall == "" {
		peerCall = conn.PeerHint()
	}
	if peerCall == "" || peerCall == s.store.LocalNode() {
		_, _ = conn.WriteFrame(sessCtx, wire.Frame{
			Type: wire.FrameErr,
			Err:  &wire.ErrFrame{Code: wire.ErrCodeBadFrame, Message: "refusing self-sync"},
		}, 0)
		return
	}

	// Glare resolution: if we have an active outbound attempt to peerCall, yield it if still dialing or our call > peer.
	s.mu.Lock()
	pr, known := s.peers[peerCall]
	s.mu.Unlock()

	var autoLearned bool
	if !known && s.opts.DiscoveryMode == DiscoveryModeAuto {
		pr = s.registerInboundPeer(peerCall)
		known = true
		autoLearned = true
	}

	s.mu.Lock()
	var myID uint64
	var recoveredUnhealthy bool
	if known {
		if pr.glareTimer != nil {
			pr.glareTimer.Stop()
			pr.glareTimer = nil
		}
		if pr.retryTimer != nil {
			pr.retryTimer.Stop()
			pr.retryTimer = nil
		}
		if pr.active {
			if pr.outboundCancel != nil && (pr.dialing || s.store.LocalNode() > peerCall) {
				pr.outboundCancel()
			} else {
				s.mu.Unlock()
				_, _ = conn.WriteFrame(sessCtx, wire.Frame{
					Type: wire.FrameErr,
					Err:  &wire.ErrFrame{Code: wire.ErrCodeBusy, Message: fmt.Sprintf("session active (%s)", s.store.LocalNode())},
				}, 0)
				s.log.Info("rejected duplicate inbound session (already active)", "peer", peerCall, "peer_hint", conn.PeerHint())
				return
			}
		}
		pr.nextID++
		myID = pr.nextID
		pr.active = true
		pr.activeID = myID
		pr.dialing = false
		pr.outboundCancel = nil
		pr.backoff = s.opts.InitialBackoff
		if pr.consecFails >= s.opts.UnhealthyAfterFails {
			recoveredUnhealthy = true
		}
		pr.consecFails = 0
	} else {
		pr = &peerRuntime{
			cfg:     transport.PeerConfig{Call: peerCall},
			nudgeCh: make(chan struct{}, 1),
			active:  true,
		}
	}
	s.mu.Unlock()

	if autoLearned || recoveredUnhealthy {
		go s.reconcileTopology()
	}

	var txBytes int64
	rxBytes := int64(rx)
	var syncErr error

	defer func() {
		s.mu.Lock()
		if known && pr.activeID == myID {
			pr.active = false
		}
		allowPushBack := known && pr.role != PeerRoleStandby && pr.role != PeerRoleProbe
		s.mu.Unlock()
		if peerCall != "" {
			if syncErr != nil {
				_ = s.store.RecordPeerTraffic(peerCall, txBytes, rxBytes, false, syncErr.Error())
			} else {
				_ = s.store.RecordPeerTraffic(peerCall, txBytes, rxBytes, true, "")
			}
		}
		// If new local/relayed data arrived for this peer while we were responder, push it after RF teardown settles.
		// On an errored teardown (RF disconnect/EOF), respect InitialBackoff + GlareDelay so responder and
		// initiator never collide head-on on a marginal half-duplex link.
		if allowPushBack && s.ctx.Err() == nil && len(s.store.LocalClock().Diff(s.store.PeerKnown(peerCall))) > 0 {
			delay := 1500 * time.Millisecond
			if s.opts.InitialBackoff < time.Second {
				delay = 25 * time.Millisecond
			} else if syncErr != nil {
				delay = s.opts.InitialBackoff
				if s.store.LocalNode() > peerCall && s.opts.GlareDelay > 0 {
					delay += s.opts.GlareDelay
				}
			}
			s.scheduleOutbound(peerCall, delay, false)
		}
	}()

	txAdd, rxAdd, err := s.runResponderSession(sessCtx, peerCall, pr, conn, f.Hello)
	txBytes += txAdd
	rxBytes += rxAdd
	syncErr = err
	if syncErr != nil && !errors.Is(syncErr, context.Canceled) {
		s.log.Info("responder session ended with error", "peer", peerCall, "tx", txBytes, "rx", rxBytes, "err", syncErr)
	} else {
		s.log.Debug("responder session finished cleanly", "peer", peerCall, "tx", txBytes, "rx", rxBytes)
	}
}

// runInitiatorSession executes bilateral sync rounds and optional warm linger.
func (s *Syncer) runInitiatorSession(ctx context.Context, peer string, pr *peerRuntime, conn transport.Conn) (int64, int64, error) {
	var txTotal, rxTotal int64

	doRound := func() (uint32, bool, error) {
		progressed := false
		// Snapshot localClock + hash atomically BEFORE writing FrameHello so messages posted
		// while FrameHello/FrameOK are in flight over slow RF are NEVER falsely marked known!
		helloClock := s.store.LocalClock()
		localHash := helloClock.StateHash()
		n, err := conn.WriteFrame(ctx, wire.Frame{
			Type: wire.FrameHello,
			Hello: &wire.Hello{
				ProtoMin:  s.opts.ProtoMin,
				ProtoMax:  s.opts.ProtoMax,
				Caps:      s.opts.Caps,
				Node:      s.store.LocalNode(),
				Epoch:     s.store.Epoch(),
				StateHash: localHash,
			},
		}, 0)
		txTotal += int64(n)
		if err != nil {
			return 0, false, err
		}

		var resp wire.Frame
		for {
			rctx, cancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
			rf, rn, err := conn.ReadFrame(rctx)
			cancel()
			rxTotal += int64(rn)
			if err != nil {
				return 0, false, err
			}
			// If responder sent a simultaneous reverse-Hello wake-up while we were sending Hello, skip it and read the actual reply.
			if rf.Type == wire.FrameHello {
				continue
			}
			resp = rf
			break
		}

		switch resp.Type {
		case wire.FrameBye:
			return 0, false, errPeerBye
		case wire.FrameErr:
			if resp.Err.Code == wire.ErrCodeBusy {
				if l := strings.LastIndexByte(resp.Err.Message, '('); l >= 0 {
					if r := strings.LastIndexByte(resp.Err.Message, ')'); r > l+1 {
						remoteNode := model.NormalizeCall(resp.Err.Message[l+1 : r])
						if remoteNode != "" && remoteNode != peer && remoteNode != s.store.LocalNode() {
							s.onRemoteIdentityLearned(peer, remoteNode, pr.cfg)
						}
					}
				}
			}
			return 0, false, fmt.Errorf("peer error %d: %s", resp.Err.Code, resp.Err.Message)
		case wire.FrameOK:
			remoteNode := model.NormalizeCall(resp.OK.Node)
			if remoteNode == s.store.LocalNode() {
				if s.opts.DiscoveryMode == DiscoveryModeAuto {
					_ = s.store.DeleteKnownPeer(peer)
					go s.reconcileTopology()
				}
				return 0, false, fmt.Errorf("refusing loopback self-sync with %s", resp.OK.Node)
			}
			if remoteNode != "" && remoteNode != peer {
				s.onRemoteIdentityLearned(peer, remoteNode, pr.cfg)
				peer = remoteNode
			}
			s.setPeerNeg(pr, resp.OK.NegotiatedProto, resp.OK.NegotiatedCaps)
			// Exact state match against the helloClock snapshot (never current LocalClock).
			_ = s.store.ReplacePeerKnown(peer, helloClock)
			return resp.OK.NegotiatedCaps, false, nil
		case wire.FrameStateVec:
			sv := resp.StateVec
			if sv.HasNegotiation {
				remoteNode := model.NormalizeCall(sv.Node)
				if remoteNode == s.store.LocalNode() {
					if s.opts.DiscoveryMode == DiscoveryModeAuto {
						_ = s.store.DeleteKnownPeer(peer)
						go s.reconcileTopology()
					}
					return 0, false, fmt.Errorf("refusing loopback self-sync with %s", sv.Node)
				}
				if remoteNode != "" && remoteNode != peer {
					s.onRemoteIdentityLearned(peer, remoteNode, pr.cfg)
					peer = remoteNode
				}
				s.setPeerNeg(pr, sv.NegotiatedProto, sv.NegotiatedCaps)
			}
			caps := pr.negCaps
			_ = s.store.AdvanceOwnSeqIfBehind(sv.Clock)
			_ = s.store.ReplacePeerKnown(peer, sv.Clock)

			// Send our StateVec (with SyncSince if CapSyncHorizon negotiated) so responder knows what to send us in Phase 2.
			var localSince int64
			if caps&wire.CapSyncHorizon != 0 {
				localSince = s.localSyncSince(time.Now().Unix())
			}
			wn, err := conn.WriteFrame(ctx, wire.Frame{
				Type:     wire.FrameStateVec,
				StateVec: &wire.StateVec{Clock: s.store.LocalClock(), SyncSince: localSince},
			}, caps)
			txTotal += int64(wn)
			if err != nil {
				return caps, progressed, err
			}

			// Phase 1: push batches A -> B (live messages first, respecting 7-day / peer sync horizon!).
			peerMinCreatedAt := s.effectiveSendMinCreatedAt(time.Now().Unix(), sv.SyncSince)
			skippedToPeer := make(model.VectorClock)
			for {
				missing := s.store.LocalClock().Diff(s.store.PeerKnown(peer))
				if len(missing) == 0 {
					break
				}
				batch, skipped, hasMore, err := s.store.SelectMessagesForPeer(missing, s.opts.LiveWindowSec, peerMinCreatedAt, s.opts.MaxBatchMsgs, s.opts.MaxBatchBytes)
				if err != nil {
					return caps, progressed, err
				}
				if len(skipped) > 0 {
					progressed = true
					for orig, rs := range skipped {
						skippedToPeer[orig] = skippedToPeer[orig].Union(rs)
					}
					_ = s.store.MergePeerKnown(peer, skipped)
				}
				if len(batch) == 0 {
					break
				}
				progressed = true
				wn, err := conn.WriteFrame(ctx, wire.Frame{
					Type:     wire.FrameMsgBatch,
					MsgBatch: &wire.MsgBatch{HasMore: hasMore, Messages: batch},
				}, caps)
				txTotal += int64(wn)
				if err != nil {
					return caps, progressed, err
				}

				actx, acancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
				ackFrame, an, err := conn.ReadFrame(actx)
				acancel()
				rxTotal += int64(an)
				if err != nil {
					return caps, progressed, err
				}
				if ackFrame.Type == wire.FrameErr {
					return caps, progressed, fmt.Errorf("peer error during push: %s", ackFrame.Err.Message)
				}
				if ackFrame.Type != wire.FrameAck || ackFrame.Ack == nil {
					return caps, progressed, fmt.Errorf("expected ACK, got type %d", ackFrame.Type)
				}
				_ = s.store.MergePeerKnown(peer, ackFrame.Ack.Accepted)
				if !hasMore {
					break
				}
				if s.opts.BatchPause > 0 {
					select {
					case <-ctx.Done():
						return caps, progressed, ctx.Err()
					case <-time.After(s.opts.BatchPause):
					}
				}
			}

			// Signal end of Phase 1 (A -> B done) so B starts Phase 2 (B -> A).
			var sendSkipped model.VectorClock
			if caps&wire.CapSyncHorizon != 0 && len(skippedToPeer) > 0 {
				sendSkipped = skippedToPeer
			}
			wn, err = conn.WriteFrame(ctx, wire.Frame{
				Type: wire.FrameOK,
				OK: &wire.OK{
					NegotiatedProto: pr.negProto,
					NegotiatedCaps:  caps,
					Node:            s.store.LocalNode(),
					Epoch:           s.store.Epoch(),
					StateHash:       s.store.StateHash(),
					Skipped:         sendSkipped,
				},
			}, caps)
			txTotal += int64(wn)
			if err != nil {
				return caps, progressed, err
			}

			// Phase 2: receive batches B -> A until B sends FrameOK.
			for {
				bctx, bcancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
				bf, bn, err := conn.ReadFrame(bctx)
				bcancel()
				rxTotal += int64(bn)
				if err != nil {
					return caps, progressed, err
				}
				switch bf.Type {
				case wire.FrameOK:
					if bf.OK != nil && len(bf.OK.Skipped) > 0 {
						progressed = true
						_ = s.store.AddSkipped(bf.OK.Skipped)
						_ = s.store.MergePeerKnown(peer, bf.OK.Skipped)
					}
					if bf.OK != nil {
						snapClock := s.store.LocalClock()
						if bf.OK.StateHash == snapClock.StateHash() {
							_ = s.store.ReplacePeerKnown(peer, snapClock)
						}
					}
					return caps, progressed, nil
				case wire.FrameMsgBatch:
					progressed = true
					inserted, err := s.store.InsertMessages(bf.MsgBatch.Messages)
					if err != nil {
						return caps, progressed, err
					}
					accepted := make(model.VectorClock)
					for _, m := range bf.MsgBatch.Messages {
						accepted.Add(m.ID)
					}
					_ = s.store.MergePeerKnown(peer, accepted)
					if len(inserted) > 0 {
						s.emitNewMessages(inserted)
						s.notifyPeersOfNewData(peer, s.opts.RelayCoalesce)
					}
					wn, err := conn.WriteFrame(ctx, wire.Frame{
						Type: wire.FrameAck,
						Ack:  &wire.Ack{StateHash: s.store.StateHash(), Accepted: accepted},
					}, caps)
					txTotal += int64(wn)
					if err != nil {
						return caps, progressed, err
					}
				case wire.FrameBye:
					return caps, progressed, errPeerBye
				case wire.FrameErr:
					return caps, progressed, fmt.Errorf("peer error during pull: %s", bf.Err.Message)
				default:
					return caps, progressed, fmt.Errorf("unexpected frame type %d in phase 2", bf.Type)
				}
			}
		default:
			return 0, false, fmt.Errorf("unexpected handshake reply type %d", resp.Type)
		}
	}

	caps, progressed, err := doRound()
	if err != nil {
		return txTotal, rxTotal, err
	}
	s.log.Debug("initiator sync round complete", "peer", peer, "tx", txTotal, "rx", rxTotal)
	_ = s.store.RecordPeerTraffic(peer, txTotal, rxTotal, true, "")
	txTotal, rxTotal = 0, 0

	// If this session started as a direct-neighbor probe, confirm support immediately after the first
	// successful sync round rather than waiting until the 15-minute linger timer expires!
	s.mu.Lock()
	wasProbe := pr.role == PeerRoleProbe
	s.mu.Unlock()
	if wasProbe {
		s.onProbeResult(peer, true, true, nil)
	}

	// Warm linger loop: keep connection open briefly for live conversation bursts, then close cleanly.
	if s.opts.LingerDuration > 0 {
		timer := time.NewTimer(s.opts.LingerDuration)
		defer timer.Stop()
		zeroProgWakes := 0
		for {
			// Check immediately if new local/relayed messages arrived during the previous round.
			// Guard with `progressed` so we NEVER spin in a tight loop if a peer has un-syncable residual diff.
			if progressed && len(s.store.LocalClock().Diff(s.store.PeerKnown(peer))) > 0 {
				var rerr error
				caps, progressed, rerr = doRound()
				if rerr != nil {
					if errors.Is(rerr, errPeerBye) {
						return txTotal, rxTotal, nil
					}
					return txTotal, rxTotal, rerr
				}
				_ = s.store.RecordPeerTraffic(peer, txTotal, rxTotal, true, "")
				txTotal, rxTotal = 0, 0
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(s.opts.LingerDuration)
				continue
			}

			// Watch for remote reverse-Hello wake-up or BYE/EOF while lingering.
			waitCtx, waitCancel := context.WithCancel(ctx)
			type readRes struct {
				f   wire.Frame
				n   int
				err error
			}
			readCh := make(chan readRes, 1)
			go func() {
				rf, rn, rerr := conn.ReadFrame(waitCtx)
				readCh <- readRes{f: rf, n: rn, err: rerr}
			}()

			select {
			case <-ctx.Done():
				waitCancel()
				return txTotal, rxTotal, nil
			case rr := <-readCh:
				waitCancel()
				rxTotal += int64(rr.n)
				if rr.err != nil || rr.f.Type == wire.FrameBye {
					return txTotal, rxTotal, nil
				}
				// Responder sent a reverse-Hello wake-up (new data on responder) -> run a fresh round on this open circuit!
				var rerr error
				caps, progressed, rerr = doRound()
				if rerr != nil {
					if errors.Is(rerr, errPeerBye) {
						return txTotal, rxTotal, nil
					}
					return txTotal, rxTotal, rerr
				}
				_ = s.store.RecordPeerTraffic(peer, txTotal, rxTotal, true, "")
				txTotal, rxTotal = 0, 0
				if !progressed {
					zeroProgWakes++
					if zeroProgWakes >= 2 {
						s.log.Warn("closing linger session after repeated zero-progress wakeups from peer", "peer", peer)
						byeCtx, byeCancel := context.WithTimeout(ctx, 3*time.Second)
						wn, _ := conn.WriteFrame(byeCtx, wire.Frame{Type: wire.FrameBye, Bye: &wire.Bye{}}, caps)
						byeCancel()
						txTotal += int64(wn)
						return txTotal, rxTotal, nil
					}
				} else {
					zeroProgWakes = 0
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(s.opts.LingerDuration)
			case <-pr.nudgeCh:
				waitCancel()
				<-readCh
				var rerr error
				caps, progressed, rerr = doRound()
				if rerr != nil {
					if errors.Is(rerr, errPeerBye) {
						return txTotal, rxTotal, nil
					}
					return txTotal, rxTotal, rerr
				}
				_ = s.store.RecordPeerTraffic(peer, txTotal, rxTotal, true, "")
				txTotal, rxTotal = 0, 0
				if progressed {
					zeroProgWakes = 0
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(s.opts.LingerDuration)
			case <-timer.C:
				waitCancel()
				<-readCh
				byeCtx, byeCancel := context.WithTimeout(ctx, 3*time.Second)
				wn, _ := conn.WriteFrame(byeCtx, wire.Frame{Type: wire.FrameBye, Bye: &wire.Bye{}}, caps)
				byeCancel()
				txTotal += int64(wn)
				return txTotal, rxTotal, nil
			}
		}
	}

	byeCtx, byeCancel := context.WithTimeout(ctx, 3*time.Second)
	wn, _ := conn.WriteFrame(byeCtx, wire.Frame{Type: wire.FrameBye, Bye: &wire.Bye{}}, caps)
	byeCancel()
	txTotal += int64(wn)
	return txTotal, rxTotal, nil
}

// runResponderSession handles one or more sync rounds from an inbound peer until BYE or EOF.
func (s *Syncer) runResponderSession(ctx context.Context, peer string, pr *peerRuntime, conn transport.Conn, firstHello *wire.Hello) (int64, int64, error) {
	var txTotal, rxTotal int64

	handleHello := func(h *wire.Hello) error {
		negProto, negCaps, err := wire.Negotiate(s.opts.ProtoMin, s.opts.ProtoMax, s.opts.Caps, h.ProtoMin, h.ProtoMax, h.Caps)
		if err != nil {
			wn, _ := conn.WriteFrame(ctx, wire.Frame{
				Type: wire.FrameErr,
				Err:  &wire.ErrFrame{Code: wire.ErrCodeUnsupportedVersion, Message: err.Error()},
			}, 0)
			txTotal += int64(wn)
			return err
		}
		s.setPeerNeg(pr, negProto, negCaps)

		localClock := s.store.LocalClock()
		localHash := localClock.StateHash()
		if h.StateHash == localHash {
			// Fast-path in-sync! Record peer_known against the exact localClock snapshot whose hash matched.
			_ = s.store.ReplacePeerKnown(peer, localClock)
			wn, err := conn.WriteFrame(ctx, wire.Frame{
				Type: wire.FrameOK,
				OK: &wire.OK{
					NegotiatedProto: negProto,
					NegotiatedCaps:  negCaps,
					Node:            s.store.LocalNode(),
					Epoch:           s.store.Epoch(),
					StateHash:       localHash,
				},
			}, negCaps)
			txTotal += int64(wn)
			return err
		}

		// Diff path: send our VectorClock + negotiated version/caps + optional SyncSince.
		var localSince int64
		if negCaps&wire.CapSyncHorizon != 0 {
			localSince = s.localSyncSince(time.Now().Unix())
		}
		wn, err := conn.WriteFrame(ctx, wire.Frame{
			Type: wire.FrameStateVec,
			StateVec: &wire.StateVec{
				HasNegotiation:  true,
				NegotiatedProto: negProto,
				NegotiatedCaps:  negCaps,
				Node:            s.store.LocalNode(),
				Epoch:           s.store.Epoch(),
				Clock:           s.store.LocalClock(),
				SyncSince:       localSince,
			},
		}, negCaps)
		txTotal += int64(wn)
		if err != nil {
			return err
		}

		// Receive initiator's StateVec.
		rctx, cancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
		svFrame, rn, err := conn.ReadFrame(rctx)
		cancel()
		rxTotal += int64(rn)
		if err != nil {
			return err
		}
		if svFrame.Type != wire.FrameStateVec || svFrame.StateVec == nil {
			return fmt.Errorf("expected initiator StateVec, got type %d", svFrame.Type)
		}
		_ = s.store.AdvanceOwnSeqIfBehind(svFrame.StateVec.Clock)
		_ = s.store.ReplacePeerKnown(peer, svFrame.StateVec.Clock)

		// Phase 1: receive batches A -> B until initiator sends FrameOK.
		for {
			bctx, bcancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
			bf, bn, err := conn.ReadFrame(bctx)
			bcancel()
			rxTotal += int64(bn)
			if err != nil {
				return err
			}
			switch bf.Type {
			case wire.FrameOK:
				if bf.OK != nil && len(bf.OK.Skipped) > 0 {
					_ = s.store.AddSkipped(bf.OK.Skipped)
					_ = s.store.MergePeerKnown(peer, bf.OK.Skipped)
				}
				goto phase2
			case wire.FrameMsgBatch:
				inserted, err := s.store.InsertMessages(bf.MsgBatch.Messages)
				if err != nil {
					return err
				}
				accepted := make(model.VectorClock)
				for _, m := range bf.MsgBatch.Messages {
					accepted.Add(m.ID)
				}
				_ = s.store.MergePeerKnown(peer, accepted)
				if len(inserted) > 0 {
					s.emitNewMessages(inserted)
					s.notifyPeersOfNewData(peer, s.opts.RelayCoalesce)
				}
				wn, err := conn.WriteFrame(ctx, wire.Frame{
					Type: wire.FrameAck,
					Ack:  &wire.Ack{StateHash: s.store.StateHash(), Accepted: accepted},
				}, negCaps)
				txTotal += int64(wn)
				if err != nil {
					return err
				}
			case wire.FrameErr:
				return fmt.Errorf("initiator error: %s", bf.Err.Message)
			default:
				return fmt.Errorf("unexpected frame type %d in responder phase 1", bf.Type)
			}
		}

	phase2:
		// Phase 2: push batches B -> A (live messages first, respecting 7-day / peer sync horizon!).
		peerMinCreatedAt := s.effectiveSendMinCreatedAt(time.Now().Unix(), svFrame.StateVec.SyncSince)
		skippedToPeer := make(model.VectorClock)
		for {
			missing := s.store.LocalClock().Diff(s.store.PeerKnown(peer))
			if len(missing) == 0 {
				break
			}
			batch, skipped, hasMore, err := s.store.SelectMessagesForPeer(missing, s.opts.LiveWindowSec, peerMinCreatedAt, s.opts.MaxBatchMsgs, s.opts.MaxBatchBytes)
			if err != nil {
				return err
			}
			if len(skipped) > 0 {
				for orig, rs := range skipped {
					skippedToPeer[orig] = skippedToPeer[orig].Union(rs)
				}
				_ = s.store.MergePeerKnown(peer, skipped)
			}
			if len(batch) == 0 {
				break
			}
			wn, err := conn.WriteFrame(ctx, wire.Frame{
				Type:     wire.FrameMsgBatch,
				MsgBatch: &wire.MsgBatch{HasMore: hasMore, Messages: batch},
			}, negCaps)
			txTotal += int64(wn)
			if err != nil {
				return err
			}

			actx, acancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
			ackFrame, an, err := conn.ReadFrame(actx)
			acancel()
			rxTotal += int64(an)
			if err != nil {
				return err
			}
			if ackFrame.Type != wire.FrameAck || ackFrame.Ack == nil {
				return fmt.Errorf("expected ACK in phase 2, got type %d", ackFrame.Type)
			}
			_ = s.store.MergePeerKnown(peer, ackFrame.Ack.Accepted)
			if !hasMore {
				break
			}
			if s.opts.BatchPause > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(s.opts.BatchPause):
				}
			}
		}

		var sendSkipped model.VectorClock
		if negCaps&wire.CapSyncHorizon != 0 && len(skippedToPeer) > 0 {
			sendSkipped = skippedToPeer
		}
		wn, err = conn.WriteFrame(ctx, wire.Frame{
			Type: wire.FrameOK,
			OK: &wire.OK{
				NegotiatedProto: negProto,
				NegotiatedCaps:  negCaps,
				Node:            s.store.LocalNode(),
				Epoch:           s.store.Epoch(),
				StateHash:       s.store.StateHash(),
				Skipped:         sendSkipped,
			},
		}, negCaps)
		txTotal += int64(wn)
		return err
	}

	if err := handleHello(firstHello); err != nil {
		return txTotal, rxTotal, err
	}
	s.log.Debug("responder sync round complete", "peer", peer, "tx", txTotal, "rx", rxTotal)
	_ = s.store.RecordPeerTraffic(peer, txTotal, rxTotal, true, "")
	txTotal, rxTotal = 0, 0

	// Wait for subsequent warm-linger rounds (HELLO) or BYE.
	// When new local/relayed data arrives on the responder during linger, send a reverse-HELLO
	// wake-up ping over the ALREADY-OPEN circuit so the initiator immediately runs a fresh
	// bidirectional round with ZERO reconnect/TCHAT overhead!
	lingerWait := s.opts.LingerDuration + 15*time.Second
	if lingerWait < 15*time.Second {
		lingerWait = 15 * time.Second
	}
	sendWakeHello := func() error {
		wctx, wcancel := context.WithTimeout(ctx, 3*time.Second)
		defer wcancel()
		wn, werr := conn.WriteFrame(wctx, wire.Frame{
			Type: wire.FrameHello,
			Hello: &wire.Hello{
				ProtoMin:  s.opts.ProtoMin,
				ProtoMax:  s.opts.ProtoMax,
				Caps:      s.opts.Caps,
				Node:      s.store.LocalNode(),
				Epoch:     s.store.Epoch(),
				StateHash: s.store.StateHash(),
			},
		}, 0)
		txTotal += int64(wn)
		return werr
	}
	wakeSent := false
	for {
		// Only wake the initiator immediately if new data actually signaled pr.nudgeCh during the
		// previous round — NEVER spin unconditionally on un-syncable residual diffs!
		if !wakeSent {
			select {
			case <-pr.nudgeCh:
				if len(s.store.LocalClock().Diff(s.store.PeerKnown(peer))) > 0 {
					if err := sendWakeHello(); err != nil {
						return txTotal, rxTotal, err
					}
					wakeSent = true
				}
			default:
			}
		}
		rctx, cancel := context.WithTimeout(ctx, lingerWait)
		stopWatch := make(chan struct{})
		var nudged atomic.Bool
		go func() {
			select {
			case <-pr.nudgeCh:
				nudged.Store(true)
				cancel()
			case <-stopWatch:
			}
		}()
		f, rn, err := conn.ReadFrame(rctx)
		close(stopWatch)
		cancel()
		rxTotal += int64(rn)
		if err != nil {
			if nudged.Load() {
				if !wakeSent {
					if werr := sendWakeHello(); werr != nil {
						return txTotal, rxTotal, werr
					}
					wakeSent = true
				}
				continue
			}
			if errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, os.ErrDeadlineExceeded) || os.IsTimeout(err) || ctx.Err() != nil {
				return txTotal, rxTotal, nil
			}
			return txTotal, rxTotal, err
		}
		switch f.Type {
		case wire.FrameBye:
			return txTotal, rxTotal, nil
		case wire.FrameHello:
			wakeSent = false
			if err := handleHello(f.Hello); err != nil {
				return txTotal, rxTotal, err
			}
			_ = s.store.RecordPeerTraffic(peer, txTotal, rxTotal, true, "")
			txTotal, rxTotal = 0, 0
		case wire.FrameAck:
			// Ignore duplicate/late ACKs
		default:
			return txTotal, rxTotal, fmt.Errorf("unexpected frame type %d in responder linger", f.Type)
		}
	}
}

func (s *Syncer) setPeerNeg(pr *peerRuntime, proto uint8, caps uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr.negProto = proto
	pr.negCaps = caps
}

func (s *Syncer) localSyncSince(now int64) int64 {
	var since int64
	if s.opts.SyncMaxAgeSec > 0 {
		since = now - s.opts.SyncMaxAgeSec
	}
	if inst := s.store.InstalledAt(); inst > 0 && s.opts.InitialSyncLookbackSec >= 0 {
		installSince := inst - s.opts.InitialSyncLookbackSec
		if installSince > since {
			since = installSince
		}
	}
	return since
}

func (s *Syncer) effectiveSendMinCreatedAt(now int64, peerSyncSince int64) int64 {
	var cutoff int64
	if s.opts.SyncMaxAgeSec > 0 {
		cutoff = now - s.opts.SyncMaxAgeSec
	}
	if peerSyncSince > cutoff {
		cutoff = peerSyncSince
	}
	return cutoff
}
