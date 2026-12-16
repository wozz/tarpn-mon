package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"tarpn-threads/internal/model"
)

const currentSchemaVersion = 3

// NodeAnnounceRecord is the latest LWW KindNodeAnnounce record per origin node.
type NodeAnnounceRecord struct {
	Node         string                 `json:"node"`
	Announcement model.NodeAnnouncement `json:"announcement"`
	UpdatedAt    int64                  `json:"updated_at"`
}

// KnownPeerRecord persists dynamically learned, manual, or negative-cached peers.
type KnownPeerRecord struct {
	PeerNode          string `json:"peer_node"`
	DialCall          string `json:"dial_call,omitempty"`
	DirectConnect     bool   `json:"direct_connect,omitempty"`
	Command           string `json:"command,omitempty"`
	Source            string `json:"source"`
	AddedAt           int64  `json:"added_at"`
	NotSupportedUntil int64  `json:"not_supported_until,omitempty"`
}

// PeerStat tracks persisted sync health and byte accounting for one peer.
type PeerStat struct {
	Peer       string `json:"peer"`
	LastSyncAt int64  `json:"last_sync_at"`
	Dirty      bool   `json:"dirty"`
	TxBytes    int64  `json:"tx_bytes"`
	RxBytes    int64  `json:"rx_bytes"`
	SyncCount  int64  `json:"sync_count"`
	LastError  string `json:"last_error,omitempty"`
}

// UserInfo summarizes a known operator discovered from messages and control events.
type UserInfo struct {
	Call         string `json:"call"`
	Name         string `json:"name,omitempty"`
	LastNode     string `json:"last_node,omitempty"`
	LastSeenAt   int64  `json:"last_seen_at"`
	MessageCount int    `json:"message_count"`
}

// ThreadSummary is returned for the main chat-forward stream view and active threads list.
type ThreadSummary struct {
	Root            *model.Message `json:"root,omitempty"`
	RootID          model.MsgID    `json:"root_id"`
	Title           string         `json:"title,omitempty"`
	Orphan          bool           `json:"orphan,omitempty"`
	ReplyCount      int            `json:"reply_count"`
	LastActivity    int64          `json:"last_activity"`
	LastReplyAt     int64          `json:"last_reply_at,omitempty"`
	LastReplyAuthor string         `json:"last_reply_author,omitempty"`
	LastReplyBody   string         `json:"last_reply_body,omitempty"`
	Participants    []string       `json:"participants"`
}

// Store persists messages, range-set watermarks, and peer states in SQLite (WAL).
type Store struct {
	db          *sql.DB
	localNode   string
	epoch       uint16
	installedAt int64

	mu           sync.RWMutex
	nextSeq      uint32
	localClock   model.VectorClock
	skippedClock model.VectorClock
	peerKnown    map[string]model.VectorClock
}

// Open opens (or initializes and migrates) the SQLite store for localNode.
func Open(dbPath, localNode string) (*Store, error) {
	localNode = model.NormalizeCall(localNode)
	if localNode == "" {
		return nil, fmt.Errorf("localNode cannot be empty")
	}
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", dbPath)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single connection prevents SQLITE_BUSY write contention in embedded workloads.
	db.SetMaxOpenConns(1)

	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}

	s := &Store{
		db:           db,
		localNode:    localNode,
		localClock:   make(model.VectorClock),
		skippedClock: make(model.VectorClock),
		peerKnown:    make(map[string]model.VectorClock),
	}
	if err := s.initMetaAndCaches(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) LocalNode() string  { return s.localNode }
func (s *Store) Epoch() uint16      { return s.epoch }
func (s *Store) InstalledAt() int64 { s.mu.RLock(); defer s.mu.RUnlock(); return s.installedAt }

// SetInstalledAt overrides the persisted installed_at timestamp (primarily for tests or admin tools).
func (s *Store) SetInstalledAt(ts int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`REPLACE INTO meta(key, value) VALUES ('installed_at', ?)`, strconv.FormatInt(ts, 10)); err != nil {
		return err
	}
	s.installedAt = ts
	return nil
}

func migrate(db *sql.DB) error {
	var userVer int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&userVer); err != nil {
		return err
	}
	if userVer > currentSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported %d", userVer, currentSchemaVersion)
	}
	if userVer < 1 {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS meta (
				key TEXT PRIMARY KEY,
				value TEXT NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS messages (
				origin_node TEXT NOT NULL,
				epoch INTEGER NOT NULL,
				seq INTEGER NOT NULL,
				author TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				received_at INTEGER NOT NULL,
				thread_root_node TEXT,
				thread_root_epoch INTEGER,
				thread_root_seq INTEGER,
				reply_to_node TEXT,
				reply_to_epoch INTEGER,
				reply_to_seq INTEGER,
				subject TEXT NOT NULL DEFAULT '',
				kind INTEGER NOT NULL DEFAULT 0,
				body TEXT NOT NULL,
				ext_blob BLOB,
				PRIMARY KEY (origin_node, epoch, seq)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_messages_thread ON messages(thread_root_node, thread_root_epoch, thread_root_seq, created_at)`,
			`CREATE INDEX IF NOT EXISTS idx_messages_received ON messages(received_at DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_messages_created ON messages(created_at DESC)`,
			`CREATE TABLE IF NOT EXISTS peer_watermarks (
				peer_node TEXT NOT NULL,
				origin_node TEXT NOT NULL,
				epoch INTEGER NOT NULL,
				ranges_json TEXT NOT NULL,
				PRIMARY KEY (peer_node, origin_node, epoch)
			)`,
			`CREATE TABLE IF NOT EXISTS peer_state (
				peer_node TEXT PRIMARY KEY,
				last_sync_at INTEGER NOT NULL DEFAULT 0,
				dirty INTEGER NOT NULL DEFAULT 1,
				tx_bytes INTEGER NOT NULL DEFAULT 0,
				rx_bytes INTEGER NOT NULL DEFAULT 0,
				sync_count INTEGER NOT NULL DEFAULT 0,
				last_error TEXT NOT NULL DEFAULT ''
			)`,
			`PRAGMA user_version = 1`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration v1 failed: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if userVer < 2 {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS known_peers (
				peer_node TEXT PRIMARY KEY,
				dial_call TEXT NOT NULL DEFAULT '',
				direct_connect INTEGER NOT NULL DEFAULT 0,
				command TEXT NOT NULL DEFAULT 'TCHAT',
				source TEXT NOT NULL DEFAULT 'discovered',
				added_at INTEGER NOT NULL DEFAULT 0,
				not_supported_until INTEGER NOT NULL DEFAULT 0
			)`,
			`PRAGMA user_version = 2`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration v2 failed: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if userVer < 3 {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS skipped_ranges (
				origin_node TEXT NOT NULL,
				epoch INTEGER NOT NULL,
				ranges_json TEXT NOT NULL,
				PRIMARY KEY (origin_node, epoch)
			)`,
			`PRAGMA user_version = 3`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration v3 failed: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func randomEpoch() uint16 {
	var b [2]byte
	for {
		_, _ = rand.Read(b[:])
		v := binary.BigEndian.Uint16(b[:])
		if v != 0 {
			return v
		}
	}
}

func (s *Store) initMetaAndCaches() error {
	// Load or initialize node epoch and next_seq.
	var storedNode string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'node_call'`).Scan(&storedNode)
	if err == sql.ErrNoRows {
		s.epoch = randomEpoch()
		s.nextSeq = 1
		if _, err := s.db.Exec(`INSERT INTO meta(key, value) VALUES ('node_call', ?), ('epoch', ?), ('next_seq', '1')`,
			s.localNode, strconv.Itoa(int(s.epoch))); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		var epStr, seqStr string
		if err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'epoch'`).Scan(&epStr); err != nil {
			return err
		}
		if err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'next_seq'`).Scan(&seqStr); err != nil {
			return err
		}
		ep, _ := strconv.Atoi(epStr)
		seq, _ := strconv.Atoi(seqStr)
		if storedNode != s.localNode {
			// Node callsign changed; allocate a fresh epoch for the new callsign.
			s.epoch = randomEpoch()
			s.nextSeq = 1
			_, err := s.db.Exec(`REPLACE INTO meta(key, value) VALUES ('node_call', ?), ('epoch', ?), ('next_seq', '1')`,
				s.localNode, strconv.Itoa(int(s.epoch)))
			if err != nil {
				return err
			}
		} else {
			s.epoch = uint16(ep)
			if seq < 1 {
				seq = 1
			}
			s.nextSeq = uint32(seq)
		}
	}

	// Load or initialize installed_at in meta.
	// Brand-new empty DBs record installed_at = now so initial sync defaults to "since install".
	// Upgraded DBs that already have messages default installed_at = 0 (rolling 7-day horizon).
	var instStr string
	err = s.db.QueryRow(`SELECT value FROM meta WHERE key = 'installed_at'`).Scan(&instStr)
	if err == sql.ErrNoRows {
		var msgCount int
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&msgCount)
		if msgCount == 0 {
			s.installedAt = time.Now().Unix()
		} else {
			s.installedAt = 0
		}
		if _, err := s.db.Exec(`REPLACE INTO meta(key, value) VALUES ('installed_at', ?)`, strconv.FormatInt(s.installedAt, 10)); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		s.installedAt, _ = strconv.ParseInt(instStr, 10, 64)
	}

	// Rebuild localClock from messages table.
	rows, err := s.db.Query(`SELECT origin_node, epoch, seq FROM messages ORDER BY origin_node, epoch, seq`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var node string
		var ep, seq int
		if err := rows.Scan(&node, &ep, &seq); err != nil {
			return err
		}
		s.localClock.Add(model.MsgID{Node: node, Epoch: uint16(ep), Seq: uint32(seq)})
		if node == s.localNode && uint16(ep) == s.epoch && uint32(seq) >= s.nextSeq {
			s.nextSeq = uint32(seq) + 1
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// Load intentionally-skipped ranges (from sync horizon / initial join) and merge into localClock
	// so StateHash() matches peers in 1 RTT without ever transferring ancient history.
	srows, err := s.db.Query(`SELECT origin_node, epoch, ranges_json FROM skipped_ranges`)
	if err != nil {
		return err
	}
	defer srows.Close()
	for srows.Next() {
		var onode, rjson string
		var ep int
		if err := srows.Scan(&onode, &ep, &rjson); err != nil {
			return err
		}
		var pairs [][2]uint32
		if err := json.Unmarshal([]byte(rjson), &pairs); err != nil {
			continue
		}
		orig := model.Origin{Node: onode, Epoch: uint16(ep)}
		var rs model.RangeSet
		for _, p := range pairs {
			rs.AddRange(p[0], p[1])
		}
		s.skippedClock[orig] = rs
		s.localClock[orig] = s.localClock[orig].Union(rs)
	}
	if err := srows.Err(); err != nil {
		return err
	}

	// Load peer watermarks.
	prows, err := s.db.Query(`SELECT peer_node, origin_node, epoch, ranges_json FROM peer_watermarks`)
	if err != nil {
		return err
	}
	defer prows.Close()
	for prows.Next() {
		var peer, onode, rjson string
		var ep int
		if err := prows.Scan(&peer, &onode, &ep, &rjson); err != nil {
			return err
		}
		var pairs [][2]uint32
		if err := json.Unmarshal([]byte(rjson), &pairs); err != nil {
			continue
		}
		var rs model.RangeSet
		for _, p := range pairs {
			rs.AddRange(p[0], p[1])
		}
		if s.peerKnown[peer] == nil {
			s.peerKnown[peer] = make(model.VectorClock)
		}
		s.peerKnown[peer][model.Origin{Node: onode, Epoch: uint16(ep)}] = rs
	}
	return prows.Err()
}

// CreateLocalMessage mints a new message on this node with the next sequence number.
func (s *Store) CreateLocalMessage(author, body, subject string, threadRoot, replyTo *model.MsgID, kind uint8, extBlob []byte) (model.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().Unix()
	msg := model.Message{
		ID:         model.MsgID{Node: s.localNode, Epoch: s.epoch, Seq: s.nextSeq},
		Author:     author,
		CreatedAt:  now,
		ReceivedAt: now,
		ThreadRoot: threadRoot,
		ReplyTo:    replyTo,
		Subject:    subject,
		Kind:       kind,
		Body:       body,
		ExtBlob:    extBlob,
	}
	if err := msg.Validate(); err != nil {
		return model.Message{}, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return model.Message{}, err
	}
	if _, err := insertMsgTx(tx, msg); err != nil {
		tx.Rollback()
		return model.Message{}, err
	}
	next := s.nextSeq + 1
	if _, err := tx.Exec(`REPLACE INTO meta(key, value) VALUES ('next_seq', ?)`, strconv.Itoa(int(next))); err != nil {
		tx.Rollback()
		return model.Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Message{}, err
	}

	s.nextSeq = next
	s.localClock.Add(msg.ID)
	return msg, nil
}

// InsertMessages stores remote messages idempotently, returning only newly inserted ones.
func (s *Store) InsertMessages(msgs []model.Message) ([]model.Message, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	var inserted []model.Message
	newNextSeq := s.nextSeq
	for _, m := range msgs {
		m.ReceivedAt = now
		if err := m.Validate(); err != nil {
			continue
		}
		ok, err := insertMsgTx(tx, m)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		if ok {
			inserted = append(inserted, m)
		}
		// SD-card backup restore protection: never reuse a seq already known for our own (node, epoch).
		if m.ID.Node == s.localNode && m.ID.Epoch == s.epoch && m.ID.Seq >= newNextSeq {
			newNextSeq = m.ID.Seq + 1
		}
	}
	if newNextSeq != s.nextSeq {
		if _, err := tx.Exec(`REPLACE INTO meta(key, value) VALUES ('next_seq', ?)`, strconv.Itoa(int(newNextSeq))); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	s.nextSeq = newNextSeq
	for _, m := range inserted {
		s.localClock.Add(m.ID)
	}
	return inserted, nil
}

// AdvanceOwnSeqIfBehind ensures nextSeq stays strictly ahead of any seq peers know for our (node, epoch).
func (s *Store) AdvanceOwnSeqIfBehind(remoteClock model.VectorClock) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	own := model.Origin{Node: s.localNode, Epoch: s.epoch}
	maxKnown := remoteClock[own].Max()
	if maxKnown >= s.nextSeq {
		next := maxKnown + 1
		if _, err := s.db.Exec(`REPLACE INTO meta(key, value) VALUES ('next_seq', ?)`, strconv.Itoa(int(next))); err != nil {
			return err
		}
		s.nextSeq = next
	}
	return nil
}

func insertMsgTx(tx *sql.Tx, m model.Message) (bool, error) {
	var trNode, rtNode sql.NullString
	var trEp, trSeq, rtEp, rtSeq sql.NullInt64
	if m.ThreadRoot != nil {
		trNode = sql.NullString{String: m.ThreadRoot.Node, Valid: true}
		trEp = sql.NullInt64{Int64: int64(m.ThreadRoot.Epoch), Valid: true}
		trSeq = sql.NullInt64{Int64: int64(m.ThreadRoot.Seq), Valid: true}
	}
	if m.ReplyTo != nil {
		rtNode = sql.NullString{String: m.ReplyTo.Node, Valid: true}
		rtEp = sql.NullInt64{Int64: int64(m.ReplyTo.Epoch), Valid: true}
		rtSeq = sql.NullInt64{Int64: int64(m.ReplyTo.Seq), Valid: true}
	}
	res, err := tx.Exec(`INSERT OR IGNORE INTO messages (
		origin_node, epoch, seq, author, created_at, received_at,
		thread_root_node, thread_root_epoch, thread_root_seq,
		reply_to_node, reply_to_epoch, reply_to_seq,
		subject, kind, body, ext_blob
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID.Node, m.ID.Epoch, m.ID.Seq, m.Author, m.CreatedAt, m.ReceivedAt,
		trNode, trEp, trSeq,
		rtNode, rtEp, rtSeq,
		m.Subject, m.Kind, m.Body, m.ExtBlob,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) LocalClock() model.VectorClock {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.localClock.Clone()
}

func (s *Store) StateHash() [8]byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.localClock.StateHash()
}

func (s *Store) PeerKnown(peer string) model.VectorClock {
	peer = model.NormalizeCall(peer)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if vc, ok := s.peerKnown[peer]; ok {
		return vc.Clone()
	}
	return make(model.VectorClock)
}

// ReplacePeerKnown stores the authoritative vector clock received from a peer.
func (s *Store) ReplacePeerKnown(peer string, vc model.VectorClock) error {
	peer = model.NormalizeCall(peer)
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.savePeerClockDB(peer, vc); err != nil {
		return err
	}
	s.peerKnown[peer] = vc.Clone()
	return nil
}

// MergePeerKnown merges acknowledged sequences into the peer's known vector clock.
func (s *Store) MergePeerKnown(peer string, delta model.VectorClock) error {
	peer = model.NormalizeCall(peer)
	s.mu.Lock()
	defer s.mu.Unlock()

	cur := s.peerKnown[peer]
	if cur == nil {
		cur = make(model.VectorClock)
	}
	cur.Merge(delta)
	if err := s.savePeerClockDB(peer, cur); err != nil {
		return err
	}
	s.peerKnown[peer] = cur
	return nil
}

func (s *Store) savePeerClockDB(peer string, vc model.VectorClock) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM peer_watermarks WHERE peer_node = ?`, peer); err != nil {
		tx.Rollback()
		return err
	}
	for o, rs := range vc {
		if len(rs) == 0 {
			continue
		}
		pairs := make([][2]uint32, len(rs))
		for i, r := range rs {
			pairs[i] = [2]uint32{r.Start, r.End}
		}
		raw, err := json.Marshal(pairs)
		if err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.Exec(`INSERT INTO peer_watermarks(peer_node, origin_node, epoch, ranges_json) VALUES (?, ?, ?, ?)`,
			peer, o.Node, o.Epoch, string(raw)); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) MarkPeerDirty(peer string, dirty bool) error {
	peer = model.NormalizeCall(peer)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := 0
	if dirty {
		d = 1
	}
	_, err := s.db.Exec(`INSERT INTO peer_state(peer_node, dirty) VALUES (?, ?)
		ON CONFLICT(peer_node) DO UPDATE SET dirty = excluded.dirty`, peer, d)
	return err
}

func (s *Store) RecordPeerTraffic(peer string, txBytes, rxBytes int64, syncOK bool, errMsg string) error {
	peer = model.NormalizeCall(peer)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	if syncOK {
		_, err := s.db.Exec(`INSERT INTO peer_state(peer_node, last_sync_at, dirty, tx_bytes, rx_bytes, sync_count, last_error)
			VALUES (?, ?, 0, ?, ?, 1, '')
			ON CONFLICT(peer_node) DO UPDATE SET
				last_sync_at = excluded.last_sync_at,
				dirty = 0,
				tx_bytes = peer_state.tx_bytes + excluded.tx_bytes,
				rx_bytes = peer_state.rx_bytes + excluded.rx_bytes,
				sync_count = peer_state.sync_count + 1,
				last_error = ''`, peer, now, txBytes, rxBytes)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO peer_state(peer_node, dirty, tx_bytes, rx_bytes, last_error)
		VALUES (?, 1, ?, ?, ?)
		ON CONFLICT(peer_node) DO UPDATE SET
			dirty = 1,
			tx_bytes = peer_state.tx_bytes + excluded.tx_bytes,
			rx_bytes = peer_state.rx_bytes + excluded.rx_bytes,
			last_error = excluded.last_error`, peer, txBytes, rxBytes, errMsg)
	return err
}

func (s *Store) GetPeerStats(peer string) PeerStat {
	peer = model.NormalizeCall(peer)
	s.mu.RLock()
	defer s.mu.RUnlock()
	ps := PeerStat{Peer: peer, Dirty: true}
	var dirty int
	err := s.db.QueryRow(`SELECT last_sync_at, dirty, tx_bytes, rx_bytes, sync_count, last_error
		FROM peer_state WHERE peer_node = ?`, peer).Scan(
		&ps.LastSyncAt, &dirty, &ps.TxBytes, &ps.RxBytes, &ps.SyncCount, &ps.LastError,
	)
	if err == nil {
		ps.Dirty = dirty != 0
	}
	return ps
}

// SelectMessagesForPeer fetches messages in `missing` ordered with live messages first,
// then newer backlog chunks, bounded by maxMsgs and maxRawBytes.
// AddSkipped persists intentionally skipped seq ranges (outside our sync horizon or pre-install)
// and merges them into localClock so StateHash matches peers without re-requesting old history.
func (s *Store) AddSkipped(vc model.VectorClock) error {
	if len(vc) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	for orig, rs := range vc {
		if len(rs) == 0 {
			continue
		}
		merged := s.skippedClock[orig].Union(rs)
		pairs := make([][2]uint32, len(merged))
		for i, rg := range merged {
			pairs[i] = [2]uint32{rg.Start, rg.End}
		}
		b, err := json.Marshal(pairs)
		if err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.Exec(`REPLACE INTO skipped_ranges(origin_node, epoch, ranges_json) VALUES (?, ?, ?)`,
			orig.Node, orig.Epoch, string(b)); err != nil {
			tx.Rollback()
			return err
		}
		s.skippedClock[orig] = merged
		s.localClock[orig] = s.localClock[orig].Union(merged)
	}
	return tx.Commit()
}

// latestControlIDsLocked returns the winning LWW MsgIDs for KindSetName (per author),
// KindNodeAnnounce (per origin_node), and KindSetThreadTitle (per thread_root).
func (s *Store) latestControlIDsLocked() (map[model.MsgID]bool, error) {
	keep := make(map[model.MsgID]bool)

	// Latest KindSetName per author.
	rows, err := s.db.Query(`SELECT origin_node, epoch, seq, author FROM messages
		WHERE kind = ?
		ORDER BY created_at ASC, origin_node ASC, epoch ASC, seq ASC`, model.KindSetName)
	if err != nil {
		return nil, err
	}
	nameWin := make(map[string]model.MsgID)
	for rows.Next() {
		var node, author string
		var ep, seq int
		if err := rows.Scan(&node, &ep, &seq, &author); err != nil {
			rows.Close()
			return nil, err
		}
		nameWin[model.NormalizeCall(author)] = model.MsgID{Node: node, Epoch: uint16(ep), Seq: uint32(seq)}
	}
	rows.Close()
	for _, id := range nameWin {
		keep[id] = true
	}

	// Latest KindNodeAnnounce per origin_node.
	rows, err = s.db.Query(`SELECT origin_node, epoch, seq FROM messages
		WHERE kind = ?
		ORDER BY created_at ASC, epoch ASC, seq ASC`, model.KindNodeAnnounce)
	if err != nil {
		return nil, err
	}
	annWin := make(map[string]model.MsgID)
	for rows.Next() {
		var node string
		var ep, seq int
		if err := rows.Scan(&node, &ep, &seq); err != nil {
			rows.Close()
			return nil, err
		}
		annWin[model.NormalizeCall(node)] = model.MsgID{Node: node, Epoch: uint16(ep), Seq: uint32(seq)}
	}
	rows.Close()
	for _, id := range annWin {
		keep[id] = true
	}

	// Latest KindSetThreadTitle per thread_root.
	rows, err = s.db.Query(`SELECT origin_node, epoch, seq, thread_root_node, thread_root_epoch, thread_root_seq
		FROM messages
		WHERE kind = ? AND thread_root_node IS NOT NULL
		ORDER BY created_at ASC, origin_node ASC, epoch ASC, seq ASC`, model.KindSetThreadTitle)
	if err != nil {
		return nil, err
	}
	titleWin := make(map[model.MsgID]model.MsgID)
	for rows.Next() {
		var node, trNode string
		var ep, seq, trEp, trSeq int
		if err := rows.Scan(&node, &ep, &seq, &trNode, &trEp, &trSeq); err != nil {
			rows.Close()
			return nil, err
		}
		rootID := model.MsgID{Node: trNode, Epoch: uint16(trEp), Seq: uint32(trSeq)}
		titleWin[rootID] = model.MsgID{Node: node, Epoch: uint16(ep), Seq: uint32(seq)}
	}
	rows.Close()
	for _, id := range titleWin {
		keep[id] = true
	}

	return keep, nil
}

// SelectMessagesForPeer fetches messages missing at a peer, skipping KindChat (and superseded control
// records) older than minChatCreatedAt while always preserving the latest LWW control state
// (display names, node announcements, thread titles). Returns the prioritized batch, any skipped IDs
// so the peer can fast-forward its clock cleanly, and whether more eligible messages remain.
func (s *Store) SelectMessagesForPeer(missing model.VectorClock, liveWindowSec int64, minChatCreatedAt int64, maxMsgs int, maxRawBytes int) ([]model.Message, model.VectorClock, bool, error) {
	if len(missing) == 0 {
		return nil, nil, false, nil
	}
	if maxMsgs <= 0 {
		maxMsgs = 25
	}
	if maxRawBytes <= 0 {
		maxRawBytes = 3072
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var latestCtrl map[model.MsgID]bool
	if minChatCreatedAt > 0 {
		var err error
		latestCtrl, err = s.latestControlIDsLocked()
		if err != nil {
			return nil, nil, false, err
		}
	}

	var candidates []model.Message
	var skipped model.VectorClock
	for origin, rs := range missing {
		var found model.RangeSet
		for _, rg := range rs {
			rows, err := s.db.Query(`SELECT origin_node, epoch, seq, author, created_at, received_at,
				thread_root_node, thread_root_epoch, thread_root_seq,
				reply_to_node, reply_to_epoch, reply_to_seq,
				subject, kind, body, ext_blob
				FROM messages
				WHERE origin_node = ? AND epoch = ? AND seq BETWEEN ? AND ?
				ORDER BY seq ASC`, origin.Node, origin.Epoch, rg.Start, rg.End)
			if err != nil {
				return nil, nil, false, err
			}
			for rows.Next() {
				m, err := scanMessage(rows)
				if err != nil {
					rows.Close()
					return nil, nil, false, err
				}
				found.Add(m.ID.Seq)
				if minChatCreatedAt > 0 && m.CreatedAt < minChatCreatedAt {
					// Always sync the latest LWW control state (names, topology, titles) regardless of age.
					if !latestCtrl[m.ID] {
						if skipped == nil {
							skipped = make(model.VectorClock)
						}
						skipped.Add(m.ID)
						continue
					}
				}
				candidates = append(candidates, m)
			}
			rows.Close()
		}
		// Any seq present in our clock (e.g. from skipped_ranges) that has no stored row in `messages`
		// must be propagated in `skipped` so downstream peers fast-forward their clocks and never spin.
		if absent := rs.Difference(found); len(absent) > 0 {
			if skipped == nil {
				skipped = make(model.VectorClock)
			}
			skipped[origin] = skipped[origin].Union(absent)
		}
	}
	if len(candidates) == 0 {
		return nil, skipped, false, nil
	}

	cutoff := time.Now().Unix() - liveWindowSec
	isLive := func(m model.Message) bool {
		return liveWindowSec > 0 && (m.ReceivedAt >= cutoff || m.CreatedAt >= cutoff)
	}

	// Priority ordering:
	// 1. Live messages first (newest first so fresh chat preempts backlog immediately).
	// 2. Backlog messages next (newest first so recent history heals before ancient history).
	sort.Slice(candidates, func(i, j int) bool {
		li, lj := isLive(candidates[i]), isLive(candidates[j])
		if li != lj {
			return li
		}
		if candidates[i].ReceivedAt != candidates[j].ReceivedAt {
			return candidates[i].ReceivedAt > candidates[j].ReceivedAt
		}
		if candidates[i].CreatedAt != candidates[j].CreatedAt {
			return candidates[i].CreatedAt > candidates[j].CreatedAt
		}
		if candidates[i].ID.Node != candidates[j].ID.Node {
			return candidates[i].ID.Node < candidates[j].ID.Node
		}
		return candidates[i].ID.Seq > candidates[j].ID.Seq
	})

	var batch []model.Message
	rawBytes := 0
	for _, m := range candidates {
		est := len(m.Body) + len(m.Subject) + len(m.ExtBlob) + 16
		if len(batch) > 0 && (len(batch) >= maxMsgs || rawBytes+est > maxRawBytes) {
			break
		}
		batch = append(batch, m)
		rawBytes += est
	}
	hasMore := len(batch) < len(candidates)

	// Re-sort the chosen batch by (origin, seq ASC) so delta-seq wire encoding is optimal!
	sort.Slice(batch, func(i, j int) bool {
		if batch[i].ID.Node != batch[j].ID.Node {
			return batch[i].ID.Node < batch[j].ID.Node
		}
		if batch[i].ID.Epoch != batch[j].ID.Epoch {
			return batch[i].ID.Epoch < batch[j].ID.Epoch
		}
		return batch[i].ID.Seq < batch[j].ID.Seq
	})
	return batch, skipped, hasMore, nil
}

// ListUsers returns all known operators (from chat & control messages) with LWW display names.
func (s *Store) ListUsers(extraCall string) ([]UserInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	names, err := s.displayNamesLocked()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.Query(`SELECT author, origin_node, created_at, kind
		FROM messages
		WHERE kind IN (0, 1, 2, 4)
		ORDER BY created_at ASC, origin_node ASC, epoch ASC, seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byCall := make(map[string]*UserInfo)
	ensure := func(call string) *UserInfo {
		call = model.NormalizeCall(call)
		if call == "" {
			return nil
		}
		u, ok := byCall[call]
		if !ok {
			u = &UserInfo{Call: call, Name: names[call]}
			byCall[call] = u
		}
		return u
	}

	if extra := model.NormalizeCall(extraCall); extra != "" {
		u := ensure(extra)
		if u != nil && u.LastNode == "" {
			u.LastNode = s.localNode
		}
	}

	for rows.Next() {
		var author, originNode string
		var createdAt int64
		var kind int
		if err := rows.Scan(&author, &originNode, &createdAt, &kind); err != nil {
			return nil, err
		}
		u := ensure(author)
		if u == nil {
			continue
		}
		if createdAt >= u.LastSeenAt {
			u.LastSeenAt = createdAt
			u.LastNode = originNode
		}
		if uint8(kind) == model.KindChat {
			u.MessageCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for call, name := range names {
		u := ensure(call)
		if u != nil {
			u.Name = name
		}
	}

	out := make([]UserInfo, 0, len(byCall))
	for _, u := range byCall {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastSeenAt != out[j].LastSeenAt {
			return out[i].LastSeenAt > out[j].LastSeenAt
		}
		return out[i].Call < out[j].Call
	})
	return out, nil
}

// DisplayNames resolves LWW display names per callsign from KindSetName control messages.
func (s *Store) DisplayNames() (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.displayNamesLocked()
}

func (s *Store) displayNamesLocked() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT author, body FROM messages
		WHERE kind = ?
		ORDER BY created_at ASC, origin_node ASC, epoch ASC, seq ASC`, model.KindSetName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[string]string)
	for rows.Next() {
		var author, body string
		if err := rows.Scan(&author, &body); err != nil {
			return nil, err
		}
		author = model.NormalizeCall(author)
		if body == "" {
			delete(names, author)
		} else {
			names[author] = body
		}
	}
	return names, rows.Err()
}

func (s *Store) threadTitlesLocked() (map[model.MsgID]string, error) {
	rows, err := s.db.Query(`SELECT thread_root_node, thread_root_epoch, thread_root_seq, body
		FROM messages
		WHERE kind = ? AND thread_root_node IS NOT NULL
		ORDER BY created_at ASC, origin_node ASC, epoch ASC, seq ASC`, model.KindSetThreadTitle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := make(map[model.MsgID]string)
	for rows.Next() {
		var node, body string
		var ep, seq int
		if err := rows.Scan(&node, &ep, &seq, &body); err != nil {
			return nil, err
		}
		id := model.MsgID{Node: node, Epoch: uint16(ep), Seq: uint32(seq)}
		titles[id] = body
	}
	return titles, rows.Err()
}

type editKey struct {
	Target model.MsgID
	Author string
}

type editRecord struct {
	Body      string
	CreatedAt int64
}

func (s *Store) messageEditsLocked() (map[editKey]editRecord, error) {
	rows, err := s.db.Query(`SELECT reply_to_node, reply_to_epoch, reply_to_seq, author, body, created_at
		FROM messages
		WHERE kind = ? AND reply_to_node IS NOT NULL
		ORDER BY created_at ASC, origin_node ASC, epoch ASC, seq ASC`, model.KindEditMessage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	edits := make(map[editKey]editRecord)
	for rows.Next() {
		var node, author, body string
		var ep, seq int
		var createdAt int64
		if err := rows.Scan(&node, &ep, &seq, &author, &body, &createdAt); err != nil {
			return nil, err
		}
		key := editKey{
			Target: model.MsgID{Node: node, Epoch: uint16(ep), Seq: uint32(seq)},
			Author: model.NormalizeCall(author),
		}
		edits[key] = editRecord{Body: body, CreatedAt: createdAt}
	}
	return edits, rows.Err()
}

func applyMessageEdit(m *model.Message, edits map[editKey]editRecord) {
	if m == nil || m.Kind != model.KindChat {
		return
	}
	rec, ok := edits[editKey{Target: m.ID, Author: model.NormalizeCall(m.Author)}]
	if !ok {
		return
	}
	m.OriginalBody = m.Body
	m.Body = rec.Body
	m.EditedAt = rec.CreatedAt
}

// ListThreads returns top-level messages (plus placeholder entries for out-of-order orphan replies)
// in chronological chat order (oldest first, newest at the bottom).
func (s *Store) ListThreads(limit int) ([]ThreadSummary, error) {
	if limit <= 0 {
		limit = 200
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	out, err := s.collectThreadsLocked()
	if err != nil {
		return nil, err
	}
	// Chat-forward order: chronological by root creation time (oldest top, newest bottom).
	sortTS := func(ts ThreadSummary) int64 {
		if ts.Root != nil {
			return ts.Root.CreatedAt
		}
		return ts.LastActivity
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := sortTS(out[i]), sortTS(out[j])
		if ti != tj {
			return ti < tj
		}
		return out[i].RootID.String() < out[j].RootID.String()
	})
	if len(out) > limit {
		// Keep the most recent `limit` messages at the bottom.
		out = out[len(out)-limit:]
	}
	return out, nil
}

// ListActiveThreads returns threads that have at least one reply, ordered newest activity first.
func (s *Store) ListActiveThreads(limit int) ([]ThreadSummary, error) {
	if limit <= 0 {
		limit = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	all, err := s.collectThreadsLocked()
	if err != nil {
		return nil, err
	}
	out := make([]ThreadSummary, 0, len(all))
	for _, ts := range all {
		if ts.ReplyCount > 0 {
			out = append(out, ts)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastActivity != out[j].LastActivity {
			return out[i].LastActivity > out[j].LastActivity
		}
		return out[i].RootID.String() > out[j].RootID.String()
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Store) collectThreadsLocked() ([]ThreadSummary, error) {
	titles, err := s.threadTitlesLocked()
	if err != nil {
		return nil, err
	}
	edits, err := s.messageEditsLocked()
	if err != nil {
		return nil, err
	}

	rows, err := s.db.Query(`SELECT origin_node, epoch, seq, author, created_at, received_at,
		thread_root_node, thread_root_epoch, thread_root_seq,
		reply_to_node, reply_to_epoch, reply_to_seq,
		subject, kind, body, ext_blob
		FROM messages
		WHERE kind = 0
		ORDER BY created_at ASC, origin_node ASC, seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byRoot := make(map[model.MsgID]*ThreadSummary)
	partSet := make(map[model.MsgID]map[string]struct{})

	ensure := func(rootID model.MsgID) *ThreadSummary {
		ts, ok := byRoot[rootID]
		if !ok {
			ts = &ThreadSummary{RootID: rootID, Orphan: true}
			byRoot[rootID] = ts
			partSet[rootID] = make(map[string]struct{})
		}
		return ts
	}

	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		if m.ThreadRoot == nil {
			ts := ensure(m.ID)
			cp := m
			applyMessageEdit(&cp, edits)
			ts.Root = &cp
			ts.Orphan = false
			if m.CreatedAt > ts.LastActivity {
				ts.LastActivity = m.CreatedAt
			}
			partSet[m.ID][m.Author] = struct{}{}
		} else {
			ts := ensure(*m.ThreadRoot)
			applyMessageEdit(&m, edits)
			ts.ReplyCount++
			if m.CreatedAt > ts.LastActivity {
				ts.LastActivity = m.CreatedAt
			}
			if m.CreatedAt >= ts.LastReplyAt {
				ts.LastReplyAt = m.CreatedAt
				ts.LastReplyAuthor = m.Author
				ts.LastReplyBody = m.Body
			}
			partSet[*m.ThreadRoot][m.Author] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]ThreadSummary, 0, len(byRoot))
	for rootID, ts := range byRoot {
		if tOverride, hasOverride := titles[rootID]; hasOverride {
			ts.Title = tOverride
		} else if ts.Root != nil && ts.Root.Subject != "" {
			ts.Title = ts.Root.Subject
		}
		parts := make([]string, 0, len(partSet[rootID]))
		for p := range partSet[rootID] {
			parts = append(parts, p)
		}
		sort.Strings(parts)
		ts.Participants = parts
		out = append(out, *ts)
	}
	return out, nil
}

// GetThread returns the root message (nil if orphan), its effective title, and all replies in chronological order.
func (s *Store) GetThread(rootID model.MsgID) (*model.Message, string, []model.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	root, err := s.getMessageLocked(rootID)
	if err != nil {
		return nil, "", nil, err
	}
	titles, err := s.threadTitlesLocked()
	if err != nil {
		return nil, "", nil, err
	}
	edits, err := s.messageEditsLocked()
	if err != nil {
		return nil, "", nil, err
	}
	applyMessageEdit(root, edits)
	var effTitle string
	if tOverride, ok := titles[rootID]; ok {
		effTitle = tOverride
	} else if root != nil {
		effTitle = root.Subject
	}

	rows, err := s.db.Query(`SELECT origin_node, epoch, seq, author, created_at, received_at,
		thread_root_node, thread_root_epoch, thread_root_seq,
		reply_to_node, reply_to_epoch, reply_to_seq,
		subject, kind, body, ext_blob
		FROM messages
		WHERE kind = 0 AND thread_root_node = ? AND thread_root_epoch = ? AND thread_root_seq = ?
		ORDER BY created_at ASC, origin_node ASC, seq ASC`,
		rootID.Node, rootID.Epoch, rootID.Seq)
	if err != nil {
		return nil, "", nil, err
	}
	defer rows.Close()

	var replies []model.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, "", nil, err
		}
		applyMessageEdit(&m, edits)
		replies = append(replies, m)
	}
	return root, effTitle, replies, rows.Err()
}

// ListRawMessages returns stored messages verbatim (all kinds including control and unknown kinds)
// ordered newest-received first, along with total stored message count.
func (s *Store) ListRawMessages(limit int) ([]model.Message, int, error) {
	if limit <= 0 {
		limit = 300
	}
	if limit > 2000 {
		limit = 2000
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := s.db.Query(`SELECT origin_node, epoch, seq, author, created_at, received_at,
		thread_root_node, thread_root_epoch, thread_root_seq,
		reply_to_node, reply_to_epoch, reply_to_seq,
		subject, kind, body, ext_blob
		FROM messages
		ORDER BY received_at DESC, created_at DESC, origin_node ASC, epoch ASC, seq DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []model.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// GetAllMessages returns every stored message (including unknown kinds) ordered canonically.
func (s *Store) GetAllMessages() ([]model.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT origin_node, epoch, seq, author, created_at, received_at,
		thread_root_node, thread_root_epoch, thread_root_seq,
		reply_to_node, reply_to_epoch, reply_to_seq,
		subject, kind, body, ext_blob
		FROM messages
		ORDER BY origin_node ASC, epoch ASC, seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) GetMessage(id model.MsgID) (*model.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getMessageLocked(id)
}

func (s *Store) getMessageLocked(id model.MsgID) (*model.Message, error) {
	row := s.db.QueryRow(`SELECT origin_node, epoch, seq, author, created_at, received_at,
		thread_root_node, thread_root_epoch, thread_root_seq,
		reply_to_node, reply_to_epoch, reply_to_seq,
		subject, kind, body, ext_blob
		FROM messages
		WHERE origin_node = ? AND epoch = ? AND seq = ?`,
		id.Node, id.Epoch, id.Seq)
	m, err := scanMessage(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanMessage(sc scanner) (model.Message, error) {
	var m model.Message
	var ep, seq, kind int
	var trNode, rtNode sql.NullString
	var trEp, trSeq, rtEp, rtSeq sql.NullInt64
	var ext []byte
	err := sc.Scan(
		&m.ID.Node, &ep, &seq, &m.Author, &m.CreatedAt, &m.ReceivedAt,
		&trNode, &trEp, &trSeq,
		&rtNode, &rtEp, &rtSeq,
		&m.Subject, &kind, &m.Body, &ext,
	)
	if err != nil {
		return model.Message{}, err
	}
	m.ID.Epoch = uint16(ep)
	m.ID.Seq = uint32(seq)
	m.Kind = uint8(kind)
	if len(ext) > 0 {
		m.ExtBlob = ext
	}
	if trNode.Valid {
		m.ThreadRoot = &model.MsgID{
			Node:  trNode.String,
			Epoch: uint16(trEp.Int64),
			Seq:   uint32(trSeq.Int64),
		}
	}
	if rtNode.Valid {
		m.ReplyTo = &model.MsgID{
			Node:  rtNode.String,
			Epoch: uint16(rtEp.Int64),
			Seq:   uint32(rtSeq.Int64),
		}
	}
	return m, nil
}

// NodeAnnouncements returns the latest LWW KindNodeAnnounce per origin node.
func (s *Store) NodeAnnouncements() (map[string]NodeAnnounceRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`SELECT origin_node, created_at, body
		FROM messages
		WHERE kind = ?
		ORDER BY created_at ASC, epoch ASC, seq ASC`, model.KindNodeAnnounce)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]NodeAnnounceRecord)
	for rows.Next() {
		var node, body string
		var createdAt int64
		if err := rows.Scan(&node, &createdAt, &body); err != nil {
			return nil, err
		}
		ann, err := model.ParseNodeAnnouncement(body)
		if err != nil {
			continue
		}
		node = model.NormalizeCall(node)
		out[node] = NodeAnnounceRecord{
			Node:         node,
			Announcement: ann,
			UpdatedAt:    createdAt,
		}
	}
	return out, rows.Err()
}

// UpsertKnownPeer persists or updates a discovered/manual peer record.
func (s *Store) UpsertKnownPeer(rec KnownPeerRecord) error {
	rec.PeerNode = model.NormalizeCall(rec.PeerNode)
	if rec.PeerNode == "" || rec.PeerNode == s.localNode {
		return nil
	}
	rec.DialCall = model.NormalizeCall(rec.DialCall)
	if rec.Command == "" {
		rec.Command = "TCHAT"
	}
	if rec.Source == "" {
		rec.Source = "discovered"
	}
	if rec.AddedAt == 0 {
		rec.AddedAt = time.Now().Unix()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var existingSrc string
	err := s.db.QueryRow(`SELECT source FROM known_peers WHERE peer_node = ?`, rec.PeerNode).Scan(&existingSrc)
	if err == nil && existingSrc == "manual" && rec.Source != "manual" {
		rec.Source = "manual"
	}

	directInt := 0
	if rec.DirectConnect {
		directInt = 1
	}
	_, err = s.db.Exec(`INSERT INTO known_peers(peer_node, dial_call, direct_connect, command, source, added_at, not_supported_until)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(peer_node) DO UPDATE SET
			dial_call = CASE WHEN excluded.dial_call != '' THEN excluded.dial_call ELSE known_peers.dial_call END,
			direct_connect = CASE WHEN excluded.dial_call != '' THEN excluded.direct_connect ELSE known_peers.direct_connect END,
			command = CASE WHEN excluded.command != '' THEN excluded.command ELSE known_peers.command END,
			source = excluded.source,
			not_supported_until = excluded.not_supported_until`,
		rec.PeerNode, rec.DialCall, directInt, rec.Command, rec.Source, rec.AddedAt, rec.NotSupportedUntil)
	return err
}

// DeleteKnownPeer removes a peer record from known_peers.
func (s *Store) DeleteKnownPeer(peerNode string) error {
	peerNode = model.NormalizeCall(peerNode)
	if peerNode == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM known_peers WHERE peer_node = ?`, peerNode)
	return err
}

// ListKnownPeers returns all persisted known_peers rows.
func (s *Store) ListKnownPeers() ([]KnownPeerRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`SELECT peer_node, dial_call, direct_connect, command, source, added_at, not_supported_until
		FROM known_peers ORDER BY peer_node ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []KnownPeerRecord
	for rows.Next() {
		var r KnownPeerRecord
		var directInt int
		if err := rows.Scan(&r.PeerNode, &r.DialCall, &directInt, &r.Command, &r.Source, &r.AddedAt, &r.NotSupportedUntil); err != nil {
			return nil, err
		}
		r.DirectConnect = directInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkPeerUnsupported caches a negative probe result for a remote callsign until untilUnix.
func (s *Store) MarkPeerUnsupported(peerNode string, untilUnix int64) error {
	peerNode = model.NormalizeCall(peerNode)
	if peerNode == "" || peerNode == s.localNode {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO known_peers(peer_node, source, added_at, not_supported_until)
		VALUES (?, 'unsupported', ?, ?)
		ON CONFLICT(peer_node) DO UPDATE SET
			not_supported_until = excluded.not_supported_until`,
		peerNode, time.Now().Unix(), untilUnix)
	return err
}

// IsPeerUnsupported reports whether peerNode is currently in the negative-probe cache.
func (s *Store) IsPeerUnsupported(peerNode string, nowUnix int64) bool {
	peerNode = model.NormalizeCall(peerNode)
	if peerNode == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var until int64
	err := s.db.QueryRow(`SELECT not_supported_until FROM known_peers WHERE peer_node = ?`, peerNode).Scan(&until)
	if err != nil {
		return false
	}
	return until > nowUnix
}
