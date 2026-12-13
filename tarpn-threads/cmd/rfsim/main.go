package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type LinkConfig struct {
	ID          string  `json:"id"`
	AListenPort int     `json:"a_listen_port"`
	ATarget     string  `json:"a_target"`
	BListenPort int     `json:"b_listen_port"`
	BTarget     string  `json:"b_target"`
	Baud        int     `json:"baud"`
	TxDelayMs   int     `json:"txdelay_ms"`
	LossPct     float64 `json:"loss_pct"`
}

type SimConfig struct {
	ControlAddr string       `json:"control_addr"`
	Links       []LinkConfig `json:"links"`
}

type queuedFrame struct {
	dir     int // 0 = A->B, 1 = B->A
	payload []byte
}

type Link struct {
	cfg LinkConfig

	connA *net.UDPConn
	connB *net.UDPConn
	addrA *net.UDPAddr
	addrB *net.UDPAddr

	mu       sync.RWMutex
	cut      bool
	baud     int
	lossPct  float64
	lastDir  int
	lastTxAt time.Time

	queue chan queuedFrame

	framesAtoB     atomic.Int64
	bytesAtoB      atomic.Int64
	framesBtoA     atomic.Int64
	bytesBtoA      atomic.Int64
	uiBytes        atomic.Int64
	connectedBytes atomic.Int64
	droppedCut     atomic.Int64
	droppedLoss    atomic.Int64
	airtimeMs      atomic.Int64
}

type LinkMetrics struct {
	ID             string  `json:"id"`
	Cut            bool    `json:"cut"`
	Baud           int     `json:"baud"`
	LossPct        float64 `json:"loss_pct"`
	FramesAtoB     int64   `json:"frames_a_to_b"`
	BytesAtoB      int64   `json:"bytes_a_to_b"`
	FramesBtoA     int64   `json:"frames_b_to_a"`
	BytesBtoA      int64   `json:"bytes_b_to_a"`
	TotalBytes     int64   `json:"total_bytes"`
	UIBytes        int64   `json:"ui_bytes"`
	ConnectedBytes int64   `json:"connected_bytes"`
	DroppedCut     int64   `json:"dropped_cut"`
	DroppedLoss    int64   `json:"dropped_loss"`
	AirtimeMs      int64   `json:"airtime_ms"`
}

func (l *Link) metrics() LinkMetrics {
	l.mu.RLock()
	cut, baud, loss := l.cut, l.baud, l.lossPct
	l.mu.RUnlock()
	ab := l.bytesAtoB.Load()
	ba := l.bytesBtoA.Load()
	return LinkMetrics{
		ID:             l.cfg.ID,
		Cut:            cut,
		Baud:           baud,
		LossPct:        loss,
		FramesAtoB:     l.framesAtoB.Load(),
		BytesAtoB:      ab,
		FramesBtoA:     l.framesBtoA.Load(),
		BytesBtoA:      ba,
		TotalBytes:     ab + ba,
		UIBytes:        l.uiBytes.Load(),
		ConnectedBytes: l.connectedBytes.Load(),
		DroppedCut:     l.droppedCut.Load(),
		DroppedLoss:    l.droppedLoss.Load(),
		AirtimeMs:      l.airtimeMs.Load(),
	}
}

func (l *Link) resetMetrics() {
	l.framesAtoB.Store(0)
	l.bytesAtoB.Store(0)
	l.framesBtoA.Store(0)
	l.bytesBtoA.Store(0)
	l.uiBytes.Store(0)
	l.connectedBytes.Store(0)
	l.droppedCut.Store(0)
	l.droppedLoss.Store(0)
	l.airtimeMs.Store(0)
}

// isAX25UIFrame inspects raw AXUDP bytes (AX.25 address field + control byte) to distinguish
// unproto UI frames (NODES/ID beacons, ctrl=0x03 or 0x13) from connected L2 frames.
func isAX25UIFrame(pkt []byte) bool {
	if len(pkt) < 16 {
		return false
	}
	// Walk 7-byte AX.25 address fields until the low bit (end-of-address marker) is set.
	idx := 6
	for idx < len(pkt)-1 {
		if pkt[idx]&0x01 != 0 {
			ctrl := pkt[idx+1]
			return (ctrl &^ 0x10) == 0x03 // UI frame (with or without P/F bit)
		}
		idx += 7
	}
	return false
}

func (l *Link) start(log *slog.Logger) error {
	var err error
	l.connA, err = net.ListenUDP("udp4", &net.UDPAddr{Port: l.cfg.AListenPort})
	if err != nil {
		return fmt.Errorf("link %s listen A %d: %w", l.cfg.ID, l.cfg.AListenPort, err)
	}
	l.connB, err = net.ListenUDP("udp4", &net.UDPAddr{Port: l.cfg.BListenPort})
	if err != nil {
		return fmt.Errorf("link %s listen B %d: %w", l.cfg.ID, l.cfg.BListenPort, err)
	}
	l.addrA, err = net.ResolveUDPAddr("udp4", l.cfg.ATarget)
	if err != nil {
		return fmt.Errorf("link %s resolve A target %s: %w", l.cfg.ID, l.cfg.ATarget, err)
	}
	l.addrB, err = net.ResolveUDPAddr("udp4", l.cfg.BTarget)
	if err != nil {
		return fmt.Errorf("link %s resolve B target %s: %w", l.cfg.ID, l.cfg.BTarget, err)
	}
	l.baud = l.cfg.Baud
	if l.baud <= 0 {
		l.baud = 1200
	}
	l.lossPct = l.cfg.LossPct
	l.lastDir = -1
	l.queue = make(chan queuedFrame, 64)

	readLoop := func(conn *net.UDPConn, dir int) {
		buf := make([]byte, 4096)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			l.mu.RLock()
			cut := l.cut
			loss := l.lossPct
			l.mu.RUnlock()
			if cut {
				l.droppedCut.Add(1)
				continue
			}
			if loss > 0 && rand.Float64()*100.0 < loss {
				l.droppedLoss.Add(1)
				continue
			}
			cp := make([]byte, n)
			copy(cp, buf[:n])
			select {
			case l.queue <- queuedFrame{dir: dir, payload: cp}:
				if ql := len(l.queue); ql >= 8 {
					log.Warn("rfsim link queue building", "id", l.cfg.ID, "dir", dir, "len", n, "qlen", ql)
				}
			default:
				l.droppedLoss.Add(1)
				log.Warn("rfsim link queue overflow", "id", l.cfg.ID, "dir", dir, "len", n)
			}
		}
	}

	// Half-duplex serializer goroutine models exact baud rate + TXDELAY.
	go func() {
		for f := range l.queue {
			l.mu.Lock()
			cut := l.cut
			baud := l.baud
			txDelay := l.cfg.TxDelayMs
			needKeyup := l.lastDir != f.dir || time.Since(l.lastTxAt) > 100*time.Millisecond
			l.lastDir = f.dir
			l.mu.Unlock()
			if cut {
				l.droppedCut.Add(1)
				continue
			}

			// Airtime: TXDELAY (if keying up) + (payload + 12B HDLC flags/bit-stuffing) * 8 / baud.
			airMs := float64(len(f.payload)+12) * 8.0 * 1000.0 / float64(baud)
			if needKeyup {
				airMs += float64(txDelay)
			}
			sleepDur := time.Duration(airMs) * time.Millisecond
			if sleepDur > 0 {
				time.Sleep(sleepDur)
			}

			l.mu.Lock()
			cutAfter := l.cut
			l.lastTxAt = time.Now()
			l.mu.Unlock()
			if cutAfter {
				l.droppedCut.Add(1)
				continue
			}

			// Send to destination from the paired socket so source port matches LinBPQ's MAP.
			if f.dir == 0 {
				_, _ = l.connB.WriteToUDP(f.payload, l.addrB)
				l.framesAtoB.Add(1)
				l.bytesAtoB.Add(int64(len(f.payload)))
			} else {
				_, _ = l.connA.WriteToUDP(f.payload, l.addrA)
				l.framesBtoA.Add(1)
				l.bytesBtoA.Add(int64(len(f.payload)))
			}
			l.airtimeMs.Add(int64(airMs))
			if isAX25UIFrame(f.payload) {
				l.uiBytes.Add(int64(len(f.payload)))
			} else {
				l.connectedBytes.Add(int64(len(f.payload)))
			}
		}
	}()

	go readLoop(l.connA, 0)
	go readLoop(l.connB, 1)
	log.Info("rfsim link started", "id", l.cfg.ID, "baud", l.baud, "a_port", l.cfg.AListenPort, "b_port", l.cfg.BListenPort)
	return nil
}

func main() {
	cfgPath := flag.String("config", "/etc/rfsim/config.json", "path to rfsim JSON config")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	raw, err := os.ReadFile(*cfgPath)
	if err != nil {
		log.Error("read config", "err", err)
		os.Exit(1)
	}
	var cfg SimConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		log.Error("parse config", "err", err)
		os.Exit(1)
	}
	if cfg.ControlAddr == "" {
		cfg.ControlAddr = ":9000"
	}

	links := make(map[string]*Link, len(cfg.Links))
	order := make([]string, 0, len(cfg.Links))
	for _, lc := range cfg.Links {
		l := &Link{cfg: lc}
		if err := l.start(log); err != nil {
			log.Error("start link", "err", err)
			os.Exit(1)
		}
		links[lc.ID] = l
		order = append(order, lc.ID)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		out := make([]LinkMetrics, 0, len(order))
		for _, id := range order {
			out = append(out, links[id].metrics())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/metrics/reset", func(w http.ResponseWriter, r *http.Request) {
		for _, id := range order {
			links[id].resetMetrics()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"reset"}`))
	})
	mux.HandleFunc("/links/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/links/"), "/")
		if len(parts) != 2 {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		id, action := parts[0], parts[1]
		l, ok := links[id]
		if !ok {
			http.Error(w, "unknown link", http.StatusNotFound)
			return
		}
		switch action {
		case "cut":
			l.mu.Lock()
			l.cut = true
			l.mu.Unlock()
			log.Info("link CUT", "id", id)
		case "heal":
			l.mu.Lock()
			l.cut = false
			l.mu.Unlock()
			log.Info("link HEALED", "id", id)
		case "config":
			var req struct {
				Baud    *int     `json:"baud"`
				LossPct *float64 `json:"loss_pct"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			l.mu.Lock()
			if req.Baud != nil && *req.Baud > 0 {
				l.baud = *req.Baud
			}
			if req.LossPct != nil && *req.LossPct >= 0 {
				l.lossPct = *req.LossPct
			}
			l.mu.Unlock()
		default:
			http.Error(w, "unknown action", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(l.metrics())
	})

	log.Info("rfsim control API listening", "addr", cfg.ControlAddr, "links", len(links))
	if err := http.ListenAndServe(cfg.ControlAddr, mux); err != nil {
		log.Error("http server", "err", err)
		os.Exit(1)
	}
}
