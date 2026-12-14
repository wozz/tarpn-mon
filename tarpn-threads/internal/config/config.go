package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/syncer"
	"tarpn-threads/internal/transport"
)

type SyncConfig struct {
	LingerSec         *int  `json:"linger_sec,omitempty"`
	RelayCoalesceMs   *int  `json:"relay_coalesce_ms,omitempty"`
	BatchPauseMs      *int  `json:"batch_pause_ms,omitempty"`
	GlareDelaySec     *int  `json:"glare_delay_sec,omitempty"`
	InitialBackoffSec *int  `json:"initial_backoff_sec,omitempty"`
	MaxBackoffSec     *int  `json:"max_backoff_sec,omitempty"`
	ReadTimeoutSec    *int  `json:"read_timeout_sec,omitempty"`
	LiveWindowSec          int64  `json:"live_window_sec,omitempty"`
	SyncMaxAgeSec          *int64 `json:"sync_max_age_sec,omitempty"`          // default 604800 (7 days); 0 = unlimited
	InitialSyncLookbackSec *int64 `json:"initial_sync_lookback_sec,omitempty"` // default 0 (since install); -1 = use sync_max_age_sec
	MaxBatchMsgs           int    `json:"max_batch_msgs,omitempty"`
	MaxBatchBytes          int    `json:"max_batch_bytes,omitempty"`
	SyncOnStartup     *bool `json:"sync_on_startup,omitempty"`
}

type DiscoveryConfig struct {
	Mode                 string `json:"mode,omitempty"`                   // "auto" or "static"
	AdvertiseDialCall    string `json:"advertise_dial_call,omitempty"`    // e.g. "WA2M-5"
	AdvertiseDirect      bool   `json:"advertise_direct,omitempty"`       // true if dialing AdvertiseDialCall skips TCHAT
	DiscoverSSID         *int   `json:"discover_ssid,omitempty"`          // default 5; set 0 to disable SSID discovery
	DiscoverAliasPrefix  string `json:"discover_alias_prefix,omitempty"`  // optional NetROM alias prefix (e.g. "TH")
	ProbeDirectNeighbors *bool  `json:"probe_direct_neighbors,omitempty"` // default true in auto mode
	TopologyIntervalSec  *int   `json:"topology_interval_sec,omitempty"`  // default 60s (0 RF TX)
	NegativeCacheSec     *int   `json:"negative_cache_sec,omitempty"`     // default 86400s (24h)
	UnhealthyAfterFails  *int   `json:"unhealthy_after_fails,omitempty"`  // default 2
}

type Config struct {
	NodeCall      string                 `json:"node_call"`
	DefaultAuthor string                 `json:"default_author,omitempty"`
	DBPath        string                 `json:"db_path"`
	HTTPAddr      string                 `json:"http_addr"`
	LinBPQ        transport.LinBPQConfig `json:"linbpq"`
	Peers         []transport.PeerConfig `json:"peers"`
	Discovery     DiscoveryConfig        `json:"discovery,omitempty"`
	Sync          SyncConfig             `json:"sync,omitempty"`
}

func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.ApplyDefaults()
	if cfg.NodeCall == "" {
		return Config{}, fmt.Errorf("node_call is required (or set in /home/pi/node.ini)")
	}
	return cfg, nil
}

func (c *Config) ApplyDefaults() {
	// Drop-in fallback: read /etc/tarpn/node.conf (tarpn-node) or /home/pi/node.ini (stock TARPN).
	// Both stock TARPN and tarpn-node configure LinBPQ Telnet as:
	//   USER=<lowercase-op-call>,p,<lowercase-op-call>,,SYSOP
	if c.NodeCall == "" || c.LinBPQ.User == "" {
		if nc, op, ok := readTarpnNodeConf("/etc/tarpn/node.conf"); ok {
			if c.NodeCall == "" {
				c.NodeCall = nc
			}
			if c.LinBPQ.User == "" {
				c.LinBPQ.User = strings.ToLower(op)
			}
			if c.LinBPQ.Password == "" {
				c.LinBPQ.Password = "p"
			}
		} else if nc, op, ok := readStockNodeIni("/home/pi/node.ini"); ok {
			if c.NodeCall == "" {
				c.NodeCall = nc
			}
			if c.LinBPQ.User == "" {
				c.LinBPQ.User = strings.ToLower(op)
			}
			if c.LinBPQ.Password == "" {
				c.LinBPQ.Password = "p"
			}
		}
	}
	c.NodeCall = model.NormalizeCall(c.NodeCall)
	if c.DefaultAuthor == "" {
		c.DefaultAuthor = model.BaseCall(c.NodeCall)
	}
	if c.DBPath == "" {
		c.DBPath = "/var/lib/tarpn-threads/threads.db"
	}
	if c.HTTPAddr == "" {
		c.HTTPAddr = ":8514"
	}
	if c.LinBPQ.Host == "" {
		c.LinBPQ.Host = "127.0.0.1"
	}
	if c.LinBPQ.TelnetPort == 0 {
		c.LinBPQ.TelnetPort = 8010
	}
	if c.LinBPQ.ListenAddr == "" && c.LinBPQ.ListenUnix == "" {
		c.LinBPQ.ListenAddr = "127.0.0.1:63002"
	}
	if c.LinBPQ.User == "" {
		c.LinBPQ.User = strings.ToLower(model.BaseCall(c.NodeCall))
	}
	if c.LinBPQ.Password == "" {
		c.LinBPQ.Password = "p"
	}
	if c.LinBPQ.NumPorts == 0 {
		c.LinBPQ.NumPorts = 12
	}
}

func (c Config) SyncerOptions() syncer.Options {
	opts := syncer.DefaultOptions()
	if c.Sync.LingerSec != nil {
		opts.LingerDuration = time.Duration(*c.Sync.LingerSec) * time.Second
	}
	if c.Sync.RelayCoalesceMs != nil {
		opts.RelayCoalesce = time.Duration(*c.Sync.RelayCoalesceMs) * time.Millisecond
	}
	if c.Sync.BatchPauseMs != nil {
		opts.BatchPause = time.Duration(*c.Sync.BatchPauseMs) * time.Millisecond
	}
	if c.Sync.GlareDelaySec != nil {
		opts.GlareDelay = time.Duration(*c.Sync.GlareDelaySec) * time.Second
	}
	if c.Sync.InitialBackoffSec != nil {
		opts.InitialBackoff = time.Duration(*c.Sync.InitialBackoffSec) * time.Second
	}
	if c.Sync.MaxBackoffSec != nil {
		opts.MaxBackoff = time.Duration(*c.Sync.MaxBackoffSec) * time.Second
	}
	if c.Sync.ReadTimeoutSec != nil {
		opts.ReadTimeout = time.Duration(*c.Sync.ReadTimeoutSec) * time.Second
	}
	if c.Sync.LiveWindowSec > 0 {
		opts.LiveWindowSec = c.Sync.LiveWindowSec
	}
	if c.Sync.SyncMaxAgeSec != nil {
		if *c.Sync.SyncMaxAgeSec <= 0 {
			opts.SyncMaxAgeSec = -1 // explicitly unlimited
		} else {
			opts.SyncMaxAgeSec = *c.Sync.SyncMaxAgeSec
		}
	}
	if c.Sync.InitialSyncLookbackSec != nil {
		opts.InitialSyncLookbackSec = *c.Sync.InitialSyncLookbackSec
	}
	if c.Sync.MaxBatchMsgs > 0 {
		opts.MaxBatchMsgs = c.Sync.MaxBatchMsgs
	}
	if c.Sync.MaxBatchBytes > 0 {
		opts.MaxBatchBytes = c.Sync.MaxBatchBytes
	}
	if c.Sync.SyncOnStartup != nil {
		opts.SyncOnStartup = *c.Sync.SyncOnStartup
	}
	if c.Discovery.Mode != "" {
		opts.DiscoveryMode = strings.ToLower(strings.TrimSpace(c.Discovery.Mode))
	}
	opts.AdvertiseDialCall = model.NormalizeCall(c.Discovery.AdvertiseDialCall)
	opts.AdvertiseDirect = c.Discovery.AdvertiseDirect
	if c.Discovery.DiscoverSSID != nil {
		if *c.Discovery.DiscoverSSID <= 0 {
			opts.DiscoverSSID = -1 // explicitly disable SSID discovery
		} else {
			opts.DiscoverSSID = *c.Discovery.DiscoverSSID
		}
	}
	opts.DiscoverAliasPrefix = strings.TrimSpace(c.Discovery.DiscoverAliasPrefix)
	if c.Discovery.ProbeDirectNeighbors != nil {
		opts.ProbeDirectNeighbors = c.Discovery.ProbeDirectNeighbors
	}
	if c.Discovery.TopologyIntervalSec != nil && *c.Discovery.TopologyIntervalSec > 0 {
		opts.TopologyInterval = time.Duration(*c.Discovery.TopologyIntervalSec) * time.Second
	}
	if c.Discovery.NegativeCacheSec != nil && *c.Discovery.NegativeCacheSec > 0 {
		opts.NegativeCacheTTL = time.Duration(*c.Discovery.NegativeCacheSec) * time.Second
	}
	if c.Discovery.UnhealthyAfterFails != nil && *c.Discovery.UnhealthyAfterFails > 0 {
		opts.UnhealthyAfterFails = *c.Discovery.UnhealthyAfterFails
	}
	return opts
}

func readTarpnNodeConf(path string) (nodeCall, opCall string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "NODE_CALL":
			nodeCall = model.NormalizeCall(v)
		case "OP_CALL":
			opCall = strings.ToLower(strings.TrimSpace(v))
		}
	}
	return nodeCall, opCall, nodeCall != ""
}

func readStockNodeIni(path string) (nodeCall, opCall string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "nodecall:") {
			nodeCall = model.NormalizeCall(strings.TrimPrefix(line, "nodecall:"))
		} else if strings.HasPrefix(line, "local-op-callsign:") {
			opCall = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "local-op-callsign:")))
		}
	}
	return nodeCall, opCall, nodeCall != ""
}
