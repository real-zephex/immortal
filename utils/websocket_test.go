package utils

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/openai/openai-go/v3"
)

type wsTestEnv struct {
	ws  *WebServer
	srv *httptest.Server
}

func newWSTestEnv(t *testing.T, configure func(*WebServer)) *wsTestEnv {
	t.Helper()
	db := newTestWebDB(t)
	ws := NewWebServer(make(chan Event, 1), db)
	ws.ctx = context.Background()
	if configure != nil {
		configure(ws)
	}
	srv := httptest.NewServer(ws.routes())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ws.manager.Shutdown(ctx)
		srv.Close()
	})
	return &wsTestEnv{ws: ws, srv: srv}
}

func (e *wsTestEnv) dial(t *testing.T) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readWSEnvelope(t *testing.T, conn *websocket.Conn, timeout time.Duration) (Envelope, error) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	_, data, err := conn.ReadMessage()
	if err != nil {
		return Envelope{}, err
	}
	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("decode server envelope %q: %v", string(data), err)
	}
	return env, nil
}

func readWSUntil(t *testing.T, conn *websocket.Conn, timeout time.Duration, match func(Envelope) bool) Envelope {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("timed out waiting for websocket envelope")
		}
		env, err := readWSEnvelope(t, conn, remaining)
		if err != nil {
			t.Fatalf("read websocket envelope: %v", err)
		}
		if match(env) {
			return env
		}
	}
}

func TestWebSocketInitialSnapshotHistoryAndState(t *testing.T) {
	env := newWSTestEnv(t, nil)
	conv, err := CreateWebConversation(env.ws.db, "Snapshot")
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendWebMessage(env.ws.db, conv.ID, openai.UserMessage("hello")); err != nil {
		t.Fatal(err)
	}
	if err := AppendWebMessage(env.ws.db, conv.ID, openai.AssistantMessage("persisted reply")); err != nil {
		t.Fatal(err)
	}

	conn := env.dial(t)
	got := map[string]Envelope{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(got) < 3 {
		e, err := readWSEnvelope(t, conn, time.Until(deadline))
		if err != nil {
			t.Fatalf("read initial snapshot: %v", err)
		}
		if e.Type == "conversations" || e.Type == "history" || e.Type == "run_state" {
			got[e.Type] = e
		}
	}
	for _, typ := range []string{"conversations", "history", "run_state"} {
		if _, ok := got[typ]; !ok {
			t.Fatalf("missing initial %s envelope, got %v", typ, got)
		}
	}
	if len(got["conversations"].Conversations) != 1 || got["conversations"].Conversations[0].ID != conv.ID {
		t.Fatalf("unexpected conversations snapshot: %+v", got["conversations"].Conversations)
	}
	if !strings.Contains(got["history"].Content, "persisted reply") {
		t.Fatalf("history missing persisted reply: %q", got["history"].Content)
	}
	if got["run_state"].Content != "idle" {
		t.Fatalf("initial run_state = %q, want idle", got["run_state"].Content)
	}

	// Malformed JSON gets an error response, not a crash.
	if err := conn.WriteMessage(websocket.TextMessage, []byte("not-json")); err != nil {
		t.Fatal(err)
	}
	errEnv := readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool { return e.Type == "error" })
	if errEnv.Content == "" {
		t.Fatal("malformed JSON error should have content")
	}

	// Explicit select resends canonical history and run state.
	payload, _ := json.Marshal(Envelope{Type: "select_conversation", ConversationID: conv.ID})
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Fatal(err)
	}
	hist := readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool {
		return e.Type == "history" && e.ConversationID == conv.ID
	})
	if !strings.Contains(hist.Content, "persisted reply") {
		t.Fatalf("select history missing content: %q", hist.Content)
	}
	state := readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool {
		return e.Type == "run_state" && e.ConversationID == conv.ID
	})
	if state.Content != "idle" {
		t.Fatalf("select run_state = %q", state.Content)
	}
}

func TestWebSocketPingPongKeepsConnectionAlive(t *testing.T) {
	env := newWSTestEnv(t, func(ws *WebServer) {
		ws.pingInterval = 25 * time.Millisecond
		ws.pongWait = 150 * time.Millisecond
		ws.writeWait = 100 * time.Millisecond
	})
	if _, err := CreateWebConversation(env.ws.db, "Ping"); err != nil {
		t.Fatal(err)
	}
	conn := env.dial(t)
	// Drain initial snapshot.
	readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool { return e.Type == "run_state" })

	// Reading in the background processes ping frames and automatically sends
	// pongs. If heartbeats weren't renewed, the connection would be closed by
	// the read deadline before the wait elapses.
	readCh := make(chan Envelope, 8)
	errCh := make(chan error, 1)
	var once sync.Once
	go func() {
		for {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, data, err := conn.ReadMessage()
			if err != nil {
				once.Do(func() { errCh <- err })
				return
			}
			var e Envelope
			if json.Unmarshal(data, &e) == nil {
				readCh <- e
			}
		}
	}()

	select {
	case err := <-errCh:
		t.Fatalf("connection dropped despite pongs: %v", err)
	case <-time.After(350 * time.Millisecond):
	}

	payload, _ := json.Marshal(Envelope{Type: "list_conversations"})
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Fatalf("connection not writable after heartbeat period: %v", err)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case e := <-readCh:
			if e.Type == "conversations" {
				return
			}
		case err := <-errCh:
			t.Fatalf("connection closed while waiting for response: %v", err)
		case <-deadline:
			t.Fatal("timed out waiting for conversations response")
		}
	}
}

func TestWebSocketReadDeadlineDisconnectsUnresponsiveClient(t *testing.T) {
	env := newWSTestEnv(t, func(ws *WebServer) {
		ws.pingInterval = 25 * time.Millisecond
		ws.pongWait = 100 * time.Millisecond
		ws.writeWait = 100 * time.Millisecond
	})
	if _, err := CreateWebConversation(env.ws.db, "Silent"); err != nil {
		t.Fatal(err)
	}
	conn := env.dial(t)
	_ = conn // intentionally never read, so pings are never answered

	waitForCondition(t, 2*time.Second, "unresponsive client removal", func() bool {
		env.ws.mu.Lock()
		defer env.ws.mu.Unlock()
		return len(env.ws.clients) == 0
	})
}

func TestWebSocketBroadcastEvictsSlowClient(t *testing.T) {
	env := newWSTestEnv(t, nil)
	c := &wsClient{
		send: make(chan []byte, 1),
		done: make(chan struct{}),
	}
	env.ws.mu.Lock()
	env.ws.clients[c] = true
	env.ws.mu.Unlock()

	env.ws.Broadcast(Envelope{Type: "status", Content: "first"})
	env.ws.Broadcast(Envelope{Type: "status", Content: "second"})

	select {
	case <-c.done:
	case <-time.After(time.Second):
		t.Fatal("slow client was not shut down")
	}
	env.ws.mu.Lock()
	_, stillPresent := env.ws.clients[c]
	env.ws.mu.Unlock()
	if stillPresent {
		t.Fatal("slow client was not removed from clients map")
	}
}

func TestWebSocketReconnectGetsHistoryAndRunStateWithoutLiveTrace(t *testing.T) {
	env := newWSTestEnv(t, nil)
	conv, err := CreateWebConversation(env.ws.db, "Reconnect")
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendWebMessage(env.ws.db, conv.ID, openai.UserMessage("earlier")); err != nil {
		t.Fatal(err)
	}
	if err := AppendWebMessage(env.ws.db, conv.ID, openai.AssistantMessage("earlier reply")); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	manager := env.ws.manager
	manager.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		if err := req.Store.SaveUser(req.Prompt); err != nil {
			return TurnResult{Err: err}
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return TurnResult{}
		case <-ctx.Done():
			return TurnResult{Cancelled: true, Err: ctx.Err()}
		}
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	conn1 := env.dial(t)
	readWSUntil(t, conn1, 2*time.Second, func(e Envelope) bool {
		return e.Type == "run_state" && e.ConversationID == conv.ID
	})

	chatMsg, _ := json.Marshal(Envelope{Type: "chat_message", ConversationID: conv.ID, ID: "m1", Content: "active prompt"})
	if err := conn1.WriteMessage(websocket.TextMessage, chatMsg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not start")
	}
	readWSUntil(t, conn1, 2*time.Second, func(e Envelope) bool {
		return e.Type == "user" && e.ID == "m1"
	})

	// Simulate a live, in-progress tool trace broadcast before disconnecting.
	env.ws.Broadcast(Envelope{
		Type:           "tool_call",
		ID:             "live-tool",
		Tool:           "bash_tool",
		Summary:        "sleep 30",
		Details:        "Command: sleep 30",
		ConversationID: conv.ID,
	})
	readWSUntil(t, conn1, 2*time.Second, func(e Envelope) bool {
		return e.Type == "tool_call" && e.ID == "live-tool"
	})
	_ = conn1.Close()

	// Reconnect: canonical history + running state must arrive, without the
	// in-progress tool trace.
	conn2 := env.dial(t)
	var hist Envelope
	var state Envelope
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (hist.Content == "" || state.ConversationID == "") {
		e, err := readWSEnvelope(t, conn2, time.Until(deadline))
		if err != nil {
			t.Fatalf("read reconnect snapshot: %v", err)
		}
		if e.Type == "history" && e.ConversationID == conv.ID {
			hist = e
		}
		if e.Type == "run_state" && e.ConversationID == conv.ID {
			state = e
		}
		if e.Type == "tool_call" {
			t.Fatalf("server replayed live tool trace on reconnect: %+v", e)
		}
	}
	if hist.ConversationID != conv.ID {
		t.Fatal("reconnect did not send history")
	}
	if !strings.Contains(hist.Content, "active prompt") || !strings.Contains(hist.Content, "earlier reply") {
		t.Fatalf("reconnect history missing canonical messages: %q", hist.Content)
	}
	if strings.Contains(hist.Content, "live-tool") || strings.Contains(hist.Content, "sleep 30") {
		t.Fatalf("live tool trace leaked into persisted history: %q", hist.Content)
	}
	if state.ConversationID != conv.ID || state.Content != "running" {
		t.Fatalf("reconnect run_state = %+v, want running", state)
	}

	// Explicit select also returns canonical history + running state and no trace.
	selectMsg, _ := json.Marshal(Envelope{Type: "select_conversation", ConversationID: conv.ID})
	if err := conn2.WriteMessage(websocket.TextMessage, selectMsg); err != nil {
		t.Fatal(err)
	}
	readWSUntil(t, conn2, 2*time.Second, func(e Envelope) bool {
		if e.Type == "tool_call" {
			t.Fatalf("server replayed live tool trace on select: %+v", e)
		}
		return e.Type == "history" && e.ConversationID == conv.ID
	})
	state2 := readWSUntil(t, conn2, 2*time.Second, func(e Envelope) bool {
		return e.Type == "run_state" && e.ConversationID == conv.ID
	})
	if state2.Content != "running" {
		t.Fatalf("select run_state = %q, want running", state2.Content)
	}
}

func TestWebSocketQueueFullAndCancelClearsQueue(t *testing.T) {
	env := newWSTestEnv(t, nil)
	conv, err := CreateWebConversation(env.ws.db, "Queue")
	if err != nil {
		t.Fatal(err)
	}
	env.ws.manager.queueLimit = 1

	started := make(chan struct{}, 1)
	env.ws.manager.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return TurnResult{Cancelled: true, Err: ctx.Err()}
	}

	conn := env.dial(t)
	readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool { return e.Type == "run_state" })

	sendChat := func(id, content string) {
		t.Helper()
		msg, _ := json.Marshal(Envelope{Type: "chat_message", ConversationID: conv.ID, ID: id, Content: content})
		if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
			t.Fatal(err)
		}
	}
	sendChat("active-id", "active")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("active run did not start")
	}
	readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool {
		return e.Type == "user" && e.ID == "active-id"
	})

	// Fill the 1-slot queue.
	sendChat("queued-id", "queued")
	readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool {
		return e.Type == "user" && e.ID == "queued-id"
	})

	// Next message is rejected with queue_error.
	sendChat("rejected-id", "rejected")
	qErr := readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool {
		return e.Type == "queue_error" && e.ConversationID == conv.ID
	})
	if qErr.ID != "rejected-id" {
		t.Fatalf("queue_error id = %q, want rejected-id", qErr.ID)
	}
	if qErr.Content == "" {
		t.Fatal("queue_error missing message")
	}

	// Cancel cancels the active run and reports dropped queued message IDs.
	cancelPayload, _ := json.Marshal(Envelope{Type: "cancel_conversation", ConversationID: conv.ID})
	if err := conn.WriteMessage(websocket.TextMessage, cancelPayload); err != nil {
		t.Fatal(err)
	}
	cleared := readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool {
		return e.Type == "queue_cleared" && e.ConversationID == conv.ID
	})
	if len(cleared.IDs) != 1 || cleared.IDs[0] != "queued-id" {
		t.Fatalf("queue_cleared ids = %v, want [queued-id]", cleared.IDs)
	}
	idle := readWSUntil(t, conn, 2*time.Second, func(e Envelope) bool {
		return e.Type == "run_state" && e.ConversationID == conv.ID && e.Content == "idle"
	})
	if idle.Content != "idle" {
		t.Fatalf("run_state = %q", idle.Content)
	}
	// Drain any remaining status events and ensure no user event appeared for
	// the rejected message.
	for {
		e, err := readWSEnvelope(t, conn, 100*time.Millisecond)
		if err != nil {
			break
		}
		if e.Type == "user" && e.ID == "rejected-id" {
			t.Fatal("rejected message was echoed as a user message")
		}
	}
}
