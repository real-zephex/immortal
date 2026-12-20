package utils

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
)

const defaultWebQueueLimit = 16

var (
	ErrQueueFull           = errors.New("Queue is full — wait for the current run or stop it.")
	ErrConversationBusy    = errors.New("Conversation is busy.")
	ErrManagerShuttingDown = errors.New("Runtime is shutting down.")
)

type webBroadcaster interface {
	Broadcast(Envelope)
	BroadcastConversations()
}

type managerSubscriber struct {
	ch chan Envelope
}

type queuedMessage struct {
	ID      string
	Content string
}

type webSession struct {
	queue        []queuedMessage
	active       bool
	activeCancel context.CancelFunc
	done         chan struct{}
}

// WebManager owns a per-conversation worker + FIFO queue. Different
// conversations run in parallel; messages within one conversation run in
// order on a single worker goroutine.
type WebManager struct {
	db          *sql.DB
	broadcaster webBroadcaster

	mu           sync.Mutex
	sessions     map[string]*webSession
	closing      map[string]bool
	shuttingDown bool
	subscribers  map[*managerSubscriber]struct{}
	wg           sync.WaitGroup

	queueLimit int
	runner     func(context.Context, TurnRequest) TurnResult
}

func NewWebManager(db *sql.DB, broadcasters ...webBroadcaster) *WebManager {
	m := &WebManager{
		db:          db,
		sessions:    make(map[string]*webSession),
		closing:     make(map[string]bool),
		subscribers: make(map[*managerSubscriber]struct{}),
		queueLimit:  defaultWebQueueLimit,
	}
	if len(broadcasters) > 0 {
		m.broadcaster = broadcasters[0]
	}
	m.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		return RunTurn(ctx, req)
	}
	return m
}

// Subscribe registers an in-process listener for manager events. This is used
// by the TUI so terminal and browser surfaces can share one conversation
// runtime. The returned channel is closed by the unsubscribe function.
func (m *WebManager) Subscribe(buffer int) (<-chan Envelope, func()) {
	if buffer <= 0 {
		buffer = 256
	}
	sub := &managerSubscriber{ch: make(chan Envelope, buffer)}
	m.mu.Lock()
	if m.subscribers == nil {
		m.subscribers = make(map[*managerSubscriber]struct{})
	}
	m.subscribers[sub] = struct{}{}
	m.mu.Unlock()
	var once sync.Once
	return sub.ch, func() {
		once.Do(func() {
			m.mu.Lock()
			if _, ok := m.subscribers[sub]; ok {
				delete(m.subscribers, sub)
				close(sub.ch)
			}
			m.mu.Unlock()
		})
	}
}

func (m *WebManager) notifyLocked(env Envelope) {
	for sub := range m.subscribers {
		select {
		case sub.ch <- env:
		default:
			// Never stall a worker because a listener fell behind. Listeners
			// can recover canonical state from the database if needed.
		}
	}
}

// Publish broadcasts an envelope to web clients and in-process subscribers.
func (m *WebManager) Publish(env Envelope) {
	m.mu.Lock()
	m.broadcastLocked(env)
	m.mu.Unlock()
}

// PublishConversations broadcasts the latest conversation list to web clients
// and notifies in-process subscribers that the list changed.
func (m *WebManager) PublishConversations() {
	m.mu.Lock()
	m.broadcastConversationsLocked()
	m.mu.Unlock()
}

func (m *WebManager) broadcastLocked(env Envelope) {
	if m.broadcaster != nil {
		m.broadcaster.Broadcast(env)
	}
	m.notifyLocked(env)
}

func (m *WebManager) broadcastConversationsLocked() {
	if m.broadcaster != nil {
		m.broadcaster.BroadcastConversations()
	}
	m.notifyLocked(Envelope{Type: "conversations_changed"})
}

func (m *WebManager) broadcast(env Envelope) {
	m.mu.Lock()
	m.broadcastLocked(env)
	m.mu.Unlock()
}

// Enqueue adds a message to the conversation queue, starting a worker if
// needed. It returns ErrQueueFull when the bounded queue is full. Queue state
// and the echoed user event are broadcast under the manager lock so queue
// clears can never overtake the messages they drop.
func (m *WebManager) Enqueue(ctx context.Context, conversationID, messageID, content string) error {
	return m.enqueue(ctx, conversationID, messageID, content, true)
}

func (m *WebManager) enqueue(ctx context.Context, conversationID, messageID, content string, broadcastUser bool) error {
	if strings.TrimSpace(conversationID) == "" || strings.TrimSpace(content) == "" {
		return fmt.Errorf("conversation_id and content required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := GetWebConversation(m.db, conversationID); err != nil {
		return fmt.Errorf("conversation not found")
	}

	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		return ErrManagerShuttingDown
	}
	if m.closing[conversationID] {
		m.mu.Unlock()
		return ErrConversationBusy
	}
	s := m.sessions[conversationID]
	startWorker := false
	if s == nil {
		s = &webSession{done: make(chan struct{})}
		m.sessions[conversationID] = s
		startWorker = true
	}
	if len(s.queue) >= m.queueLimit {
		if startWorker {
			delete(m.sessions, conversationID)
			close(s.done)
		}
		m.mu.Unlock()
		return ErrQueueFull
	}
	wasActive := s.active
	s.queue = append(s.queue, queuedMessage{ID: messageID, Content: content})
	if wasActive {
		m.broadcastLocked(Envelope{
			Type:           "run_state",
			Content:        "running",
			ConversationID: conversationID,
			QueueDepth:     len(s.queue),
		})
	}
	if broadcastUser {
		m.broadcastLocked(Envelope{
			Type:           "user",
			ID:             messageID,
			Content:        content,
			ConversationID: conversationID,
		})
	}
	if startWorker {
		m.wg.Add(1)
		go m.worker(ctx, conversationID, s)
	}
	m.mu.Unlock()
	return nil
}

// ProcessMessage keeps the old entry point as an enqueue wrapper.
func (m *WebManager) ProcessMessage(ctx context.Context, conversationID, content string) {
	if strings.TrimSpace(conversationID) == "" || strings.TrimSpace(content) == "" {
		return
	}
	if err := m.enqueue(ctx, conversationID, "", content, false); err != nil {
		log.Printf("[web-manager] enqueue %s failed: %v", conversationID, err)
	}
}

func (m *WebManager) worker(ctx context.Context, convID string, s *webSession) {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		if len(s.queue) == 0 {
			if m.sessions[convID] == s {
				delete(m.sessions, convID)
			}
			close(s.done)
			m.broadcastLocked(Envelope{Type: "run_state", Content: "idle", ConversationID: convID})
			m.mu.Unlock()
			return
		}
		msg := s.queue[0]
		s.queue = s.queue[1:]
		turnCtx, cancel := context.WithCancel(ctx)
		s.active = true
		s.activeCancel = cancel
		depth := len(s.queue)
		m.broadcastLocked(Envelope{Type: "run_state", Content: "running", ConversationID: convID, QueueDepth: depth})
		m.mu.Unlock()

		store := NewWebConversationStore(m.db, convID)
		store.OnConversationTitleUpdate = func(conv WebConversation) {
			m.mu.Lock()
			m.broadcastLocked(Envelope{Type: "conversation_updated", ConversationID: conv.ID, Content: conv.Title})
			m.broadcastConversationsLocked()
			m.mu.Unlock()
		}
		store.OnConversationsChanged = func() {
			m.mu.Lock()
			m.broadcastConversationsLocked()
			m.mu.Unlock()
		}

		runner := m.runner
		if runner == nil {
			runner = RunTurn
		}
		result := runner(turnCtx, TurnRequest{
			ConversationID: convID,
			Prompt:         msg.Content,
			Ephemeral:      strings.HasPrefix(msg.Content, "⏰ "),
			Store:          store,
			Observer:       m.webObserver(convID),
		})
		cancel()

		m.mu.Lock()
		s.active = false
		s.activeCancel = nil
		if ctx.Err() != nil {
			s.queue = nil
		}
		m.mu.Unlock()
		_ = result
	}
}

func (m *WebManager) webObserver(convID string) *TurnObserver {
	return &TurnObserver{
		Status: func(text string) {
			m.broadcast(Envelope{Type: "status", Content: text, ConversationID: convID})
		},
		Intermediate: func(text string) {
			m.broadcast(Envelope{Type: "intermediate", Content: text, ConversationID: convID})
		},
		ToolCall: func(id, tool, summary, details string) {
			m.broadcast(Envelope{
				Type:           "tool_call",
				ID:             id,
				Tool:           tool,
				Summary:        summary,
				Details:        details,
				ConversationID: convID,
			})
		},
		ToolResult: func(id, tool, result string) {
			m.broadcast(Envelope{
				Type:           "tool_result",
				ID:             id,
				Tool:           tool,
				Content:        truncateForUI(result, 6000),
				ConversationID: convID,
			})
		},
		Assistant: func(text string) {
			m.broadcast(Envelope{Type: "assistant", Content: text, ConversationID: convID})
		},
		Error: func(text string) {
			m.broadcast(Envelope{Type: "error", Content: text, ConversationID: convID})
		},
		Cancelled: func() {
			m.broadcast(Envelope{Type: "status", Content: "Run cancelled.", ConversationID: convID})
		},
	}
}

// CancelConversation cancels the active run and drops all queued messages.
// It returns the client message IDs that were dropped from the queue.
func (m *WebManager) CancelConversation(conversationID string) []string {
	m.mu.Lock()
	s := m.sessions[conversationID]
	if s == nil {
		m.mu.Unlock()
		return nil
	}
	var dropped []string
	for _, msg := range s.queue {
		if msg.ID != "" {
			dropped = append(dropped, msg.ID)
		}
	}
	s.queue = nil
	if len(dropped) > 0 {
		m.broadcastLocked(Envelope{Type: "queue_cleared", ConversationID: conversationID, IDs: dropped})
	}
	cancel := s.activeCancel
	if cancel != nil {
		// Cancel while holding the lock so a finishing worker cannot pick up
		// freshly enqueued work in between.
		cancel()
	}
	m.mu.Unlock()
	return dropped
}

// State reports whether a conversation has active/queued work and how many
// messages are waiting behind the active run.
func (m *WebManager) State(conversationID string) (running bool, queueDepth int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[conversationID]
	if s == nil {
		return false, 0
	}
	return s.active || len(s.queue) > 0, len(s.queue)
}

// IsRunning reports whether a task is active or queued for the conversation.
func (m *WebManager) IsRunning(conversationID string) bool {
	running, _ := m.State(conversationID)
	return running
}

func (m *WebManager) QueueDepth(conversationID string) int {
	_, depth := m.State(conversationID)
	return depth
}

func (m *WebManager) RunningCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range m.sessions {
		if s.active {
			n++
		}
	}
	return n
}

func (m *WebManager) QueuedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range m.sessions {
		n += len(s.queue)
	}
	return n
}

// TryBeginExclusive reserves a conversation for an operation like clearing
// when no active/queued work or worker exists.
func (m *WebManager) TryBeginExclusive(conversationID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shuttingDown || m.closing[conversationID] {
		return false
	}
	if _, ok := m.sessions[conversationID]; ok {
		return false
	}
	m.closing[conversationID] = true
	return true
}

func (m *WebManager) EndExclusive(conversationID string) {
	m.mu.Lock()
	delete(m.closing, conversationID)
	m.mu.Unlock()
}

// StopAndWait marks a conversation as closing, cancels its active run, drains
// its queue, and waits for the worker goroutine to exit. The caller must call
// EndExclusive after deleting/clearing the conversation.
func (m *WebManager) StopAndWait(ctx context.Context, conversationID string) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		return nil, ErrManagerShuttingDown
	}
	if m.closing[conversationID] {
		m.mu.Unlock()
		return nil, ErrConversationBusy
	}
	m.closing[conversationID] = true
	s := m.sessions[conversationID]
	var dropped []string
	var cancel context.CancelFunc
	var done <-chan struct{}
	if s != nil {
		for _, msg := range s.queue {
			if msg.ID != "" {
				dropped = append(dropped, msg.ID)
			}
		}
		s.queue = nil
		if len(dropped) > 0 {
			m.broadcastLocked(Envelope{Type: "queue_cleared", ConversationID: conversationID, IDs: dropped})
		}
		cancel = s.activeCancel
		done = s.done
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			m.mu.Lock()
			delete(m.closing, conversationID)
			m.mu.Unlock()
			return dropped, ctx.Err()
		}
	}
	return dropped, nil
}

// Shutdown cancels all active runs, drains queues, and waits for workers.
func (m *WebManager) Shutdown(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	m.shuttingDown = true
	var cancels []context.CancelFunc
	for _, s := range m.sessions {
		s.queue = nil
		if s.activeCancel != nil {
			cancels = append(cancels, s.activeCancel)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
