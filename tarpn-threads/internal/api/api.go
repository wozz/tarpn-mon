package api

import (
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gorilla/websocket"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/store"
	"tarpn-threads/internal/syncer"
	"tarpn-threads/internal/transport"
	"tarpn-threads/internal/wire"
)

//go:embed static/index.html
var staticFS embed.FS

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

type Server struct {
	store         *store.Store
	syncer        *syncer.Syncer
	defaultAuthor string
	log           *slog.Logger

	wsMu      sync.Mutex
	wsClients map[*websocket.Conn]struct{}
}

func New(st *store.Store, sy *syncer.Syncer, defaultAuthor string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		store:         st,
		syncer:        sy,
		defaultAuthor: model.NormalizeCall(defaultAuthor),
		log:           log,
		wsClients:     make(map[*websocket.Conn]struct{}),
	}
	sy.SubscribeNewMessages(func(msgs []model.Message) {
		s.broadcast(map[string]any{
			"type":     "messages",
			"messages": msgs,
		})
	})
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/info", s.handleInfo)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/topology", s.handleTopology)
	mux.HandleFunc("/api/peers", s.handlePeers)
	mux.HandleFunc("/api/peers/", s.handlePeerByCall)
	mux.HandleFunc("/api/names", s.handleNames)
	mux.HandleFunc("/api/users", s.handleUsers)
	mux.HandleFunc("/api/threads", s.handleThreads)
	mux.HandleFunc("/api/active-threads", s.handleActiveThreads)
	mux.HandleFunc("/api/threads/", s.handleThreadDetail)
	mux.HandleFunc("/api/messages", s.handleMessages)
	mux.HandleFunc("/api/raw", s.handleRawLog)
	mux.HandleFunc("/api/control/name", s.handleSetName)
	mux.HandleFunc("/api/control/thread-title", s.handleSetThreadTitle)
	mux.HandleFunc("/api/control/edit", s.handleEditMessage)
	mux.HandleFunc("/api/sync", s.handleTriggerSync)
	mux.HandleFunc("/ws", s.handleWS)

	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	return mux
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	sh := s.store.StateHash()
	msgs, _ := s.store.GetAllMessages()
	names, _ := s.store.DisplayNames()
	writeJSON(w, http.StatusOK, map[string]any{
		"node_call":      s.store.LocalNode(),
		"epoch":          fmt.Sprintf("%04x", s.store.Epoch()),
		"default_author": s.defaultAuthor,
		"discovery_mode": s.syncer.DiscoveryMode(),
		"proto_min":      wire.ProtoMin,
		"proto_max":      wire.ProtoMax,
		"caps":           wire.DefaultCaps,
		"state_hash":     hex.EncodeToString(sh[:]),
		"message_count":  len(msgs),
		"display_names":  names,
	})
}

func (s *Server) handleNames(w http.ResponseWriter, r *http.Request) {
	names, err := s.store.DisplayNames()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, names)
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(s.defaultAuthor)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, users)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	sh := s.store.StateHash()
	writeJSON(w, http.StatusOK, map[string]any{
		"node_call":      s.store.LocalNode(),
		"epoch":          fmt.Sprintf("%04x", s.store.Epoch()),
		"discovery_mode": s.syncer.DiscoveryMode(),
		"state_hash":     hex.EncodeToString(sh[:]),
		"peers":          s.syncer.Status(),
	})
}

func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	var topo transport.TopologySnapshot
	if r.Method == http.MethodPost {
		var err error
		topo, err = s.syncer.RefreshTopologyNow(r.Context())
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
	} else {
		topo = s.syncer.Topology()
	}
	anns, _ := s.store.NodeAnnouncements()
	writeJSON(w, http.StatusOK, map[string]any{
		"discovery_mode": s.syncer.DiscoveryMode(),
		"routes":         topo.Routes,
		"nodes":          topo.Nodes,
		"updated_at":     topo.At.Unix(),
		"announcements":  anns,
	})
}

func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"discovery_mode": s.syncer.DiscoveryMode(),
			"peers":          s.syncer.Status(),
		})
	case http.MethodPost:
		var req struct {
			Call          string `json:"call"`
			DialCall      string `json:"dial_call,omitempty"`
			DirectConnect bool   `json:"direct_connect,omitempty"`
			Command       string `json:"command,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		err := s.syncer.AddManualPeer(transport.PeerConfig{
			Call:          req.Call,
			DialCall:      req.DialCall,
			DirectConnect: req.DirectConnect,
			Command:       req.Command,
		})
		if err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "static") {
				status = http.StatusConflict
			}
			writeErr(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"status": "peer added",
			"peers":  s.syncer.Status(),
		})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

func (s *Server) handlePeerByCall(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/api/peers/")
	if sub == "scan" && r.Method == http.MethodPost {
		if err := s.syncer.ProbeDirectNeighborsNow(); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "neighbor scan scheduled"})
		return
	}
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "DELETE required")
		return
	}
	if err := s.syncer.RemovePeer(sub); err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "static") {
			status = http.StatusConflict
		}
		writeErr(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "peer removed",
		"peers":  s.syncer.Status(),
	})
}

func (s *Server) handleThreads(w http.ResponseWriter, r *http.Request) {
	threads, err := s.store.ListThreads(200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if threads == nil {
		threads = []store.ThreadSummary{}
	}
	writeJSON(w, http.StatusOK, threads)
}

func (s *Server) handleActiveThreads(w http.ResponseWriter, r *http.Request) {
	threads, err := s.store.ListActiveThreads(100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if threads == nil {
		threads = []store.ThreadSummary{}
	}
	writeJSON(w, http.StatusOK, threads)
}

func (s *Server) handleThreadDetail(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimPrefix(r.URL.Path, "/api/threads/")
	id, err := model.ParseMsgID(rawID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	root, title, replies, err := s.store.GetThread(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if replies == nil {
		replies = []model.Message{}
	}
	names, _ := s.store.DisplayNames()
	writeJSON(w, http.StatusOK, map[string]any{
		"root_id":       id,
		"title":         title,
		"root":          root,
		"replies":       replies,
		"display_names": names,
	})
}

func (s *Server) handleSetName(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		Author string `json:"author"`
		Name   string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	author := model.NormalizeCall(req.Author)
	if author == "" {
		author = s.defaultAuthor
	}
	msg, err := s.syncer.PostLocalMessage(author, req.Name, "", nil, nil, model.KindSetName, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

func (s *Server) handleSetThreadTitle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		Author     string `json:"author"`
		ThreadRoot string `json:"thread_root"`
		Title      string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	author := model.NormalizeCall(req.Author)
	if author == "" {
		author = s.defaultAuthor
	}
	rootID, err := model.ParseMsgID(req.ThreadRoot)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid thread_root: "+err.Error())
		return
	}
	msg, err := s.syncer.PostLocalMessage(author, req.Title, "", &rootID, nil, model.KindSetThreadTitle, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

func (s *Server) handleEditMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		Author   string `json:"author"`
		TargetID string `json:"target_id"`
		Body     string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	author := model.NormalizeCall(req.Author)
	if author == "" {
		author = s.defaultAuthor
	}
	targetID, err := model.ParseMsgID(req.TargetID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid target_id: "+err.Error())
		return
	}
	orig, err := s.store.GetMessage(targetID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if orig == nil {
		writeErr(w, http.StatusNotFound, "target message not found")
		return
	}
	if orig.Kind != model.KindChat {
		writeErr(w, http.StatusBadRequest, "only chat messages can be edited")
		return
	}
	if model.NormalizeCall(orig.Author) != author {
		writeErr(w, http.StatusForbidden, "only the original author can edit this message")
		return
	}
	rootRef := orig.ThreadRoot
	if rootRef == nil {
		cp := targetID
		rootRef = &cp
	}
	msg, err := s.syncer.PostLocalMessage(author, req.Body, "", rootRef, &targetID, model.KindEditMessage, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

func (s *Server) handleRawLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	limit := 300
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	msgs, total, err := s.store.ListRawMessages(limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msgs == nil {
		msgs = []model.Message{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total":    total,
		"limit":    limit,
		"messages": msgs,
	})
}

type postMessageReq struct {
	Author     string `json:"author"`
	Body       string `json:"body"`
	Subject    string `json:"subject,omitempty"`
	ThreadRoot string `json:"thread_root,omitempty"`
	ReplyTo    string `json:"reply_to,omitempty"`
	Kind       uint8  `json:"kind,omitempty"`
	ExtBlobHex string `json:"ext_blob_hex,omitempty"`
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		msgs, err := s.store.GetAllMessages()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if msgs == nil {
			msgs = []model.Message{}
		}
		writeJSON(w, http.StatusOK, msgs)
	case http.MethodPost:
		var req postMessageReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		author := model.NormalizeCall(req.Author)
		if author == "" {
			author = s.defaultAuthor
		}
		var trPtr, rtPtr *model.MsgID
		if req.ThreadRoot != "" {
			id, err := model.ParseMsgID(req.ThreadRoot)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "invalid thread_root: "+err.Error())
				return
			}
			trPtr = &id
		}
		if req.ReplyTo != "" {
			id, err := model.ParseMsgID(req.ReplyTo)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "invalid reply_to: "+err.Error())
				return
			}
			rtPtr = &id
		}
		var ext []byte
		if req.ExtBlobHex != "" {
			var err error
			ext, err = hex.DecodeString(req.ExtBlobHex)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "invalid ext_blob_hex: "+err.Error())
				return
			}
		}
		msg, err := s.syncer.PostLocalMessage(author, req.Body, req.Subject, trPtr, rtPtr, req.Kind, ext)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, msg)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleTriggerSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		Peer string `json:"peer"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.syncer.TriggerSync(req.Peer)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "sync triggered"})
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.wsMu.Lock()
	s.wsClients[conn] = struct{}{}
	s.wsMu.Unlock()

	defer func() {
		s.wsMu.Lock()
		delete(s.wsClients, conn)
		s.wsMu.Unlock()
		_ = conn.Close()
	}()

	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func (s *Server) broadcast(payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	for c := range s.wsClients {
		if err := c.WriteMessage(websocket.TextMessage, data); err != nil {
			_ = c.Close()
			delete(s.wsClients, c)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
