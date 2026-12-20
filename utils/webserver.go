package utils

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// --- WebSocket protocol -------------------------------------------------
//
// Client -> Server:
//   {"type":"chat_message","conversation_id":"...","content":"..."}
//   {"type":"create_conversation","content":"title"}
//   {"type":"select_conversation","conversation_id":"..."}
//   {"type":"rename_conversation","conversation_id":"...","content":"title"}
//   {"type":"delete_conversation","conversation_id":"..."}
//   {"type":"clear_conversation","conversation_id":"..."}
//   {"type":"cancel_conversation","conversation_id":"..."}
//   {"type":"list_conversations"}
//
// Server -> Client:
//   {"type":"history","conversation_id":"...","content":"[...]"}
//   {"type":"conversations","conversations":[...]}
//   {"type":"user","content":"...","conversation_id":"..."}
//   {"type":"intermediate","content":"...","conversation_id":"..."}
//   {"type":"tool_call","id":"...","tool":"...","summary":"...","details":"...","conversation_id":"..."}
//   {"type":"tool_result","id":"...","tool":"...","content":"...","conversation_id":"..."}
//   {"type":"status","content":"...","conversation_id":"..."}
//   {"type":"run_state","content":"running|idle","queue_depth":2,"conversation_id":"..."}
//   {"type":"assistant","content":"...","conversation_id":"..."}
//   {"type":"error","content":"...","conversation_id":"..."}
//   {"type":"queue_error","id":"...","content":"...","conversation_id":"..."}
//   {"type":"queue_cleared","ids":["..."],"conversation_id":"..."}
// ------------------------------------------------------------------------------

const (
	wsReadBuffer  = 1024
	wsWriteBuffer = 1024
	wsChannel     = "default" // same channel as TUI
	wsPort        = ":8080"

	defaultPingInterval = 25 * time.Second
	defaultPongWait     = 60 * time.Second
	defaultWriteWait    = 10 * time.Second
)

// wsClient represents a single connected browser.
type wsClient struct {
	conn      *websocket.Conn
	send      chan []byte
	done      chan struct{}
	closeOnce sync.Once
}

func (c *wsClient) shutdown() {
	c.closeOnce.Do(func() {
		close(c.done)
		if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}

// wsWebServer holds all state for the web mode.
type WebServer struct {
	mu        sync.Mutex
	clients   map[*wsClient]bool
	events    chan<- Event
	db        *sql.DB
	Model     string // model name displayed in the UI header
	manager   *WebManager
	ctx       context.Context
	startedAt time.Time

	pingInterval time.Duration
	pongWait     time.Duration
	writeWait    time.Duration

	upgrader websocket.Upgrader
}

// Envelope is the JSON message sent over the wire.
type Envelope struct {
	Type           string            `json:"type"`
	Content        string            `json:"content,omitempty"`
	ID             string            `json:"id,omitempty"`
	IDs            []string          `json:"ids,omitempty"`
	Tool           string            `json:"tool,omitempty"`
	Summary        string            `json:"summary,omitempty"`
	Details        string            `json:"details,omitempty"`
	ConversationID string            `json:"conversation_id,omitempty"`
	Conversations  []WebConversation `json:"conversations,omitempty"`
	QueueDepth     int               `json:"queue_depth,omitempty"`
}

//go:embed webui.html
var indexHTML []byte

// NewWebServer creates a WebServer with its own conversation manager.
func NewWebServer(events chan<- Event, db *sql.DB) *WebServer {
	ws := newWebServer(events, db)
	ws.manager = NewWebManager(db, ws)
	return ws
}

// NewWebServerWithManager creates a WebServer that shares an existing
// conversation manager (used so the TUI and web UI share queues and chats).
func NewWebServerWithManager(events chan<- Event, db *sql.DB, manager *WebManager) *WebServer {
	ws := newWebServer(events, db)
	if manager == nil {
		manager = NewWebManager(db)
	}
	ws.manager = manager
	manager.mu.Lock()
	manager.broadcaster = ws
	manager.mu.Unlock()
	return ws
}

func newWebServer(events chan<- Event, db *sql.DB) *WebServer {
	return &WebServer{
		clients:      make(map[*wsClient]bool),
		events:       events,
		db:           db,
		startedAt:    time.Now(),
		pingInterval: defaultPingInterval,
		pongWait:     defaultPongWait,
		writeWait:    defaultWriteWait,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		},
	}
}

func (ws *WebServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", ws.handleWebSocket)
	mux.HandleFunc("/api/conversations", ws.handleConversationsAPI)
	mux.HandleFunc("/api/status", ws.handleStatusAPI)
	mux.HandleFunc("/api/export", ws.handleExportAPI)

	// Serve a small static web UI from memory.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		html := strings.ReplaceAll(string(indexHTML), "__MODEL__", ws.Model)
		w.Write([]byte(html))
	})
	return mux
}

// Start launches the HTTP + WebSocket server and blocks until ctx is cancelled.
func (ws *WebServer) Start(ctx context.Context) {
	ws.ctx = ctx
	srv := &http.Server{
		Addr:    wsPort,
		Handler: ws.routes(),
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ws.manager.Shutdown(shutdownCtx)
		ws.closeAllClients()
		srv.Shutdown(shutdownCtx)
	}()

	DebugPrint("Web server started on http://localhost%s\n", wsPort)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("Web server error: %v", err)
	}
}

func (ws *WebServer) handleConversationsAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	convs, _ := ListWebConversations(ws.db)
	_ = json.NewEncoder(w).Encode(map[string]any{"conversations": convs})
}

func (ws *WebServer) handleStatusAPI(w http.ResponseWriter, r *http.Request) {
	ws.mu.Lock()
	clients := len(ws.clients)
	ws.mu.Unlock()

	convs, _ := ListWebConversations(ws.db)
	status := map[string]any{
		"model":           ws.Model,
		"uptime_seconds":  int64(time.Since(ws.startedAt).Seconds()),
		"started_at":      ws.startedAt.UTC().Format(time.RFC3339),
		"pid":             os.Getpid(),
		"clients":         clients,
		"conversations":   len(convs),
		"channel":         "web",
		"active_runs":     ws.manager.RunningCount(),
		"queued_messages": ws.manager.QueuedCount(),
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(status)
}

func (ws *WebServer) handleExportAPI(w http.ResponseWriter, r *http.Request) {
	convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
	if convID == "" {
		http.Error(w, "conversation_id required", http.StatusBadRequest)
		return
	}
	markdown, err := ws.exportMarkdown(convID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	filename := "immortal-chat.md"
	if conv, err := GetWebConversation(ws.db, convID); err == nil {
		filename = sanitizeFilename(conv.Title) + ".md"
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	_, _ = w.Write([]byte(markdown))
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r == ' ', r == '-', r == '_':
			return '-'
		default:
			return -1
		}
	}, name)
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}
	name = strings.Trim(name, "-")
	if name == "" {
		return "immortal-chat"
	}
	if len(name) > 60 {
		name = strings.TrimRight(name[:60], "-")
	}
	return name
}

// exportMarkdown renders a conversation as a portable Markdown transcript.
func (ws *WebServer) exportMarkdown(convID string) (string, error) {
	conv, err := GetWebConversation(ws.db, convID)
	if err != nil {
		return "", fmt.Errorf("conversation not found")
	}
	params := LoadWebMessages(ws.db, convID)

	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", conv.Title)
	fmt.Fprintf(&b, "_Exported %s from Immortal Agent._\n\n", time.Now().Format("2006-01-02 15:04"))
	for _, param := range params {
		raw, err := json.Marshal(param)
		if err != nil {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		role, _ := msg["role"].(string)
		content, _ := msg["content"].(string)
		switch role {
		case "user":
			if strings.TrimSpace(content) == "" {
				continue
			}
			b.WriteString("## You\n\n" + content + "\n\n")
		case "assistant":
			if strings.TrimSpace(content) != "" {
				b.WriteString("## Immortal\n\n" + content + "\n\n")
			}
			if calls, ok := msg["tool_calls"].([]any); ok && len(calls) > 0 {
				b.WriteString("### Tool calls\n\n")
				for _, rawCall := range calls {
					call, _ := rawCall.(map[string]any)
					fn, _ := call["function"].(map[string]any)
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					fmt.Fprintf(&b, "- `%s`\n\n```json\n%s\n```\n\n", name, args)
				}
			}
		case "tool":
			if strings.TrimSpace(content) == "" {
				continue
			}
			b.WriteString("### Tool result\n\n```\n" + truncateForUI(content, 4000) + "\n```\n\n")
		}
	}
	return b.String(), nil
}

// truncateForUI bounds text sent to the browser or export.
func truncateForUI(text string, max int) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	return text[:max] + "\n… (truncated)"
}

func (ws *WebServer) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := ws.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WS upgrade error: %v", err)
		return
	}

	client := &wsClient{
		conn: conn,
		send: make(chan []byte, 256),
		done: make(chan struct{}),
	}
	ws.mu.Lock()
	ws.clients[client] = true
	clientCount := len(ws.clients)
	ws.mu.Unlock()
	log.Printf("[web] client connected (%d active) from %s", clientCount, r.RemoteAddr)

	// Send an initial snapshot immediately so a connecting/reconnecting client
	// can render canonical history and the current run state without waiting
	// for a round trip. Clients may still request another conversation.
	go func() {
		convs, _ := ListWebConversations(ws.db)
		if len(convs) == 0 {
			if conv, err := CreateWebConversation(ws.db, "New chat"); err == nil {
				convs = []WebConversation{conv}
			}
		}
		ws.sendConversations(client, convs)
		if len(convs) > 0 {
			ws.sendHistoryForConv(client, convs[0].ID)
			ws.sendRunState(client, convs[0].ID)
		}
	}()

	go ws.writePump(client)
	go ws.readPump(client)
}

// writePump drains client.send, writes to the socket, and sends heartbeats.
// It is the only goroutine that writes data/control frames to the connection.
func (ws *WebServer) writePump(c *wsClient) {
	pingInterval := ws.pingInterval
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
	writeWait := ws.writeWait
	if writeWait <= 0 {
		writeWait = defaultWriteWait
	}
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	defer ws.removeClient(c)

	for {
		select {
		case msg := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

// readPump reads incoming client envelopes and renews the read deadline on
// pongs and any valid message.
func (ws *WebServer) readPump(c *wsClient) {
	defer ws.removeClient(c)

	pongWait := ws.pongWait
	if pongWait <= 0 {
		pongWait = defaultPongWait
	}
	c.conn.SetReadLimit(1 << 20) // 1MB
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		c.conn.SetReadDeadline(time.Now().Add(pongWait))

		var env Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			log.Printf("[web] could not parse ws message: %s", string(data))
			ws.sendToClient(c, Envelope{Type: "error", Content: "invalid JSON message"})
			continue
		}
		ws.handleClientEnvelope(c, env)
	}
}

func (ws *WebServer) handleClientEnvelope(c *wsClient, env Envelope) {
	baseCtx := ws.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	switch env.Type {
	case "create_conversation":
		title := strings.TrimSpace(env.Content)
		if title == "" {
			title = "New chat"
		}
		conv, err := CreateWebConversation(ws.db, title)
		if err != nil {
			ws.sendToClient(c, Envelope{Type: "error", Content: err.Error()})
			return
		}
		ws.manager.PublishConversations()
		ws.sendHistoryForConv(c, conv.ID)
		ws.sendRunState(c, conv.ID)
		// also broadcast created so clients can select it
		ws.manager.Publish(Envelope{Type: "conversation_created", ConversationID: conv.ID, Content: conv.Title})

	case "list_conversations":
		convs, _ := ListWebConversations(ws.db)
		if len(convs) == 0 {
			if conv, err := CreateWebConversation(ws.db, "New chat"); err == nil {
				convs = []WebConversation{conv}
			}
		}
		ws.sendConversations(c, convs)

	case "select_conversation":
		convID := strings.TrimSpace(env.ConversationID)
		if convID == "" {
			convID = strings.TrimSpace(env.Content)
		}
		if convID == "" {
			return
		}
		if _, err := GetWebConversation(ws.db, convID); err != nil {
			ws.sendToClient(c, Envelope{Type: "error", Content: "conversation not found", ConversationID: convID})
			return
		}
		ws.sendHistoryForConv(c, convID)
		ws.sendRunState(c, convID)

	case "delete_conversation":
		convID := strings.TrimSpace(env.ConversationID)
		if convID == "" {
			convID = strings.TrimSpace(env.Content)
		}
		if convID == "" {
			return
		}
		waitCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
		_, err := ws.manager.StopAndWait(waitCtx, convID)
		cancel()
		if err != nil {
			ws.sendToClient(c, Envelope{Type: "error", Content: "Could not stop the active run: " + err.Error(), ConversationID: convID})
			return
		}
		if err := DeleteWebConversation(ws.db, convID); err != nil {
			ws.manager.EndExclusive(convID)
			ws.sendToClient(c, Envelope{Type: "error", Content: err.Error(), ConversationID: convID})
			return
		}
		ws.manager.EndExclusive(convID)
		ws.manager.Publish(Envelope{Type: "conversation_deleted", ConversationID: convID})
		ws.manager.PublishConversations()
		// ensure at least one remains
		convs, _ := ListWebConversations(ws.db)
		if len(convs) == 0 {
			if nc, err := CreateWebConversation(ws.db, "New chat"); err == nil {
				ws.manager.PublishConversations()
				ws.manager.Publish(Envelope{Type: "conversation_created", ConversationID: nc.ID, Content: nc.Title})
			}
		}

	case "clear_conversation":
		convID := strings.TrimSpace(env.ConversationID)
		if convID == "" {
			return
		}
		if !ws.manager.TryBeginExclusive(convID) {
			ws.sendToClient(c, Envelope{Type: "error", Content: "Stop the current run before clearing this conversation.", ConversationID: convID})
			return
		}
		if _, err := GetWebConversation(ws.db, convID); err != nil {
			ws.manager.EndExclusive(convID)
			ws.sendToClient(c, Envelope{Type: "error", Content: "conversation not found", ConversationID: convID})
			return
		}
		if err := SaveWebConversation(ws.db, convID, nil); err != nil {
			ws.manager.EndExclusive(convID)
			ws.sendToClient(c, Envelope{Type: "error", Content: err.Error(), ConversationID: convID})
			return
		}
		ws.manager.EndExclusive(convID)
		ws.manager.Publish(Envelope{Type: "conversation_cleared", ConversationID: convID})
		ws.manager.PublishConversations()

	case "cancel_conversation":
		convID := strings.TrimSpace(env.ConversationID)
		if convID == "" {
			return
		}
		ws.manager.CancelConversation(convID)

	case "rename_conversation":
		convID := strings.TrimSpace(env.ConversationID)
		title := strings.TrimSpace(env.Content)
		if convID == "" || title == "" {
			return
		}
		_ = RenameWebConversation(ws.db, convID, title)
		ws.manager.PublishConversations()
		ws.manager.Publish(Envelope{Type: "conversation_updated", ConversationID: convID, Content: title})

	case "chat_message":
		convID := strings.TrimSpace(env.ConversationID)
		if strings.TrimSpace(env.Content) == "" || convID == "" {
			ws.sendToClient(c, Envelope{Type: "error", Content: "conversation_id and content required"})
			return
		}
		// verify exists
		if _, err := GetWebConversation(ws.db, convID); err != nil {
			ws.sendToClient(c, Envelope{Type: "error", Content: "conversation not found", ConversationID: convID})
			return
		}
		msgID := strings.TrimSpace(env.ID)
		if msgID == "" {
			msgID = newWebID()
		}
		if err := ws.manager.Enqueue(baseCtx, convID, msgID, env.Content); err != nil {
			envType := "error"
			if err == ErrQueueFull {
				envType = "queue_error"
			}
			ws.sendToClient(c, Envelope{Type: envType, Content: err.Error(), ConversationID: convID, ID: msgID})
			return
		}
		log.Printf("[web] ← user message conv=%s: %s", convID, env.Content)

	default:
		log.Printf("[web] ignoring ws message type=%q", env.Type)
	}
}

func (ws *WebServer) sendRunState(c *wsClient, convID string) {
	running, depth := ws.manager.State(convID)
	content := "idle"
	if running {
		content = "running"
	}
	ws.sendToClient(c, Envelope{Type: "run_state", Content: content, ConversationID: convID, QueueDepth: depth})
}

func (ws *WebServer) sendHistoryForConv(c *wsClient, convID string) {
	params := LoadWebMessages(ws.db, convID)
	env := Envelope{Type: "history", ConversationID: convID}
	if len(params) > 0 {
		jsonData, _ := json.Marshal(params)
		env.Content = string(jsonData)
	}
	ws.sendToClient(c, env)
}

func (ws *WebServer) sendConversations(c *wsClient, convs []WebConversation) {
	if convs == nil {
		convs = []WebConversation{}
	}
	ws.sendToClient(c, Envelope{Type: "conversations", Conversations: convs})
}

func (ws *WebServer) trySendToClient(c *wsClient, data []byte) bool {
	if c == nil {
		return false
	}
	select {
	case c.send <- data:
		return true
	case <-c.done:
		return false
	default:
		return false
	}
}

func (ws *WebServer) sendToClient(c *wsClient, env Envelope) {
	if c == nil {
		return
	}
	data, err := json.Marshal(env)
	if err != nil {
		return
	}
	if !ws.trySendToClient(c, data) {
		// A full send buffer means this client is not keeping up. Drop the
		// connection so it reconnects and resyncs from canonical history.
		ws.removeClient(c)
	}
}

func (ws *WebServer) removeClient(c *wsClient) {
	if c == nil {
		return
	}
	ws.mu.Lock()
	_, existed := ws.clients[c]
	if existed {
		delete(ws.clients, c)
	}
	clientCount := len(ws.clients)
	ws.mu.Unlock()
	c.shutdown()
	if existed {
		log.Printf("[web] client disconnected (%d active)", clientCount)
	}
}

// closeAllClients disconnects every websocket (used during server shutdown).
// WebSocket connections are hijacked and are not closed by http.Server.Shutdown.
func (ws *WebServer) closeAllClients() {
	ws.mu.Lock()
	clients := make([]*wsClient, 0, len(ws.clients))
	for c := range ws.clients {
		clients = append(clients, c)
		delete(ws.clients, c)
	}
	ws.mu.Unlock()
	for _, c := range clients {
		c.shutdown()
	}
}

// BroadcastConversations fetches latest list and broadcasts to all clients.
func (ws *WebServer) BroadcastConversations() {
	convs, _ := ListWebConversations(ws.db)
	if convs == nil {
		convs = []WebConversation{}
	}
	ws.Broadcast(Envelope{Type: "conversations", Conversations: convs})
}

// Broadcast sends an envelope to every connected client. Slow clients whose
// send buffer is full are disconnected instead of silently losing events.
func (ws *WebServer) Broadcast(env Envelope) {
	data, err := json.Marshal(env)
	if err != nil {
		return
	}
	ws.mu.Lock()
	var slow []*wsClient
	for c := range ws.clients {
		select {
		case c.send <- data:
		case <-c.done:
			delete(ws.clients, c)
			slow = append(slow, c)
		default:
			delete(ws.clients, c)
			slow = append(slow, c)
		}
	}
	ws.mu.Unlock()
	for _, c := range slow {
		log.Printf("[web] evicting slow client (send buffer full)")
		c.shutdown()
	}
}
