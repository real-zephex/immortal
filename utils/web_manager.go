package utils

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/openai/openai-go/v3"
)

// WebManager handles per-conversation serialized execution with parallel across conversations.
type WebManager struct {
	db      *sql.DB
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	cancels map[string]context.CancelFunc
}

func NewWebManager(db *sql.DB) *WebManager {
	return &WebManager{
		db:      db,
		locks:   make(map[string]*sync.Mutex),
		cancels: make(map[string]context.CancelFunc),
	}
}

func (m *WebManager) getLock(convID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.locks[convID]; ok {
		return l
	}
	l := &sync.Mutex{}
	m.locks[convID] = l
	return l
}

// ProcessMessage handles a single user message for a given web conversation.
// It is safe to call concurrently for different conversation IDs.
// Messages for the same conversation are serialized.
func (m *WebManager) ProcessMessage(ctx context.Context, conversationID, content string) {
	if strings.TrimSpace(conversationID) == "" || strings.TrimSpace(content) == "" {
		return
	}
	// ensure conversation exists
	if _, err := GetWebConversation(m.db, conversationID); err != nil {
		log.Printf("[web-manager] conversation %s not found: %v", conversationID, err)
		return
	}

	lock := m.getLock(conversationID)
	lock.Lock()
	defer lock.Unlock()

	if WebHook != nil {
		WebHook.Broadcast(Envelope{Type: "run_state", Content: "running", ConversationID: conversationID})
		defer WebHook.Broadcast(Envelope{Type: "run_state", Content: "idle", ConversationID: conversationID})
	}

	// per-conversation cancellable context
	taskCtx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	// cancel previous if still running? we keep serialized, so shouldn't overlap, but store
	m.cancels[conversationID] = cancel
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		delete(m.cancels, conversationID)
		m.mu.Unlock()
	}()

	// load history
	params := LoadWebMessages(m.db, conversationID)
	// if empty, seed with system prompt (store it so future loads include it)
	if len(params) == 0 {
		sys := openai.SystemMessage(SystemPrompt)
		_ = AppendWebMessage(m.db, conversationID, sys)
		params = LoadWebMessages(m.db, conversationID)
		if len(params) == 0 {
			params = []openai.ChatCompletionMessageParamUnion{sys}
		}
	}

	isScheduled := strings.HasPrefix(content, "⏰ ")
	// for scheduled tasks, snapshot (ephemeral) - don't persist user or assistant
	var snap []openai.ChatCompletionMessageParamUnion
	if isScheduled {
		snap = make([]openai.ChatCompletionMessageParamUnion, len(params))
		copy(snap, params)
		snap = append(snap, openai.UserMessage(content))
		params = snap
	} else {
		// persist user message and update title if first real user message
		userMsg := openai.UserMessage(content)
		if err := AppendWebMessage(m.db, conversationID, userMsg); err != nil {
			log.Printf("[web-manager] AppendWebMessage user failed: %v", err)
		} else {
			// update title if this is first user message (only system + this user)
			if CountWebMessages(m.db, conversationID) <= 2 {
				_ = RenameWebConversation(m.db, conversationID, deriveTitle(content))
				// notify clients about title change via broadcast
				if WebHook != nil {
					if conv, err := GetWebConversation(m.db, conversationID); err == nil {
						WebHook.Broadcast(Envelope{Type: "conversation_updated", ConversationID: conversationID, Content: conv.Title})
						WebHook.BroadcastConversations()
					}
				}
			} else {
				// ensure updated_at bumped
				TouchWebConversation(m.db, conversationID)
				if WebHook != nil {
					WebHook.BroadcastConversations()
				}
			}
		}
		params = append(params, userMsg)
	}

	originalLen := len(params)

	// set routing for hooks via context + suppress hook broadcast (direct broadcast in openai.go will handle it)
	taskCtx = WithWebConvID(taskCtx, conversationID)
	suppressWebHook()
	defer unsuppressWebHook()

	response := func() (r string) {
		defer func() {
			if rec := recover(); rec != nil {
				errMsg := fmt.Sprintf("panic: %v", rec)
				DebugPrint("[PANIC] %s\n", errMsg)
				r = ""
			}
		}()
		return OpenAIManager(taskCtx, &params)
	}()

	// if no response, still need to handle hooks already broadcast. Persist only if not scheduled.
	if isScheduled {
		// ephemeral: do not persist assistant or tool messages
		return
	}

	// params now contains new assistant/tool messages appended by OpenAIManager
	if len(params) > originalLen {
		newMsgs := params[originalLen:]
		for _, pm := range newMsgs {
			if err := AppendWebMessage(m.db, conversationID, pm); err != nil {
				log.Printf("[web-manager] AppendWebMessage new failed: %v", err)
			}
		}
	}

	if response != "" {
		// Broadcast final assistant reply with conversation routing (direct, bypass suppressed hook)
		if WebHook != nil {
			WebHook.Broadcast(Envelope{Type: "assistant", Content: response, ConversationID: conversationID})
		}
		// also call ResponseHook for TUI/other listeners (web part is suppressed)
		if ResponseHook != nil {
			// temporarily unsuppress just for TUI side? ResponseHook will check suppress and skip web broadcast, but still calls orig hook
			ResponseHook(response)
		}
		log.Printf("[web-manager] [%s] assistant reply %d chars", conversationID, len(response))
	} else {
		log.Printf("[web-manager] [%s] empty response", conversationID)
		if WebHook != nil {
			WebHook.Broadcast(Envelope{Type: "status", Content: "", ConversationID: conversationID})
		}
	}
}

// CancelConversation cancels ongoing task for a conversation if any.
func (m *WebManager) CancelConversation(conversationID string) {
	m.mu.Lock()
	cancel, ok := m.cancels[conversationID]
	m.mu.Unlock()
	if ok {
		cancel()
	}
}

// IsRunning reports whether a task is currently executing for the conversation.
func (m *WebManager) IsRunning(conversationID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.cancels[conversationID]
	return ok
}
