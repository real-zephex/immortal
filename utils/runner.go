package utils

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
)

// TurnObserver receives lifecycle events from a single agent turn.
// Callbacks are optional; a nil observer or nil callback is a no-op.
type TurnObserver struct {
	Status       func(string)
	Intermediate func(string)
	ToolCall     func(id, tool, summary, details string)
	ToolResult   func(id, tool, result string)
	Assistant    func(string)
	Error        func(string)
	Cancelled    func()
}

func (o *TurnObserver) emitStatus(text string) {
	if o != nil && o.Status != nil {
		o.Status(text)
	}
}

func (o *TurnObserver) emitIntermediate(text string) {
	if o != nil && o.Intermediate != nil {
		o.Intermediate(text)
	}
}

func (o *TurnObserver) emitToolCall(id, tool, summary, details string) {
	if o != nil && o.ToolCall != nil {
		o.ToolCall(id, tool, summary, details)
	}
}

func (o *TurnObserver) emitToolResult(id, tool, result string) {
	if o != nil && o.ToolResult != nil {
		o.ToolResult(id, tool, result)
	}
}

func (o *TurnObserver) emitAssistant(text string) {
	if o != nil && o.Assistant != nil {
		o.Assistant(text)
	}
}

func (o *TurnObserver) emitError(text string) {
	if o != nil && o.Error != nil {
		o.Error(text)
		return
	}
	DebugPrint("[ERROR] %s\n", text)
}

func (o *TurnObserver) emitCancelled() {
	if o != nil && o.Cancelled != nil {
		o.Cancelled()
	}
}

// HookObserver adapts the legacy package hooks (used by the TUI) to a
// TurnObserver. New surfaces should pass an observer directly.
func HookObserver() *TurnObserver {
	return &TurnObserver{
		Status: func(text string) {
			if StatusHook != nil {
				StatusHook(text)
			}
		},
		Intermediate: func(text string) {
			if IntermediateHook != nil {
				IntermediateHook(text)
			}
		},
		ToolCall: func(id, tool, summary, details string) {
			if PrintHook != nil {
				PrintHook(fmt.Sprintf("TOOL:%s|||%s|||%s\n", tool, summary, details))
			}
		},
		Error: func(text string) {
			if PrintHook != nil {
				PrintHook(fmt.Sprintf("[ERROR] %s\n", text))
			} else {
				DebugPrint("[ERROR] %s\n", text)
			}
		},
	}
}

// ConversationStore abstracts where a turn loads and persists its history.
type ConversationStore interface {
	Load() ([]openai.ChatCompletionMessageParamUnion, error)
	SaveSystem(msg openai.ChatCompletionMessageParamUnion) error
	SaveUser(content string) error
	SaveTurn(full []openai.ChatCompletionMessageParamUnion, newMessages []openai.ChatCompletionMessageParamUnion) error
}

// ChannelConversationStore persists a whole conversation as JSON under a
// channel key ("default", "telegram:<id>", ...). Nothing is written until a
// non-ephemeral turn completes successfully.
type ChannelConversationStore struct {
	DB      *sql.DB
	Channel string
}

func NewChannelConversationStore(db *sql.DB, channel string) *ChannelConversationStore {
	return &ChannelConversationStore{DB: db, Channel: channel}
}

func (s *ChannelConversationStore) Load() ([]openai.ChatCompletionMessageParamUnion, error) {
	return LoadConversation(s.DB, s.Channel), nil
}

func (s *ChannelConversationStore) SaveSystem(openai.ChatCompletionMessageParamUnion) error {
	return nil
}

func (s *ChannelConversationStore) SaveUser(string) error {
	return nil
}

func (s *ChannelConversationStore) SaveTurn(full []openai.ChatCompletionMessageParamUnion, _ []openai.ChatCompletionMessageParamUnion) error {
	SaveConversation(s.DB, s.Channel, full)
	return nil
}

// WebConversationStore persists individual messages for a web conversation.
// System and user messages are written before the model runs; completed
// assistant/tool messages are appended as a batch once the turn finishes.
type WebConversationStore struct {
	DB                        *sql.DB
	ConversationID            string
	OnConversationTitleUpdate func(WebConversation)
	OnConversationsChanged    func()
}

func NewWebConversationStore(db *sql.DB, conversationID string) *WebConversationStore {
	return &WebConversationStore{DB: db, ConversationID: conversationID}
}

func (s *WebConversationStore) Load() ([]openai.ChatCompletionMessageParamUnion, error) {
	return LoadWebMessages(s.DB, s.ConversationID), nil
}

func (s *WebConversationStore) SaveSystem(msg openai.ChatCompletionMessageParamUnion) error {
	return AppendWebMessage(s.DB, s.ConversationID, msg)
}

func (s *WebConversationStore) SaveUser(content string) error {
	userMsg := openai.UserMessage(content)
	if err := AppendWebMessage(s.DB, s.ConversationID, userMsg); err != nil {
		return err
	}
	if CountWebMessages(s.DB, s.ConversationID) <= 2 {
		if err := RenameWebConversation(s.DB, s.ConversationID, deriveTitle(content)); err == nil {
			if conv, err := GetWebConversation(s.DB, s.ConversationID); err == nil && s.OnConversationTitleUpdate != nil {
				s.OnConversationTitleUpdate(conv)
			}
		}
	} else {
		TouchWebConversation(s.DB, s.ConversationID)
		if s.OnConversationsChanged != nil {
			s.OnConversationsChanged()
		}
	}
	return nil
}

func (s *WebConversationStore) SaveTurn(_ []openai.ChatCompletionMessageParamUnion, newMessages []openai.ChatCompletionMessageParamUnion) error {
	if len(newMessages) == 0 {
		return nil
	}
	return AppendWebMessagesBatch(s.DB, s.ConversationID, newMessages)
}

// TurnRequest describes one prompt turn.
type TurnRequest struct {
	ConversationID string
	Prompt         string
	Ephemeral      bool
	Tools          []openai.ChatCompletionToolUnionParam
	SystemPrompt   string
	Store          ConversationStore
	Observer       *TurnObserver
}

// TurnResult is the outcome of a turn. Cancelled turns are never persisted
// past the user message and do not contain partial tool-call history.
type TurnResult struct {
	Response    string
	Cancelled   bool
	Err         error
	Duration    time.Duration
	NewMessages []openai.ChatCompletionMessageParamUnion
}

// RunTurn executes the shared load -> model/tool loop -> persist lifecycle.
func RunTurn(ctx context.Context, req TurnRequest) (result TurnResult) {
	started := time.Now()
	defer func() { result.Duration = time.Since(started) }()
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Store == nil {
		result.Err = fmt.Errorf("turn store is nil")
		req.Observer.emitError(result.Err.Error())
		return result
	}
	if strings.TrimSpace(req.Prompt) == "" {
		result.Err = fmt.Errorf("prompt is empty")
		return result
	}
	if ctx.Err() != nil {
		result.Cancelled = true
		result.Err = ctx.Err()
		req.Observer.emitCancelled()
		return result
	}

	params, err := req.Store.Load()
	if err != nil {
		log.Printf("[turn] load failed: %v", err)
		result.Err = err
		req.Observer.emitError("Failed to load conversation: " + err.Error())
		return result
	}

	systemPrompt := req.SystemPrompt
	if systemPrompt == "" {
		systemPrompt = SystemPrompt
	}
	if len(params) == 0 {
		sys := openai.SystemMessage(systemPrompt)
		if err := req.Store.SaveSystem(sys); err != nil {
			log.Printf("[turn] save system message failed: %v", err)
		}
		params = append(params, sys)
	}

	var runParams []openai.ChatCompletionMessageParamUnion
	var originalLen int
	if req.Ephemeral {
		runParams = make([]openai.ChatCompletionMessageParamUnion, len(params))
		copy(runParams, params)
		runParams = append(runParams, openai.UserMessage(req.Prompt))
		originalLen = len(runParams)
	} else {
		if err := req.Store.SaveUser(req.Prompt); err != nil {
			log.Printf("[turn] save user message failed: %v", err)
		}
		runParams = append(params, openai.UserMessage(req.Prompt))
		originalLen = len(runParams)
	}

	tools := req.Tools
	if len(tools) == 0 {
		tools = orchestratorTools
	}

	var panicked bool
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				panicked = true
				msg := fmt.Sprintf("panic: %v", rec)
				DebugPrint("[PANIC] %s\n", msg)
				result.Err = fmt.Errorf("%s", msg)
				req.Observer.emitError(msg)
			}
		}()
		var loopErr error
		result.Response, loopErr = runModelLoop(ctx, &runParams, tools, req.Observer)
		if loopErr != nil && result.Err == nil {
			result.Err = loopErr
		}
	}()

	if ctx.Err() != nil {
		result.Cancelled = true
		result.Err = ctx.Err()
		req.Observer.emitCancelled()
		return result
	}

	if result.Err == nil && len(runParams) > originalLen {
		result.NewMessages = append([]openai.ChatCompletionMessageParamUnion(nil), runParams[originalLen:]...)
	}

	if !panicked && result.Err == nil && !req.Ephemeral && (result.Response != "" || len(result.NewMessages) > 0) {
		if err := req.Store.SaveTurn(runParams, result.NewMessages); err != nil {
			log.Printf("[turn] save turn failed: %v", err)
			if result.Err == nil {
				result.Err = err
			}
		}
	}

	if result.Response != "" {
		req.Observer.emitAssistant(result.Response)
	}
	return result
}
