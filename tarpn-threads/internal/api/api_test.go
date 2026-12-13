package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"tarpn-threads/internal/model"
	"tarpn-threads/internal/store"
	"tarpn-threads/internal/syncer"
	"tarpn-threads/internal/transport"
	"tarpn-threads/internal/wire"
)

func TestAPIThreadsAndReplyTo(t *testing.T) {
	st, err := store.Open(":memory:", "TEST1-1")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	netw := transport.NewMemNetwork()
	sy := syncer.New(st, netw.NodeTransport("TEST1-1"), nil, syncer.DefaultOptions(), nil)
	srv := New(st, sy, "TEST1", nil)
	h := srv.Handler()

	// Post top-level message
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/messages", bytes.NewBufferString(`{"subject":"Antennas","body":"Testing 2m yagi"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post root status=%d body=%s", rec.Code, rec.Body.String())
	}
	var root model.Message
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}

	// Post reply targeting root specifically
	rec2 := httptest.NewRecorder()
	body2, _ := json.Marshal(map[string]any{
		"author":      "BOB",
		"body":        "Nice gain!",
		"thread_root": root.ID.String(),
		"reply_to":    root.ID.String(),
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/messages", bytes.NewReader(body2))
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("post reply status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// Fetch thread detail
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/api/threads/"+root.ID.String(), nil)
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("get thread status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	var detail struct {
		Title        string            `json:"title"`
		Root         *model.Message    `json:"root"`
		Replies      []model.Message   `json:"replies"`
		DisplayNames map[string]string `json:"display_names"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Root == nil || len(detail.Replies) != 1 || detail.Replies[0].Author != "BOB" || detail.Title != "Antennas" {
		t.Fatalf("unexpected thread detail: %+v", detail)
	}

	// Set display name via control endpoint
	recName := httptest.NewRecorder()
	reqName := httptest.NewRequest(http.MethodPost, "/api/control/name", bytes.NewBufferString(`{"author":"BOB","name":"Robert"}`))
	h.ServeHTTP(recName, reqName)
	if recName.Code != http.StatusCreated {
		t.Fatalf("set name status=%d body=%s", recName.Code, recName.Body.String())
	}

	// Retitle thread post-hoc via control endpoint
	titleBody, _ := json.Marshal(map[string]any{
		"author":      "TEST1",
		"thread_root": root.ID.String(),
		"title":       "2m Yagi Project",
	})
	recTitle := httptest.NewRecorder()
	reqTitle := httptest.NewRequest(http.MethodPost, "/api/control/thread-title", bytes.NewReader(titleBody))
	h.ServeHTTP(recTitle, reqTitle)
	if recTitle.Code != http.StatusCreated {
		t.Fatalf("set title status=%d body=%s", recTitle.Code, recTitle.Body.String())
	}

	// Confirm updated title and display_names in thread detail
	rec4 := httptest.NewRecorder()
	req4 := httptest.NewRequest(http.MethodGet, "/api/threads/"+root.ID.String(), nil)
	h.ServeHTTP(rec4, req4)
	if err := json.Unmarshal(rec4.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Title != "2m Yagi Project" || detail.DisplayNames["BOB"] != "Robert" {
		t.Fatalf("expected updated title & display_name, got title=%q names=%+v", detail.Title, detail.DisplayNames)
	}

	// Confirm /api/users lists both TEST1 and BOB with display name and message counts
	recUsers := httptest.NewRecorder()
	reqUsers := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	h.ServeHTTP(recUsers, reqUsers)
	if recUsers.Code != http.StatusOK {
		t.Fatalf("get users status=%d body=%s", recUsers.Code, recUsers.Body.String())
	}
	var users []store.UserInfo
	if err := json.Unmarshal(recUsers.Body.Bytes(), &users); err != nil {
		t.Fatal(err)
	}
	foundBob := false
	for _, u := range users {
		if u.Call == "BOB" && u.Name == "Robert" && u.MessageCount == 1 {
			foundBob = true
		}
	}
	if len(users) < 2 || !foundBob {
		t.Fatalf("expected TEST1 and BOB(Robert) in /api/users, got %+v", users)
	}
}

func TestSingleNodeMultiUserAndBotHandle(t *testing.T) {
	st, err := store.Open(":memory:", "WA2M-2")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	netw := transport.NewMemNetwork()
	sy := syncer.New(st, netw.NodeTransport("WA2M-2"), nil, syncer.DefaultOptions(), nil)
	srv := New(st, sy, "WA2M", nil)
	h := srv.Handler()

	// Set separate display names for human operator and bot hosted on the same node.
	for _, payload := range []string{
		`{"author":"WA2M","name":"Mike"}`,
		`{"author":"wa2m-bot","name":"TARPN Bot"}`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/control/name", bytes.NewBufferString(payload)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("set name failed: %d %s", rec.Code, rec.Body.String())
		}
	}

	// Post as WA2M, then reply as WA2M-BOT on the same WA2M-2 node.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/api/messages", bytes.NewBufferString(`{"author":"WA2M","body":"@wa2m-bot status"}`)))
	if rec1.Code != http.StatusCreated {
		t.Fatalf("post WA2M failed: %d %s", rec1.Code, rec1.Body.String())
	}
	var root model.Message
	_ = json.Unmarshal(rec1.Body.Bytes(), &root)

	botPayload, _ := json.Marshal(map[string]any{
		"author":      "WA2M-BOT",
		"body":        "All RF links nominal!",
		"thread_root": root.ID.String(),
		"reply_to":    root.ID.String(),
	})
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/messages", bytes.NewReader(botPayload)))
	if rec2.Code != http.StatusCreated {
		t.Fatalf("post WA2M-BOT failed: %d %s", rec2.Code, rec2.Body.String())
	}
	var botMsg model.Message
	_ = json.Unmarshal(rec2.Body.Bytes(), &botMsg)
	if botMsg.ID.Node != "WA2M-2" || botMsg.Author != "WA2M-BOT" {
		t.Fatalf("unexpected bot message identity: node=%q author=%q", botMsg.ID.Node, botMsg.Author)
	}

	// Verify wire codec preserves non-numeric suffixed bot handle WA2M-BOT verbatim.
	line, err := wire.EncodeLine(wire.Frame{
		Type:     wire.FrameMsgBatch,
		MsgBatch: &wire.MsgBatch{Messages: []model.Message{root, botMsg}},
	}, wire.DefaultCaps)
	if err != nil {
		t.Fatalf("wire encode failed: %v", err)
	}
	decoded, err := wire.DecodeLine(line)
	if err != nil {
		t.Fatalf("wire decode failed: %v", err)
	}
	if len(decoded.MsgBatch.Messages) != 2 || decoded.MsgBatch.Messages[0].Author != "WA2M" || decoded.MsgBatch.Messages[1].Author != "WA2M-BOT" {
		t.Fatalf("wire round-trip lost distinct authors: %+v", decoded.MsgBatch.Messages)
	}

	// Verify /api/users lists WA2M and WA2M-BOT as two separate users hosted on WA2M-2.
	recU := httptest.NewRecorder()
	h.ServeHTTP(recU, httptest.NewRequest(http.MethodGet, "/api/users", nil))
	var users []store.UserInfo
	_ = json.Unmarshal(recU.Body.Bytes(), &users)
	byCall := map[string]store.UserInfo{}
	for _, u := range users {
		byCall[u.Call] = u
	}
	if byCall["WA2M"].Name != "Mike" || byCall["WA2M-BOT"].Name != "TARPN Bot" || byCall["WA2M-BOT"].LastNode != "WA2M-2" {
		t.Fatalf("expected distinct WA2M and WA2M-BOT users on WA2M-2, got %+v", users)
	}
}
