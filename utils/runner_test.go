package utils

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
)

type fakeConversationStore struct {
	mu            sync.Mutex
	initial       []openai.ChatCompletionMessageParamUnion
	systemSaves   int
	userSaves     []string
	turnSaves     int
	turnFull      []openai.ChatCompletionMessageParamUnion
	turnNew       []openai.ChatCompletionMessageParamUnion
	loadErr       error
	persistTurnFn func()
}

func (s *fakeConversationStore) Load() ([]openai.ChatCompletionMessageParamUnion, error) {
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	out := make([]openai.ChatCompletionMessageParamUnion, len(s.initial))
	copy(out, s.initial)
	return out, nil
}

func (s *fakeConversationStore) SaveSystem(openai.ChatCompletionMessageParamUnion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.systemSaves++
	return nil
}

func (s *fakeConversationStore) SaveUser(content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userSaves = append(s.userSaves, content)
	return nil
}

func (s *fakeConversationStore) SaveTurn(full, newMessages []openai.ChatCompletionMessageParamUnion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turnSaves++
	s.turnFull = append([]openai.ChatCompletionMessageParamUnion(nil), full...)
	s.turnNew = append([]openai.ChatCompletionMessageParamUnion(nil), newMessages...)
	return nil
}

type observerLog struct {
	mu     sync.Mutex
	events []string
}

func (l *observerLog) observer() *TurnObserver {
	return &TurnObserver{
		Status: func(s string) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.events = append(l.events, "status:"+s)
		},
		Intermediate: func(s string) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.events = append(l.events, "intermediate:"+s)
		},
		ToolCall: func(id, tool, summary, details string) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.events = append(l.events, "tool_call:"+tool)
		},
		ToolResult: func(id, tool, result string) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.events = append(l.events, "tool_result:"+tool+":"+result)
		},
		Assistant: func(s string) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.events = append(l.events, "assistant:"+s)
		},
		Error: func(s string) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.events = append(l.events, "error:"+s)
		},
		Cancelled: func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.events = append(l.events, "cancelled")
		},
	}
}

func (l *observerLog) hasPrefix(prefix string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.events {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

func TestRunTurnPersistsCompletedTurnAndEmitsEvents(t *testing.T) {
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		writeChatCompletion(w, map[string]any{
			"role":    "assistant",
			"content": "hello back",
		}, "stop")
	})

	store := &fakeConversationStore{}
	log := &observerLog{}
	result := RunTurn(context.Background(), TurnRequest{
		ConversationID: "test",
		Prompt:         "hello",
		Store:          store,
		Observer:       log.observer(),
	})
	if result.Err != nil {
		t.Fatalf("RunTurn error: %v", result.Err)
	}
	if result.Cancelled {
		t.Fatal("unexpected cancellation")
	}
	if result.Response != "hello back" {
		t.Fatalf("response = %q", result.Response)
	}
	if store.systemSaves != 1 || len(store.userSaves) != 1 || store.userSaves[0] != "hello" {
		t.Fatalf("unexpected saves: system=%d user=%v", store.systemSaves, store.userSaves)
	}
	if store.turnSaves != 1 || len(store.turnNew) != 1 {
		t.Fatalf("turn saves = %d new = %d", store.turnSaves, len(store.turnNew))
	}
	if !log.hasPrefix("assistant:hello back") {
		t.Fatalf("observer events missing assistant: %v", log.events)
	}
	if log.hasPrefix("cancelled") || log.hasPrefix("error:") {
		t.Fatalf("unexpected observer events: %v", log.events)
	}
}

func TestRunTurnEphemeralDoesNotPersist(t *testing.T) {
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		writeChatCompletion(w, map[string]any{
			"role":    "assistant",
			"content": "scheduled reply",
		}, "stop")
	})

	store := &fakeConversationStore{
		initial: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage("sys"),
			openai.UserMessage("old"),
			openai.AssistantMessage("old reply"),
		},
	}
	log := &observerLog{}
	result := RunTurn(context.Background(), TurnRequest{
		ConversationID: "test",
		Prompt:         "⏰ scheduled",
		Ephemeral:      true,
		Store:          store,
		Observer:       log.observer(),
	})
	if result.Err != nil || result.Cancelled {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.Response != "scheduled reply" {
		t.Fatalf("response = %q", result.Response)
	}
	if len(store.userSaves) != 0 || store.turnSaves != 0 {
		t.Fatalf("ephemeral turn persisted: user=%v turns=%d", store.userSaves, store.turnSaves)
	}
	if !log.hasPrefix("assistant:scheduled reply") {
		t.Fatalf("missing assistant event: %v", log.events)
	}
}

func TestRunTurnCancellationDuringModelDoesNotPersist(t *testing.T) {
	started := make(chan struct{}, 1)
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &fakeConversationStore{}
	log := &observerLog{}
	type outcome struct {
		result TurnResult
	}
	done := make(chan outcome, 1)
	go func() {
		done <- outcome{RunTurn(ctx, TurnRequest{
			ConversationID: "test",
			Prompt:         "cancel me",
			Store:          store,
			Observer:       log.observer(),
		})}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("model request did not start")
	}
	cancel()
	select {
	case out := <-done:
		if !out.result.Cancelled || !errors.Is(out.result.Err, context.Canceled) {
			t.Fatalf("expected cancellation, got %+v", out.result)
		}
		if len(out.result.NewMessages) != 0 {
			t.Fatalf("cancelled turn returned new messages: %d", len(out.result.NewMessages))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunTurn did not return after cancellation")
	}
	if store.turnSaves != 0 {
		t.Fatalf("cancelled turn persisted %d times", store.turnSaves)
	}
	if !log.hasPrefix("cancelled") {
		t.Fatalf("missing cancelled observer event: %v", log.events)
	}
	if log.hasPrefix("error:") || log.hasPrefix("assistant:") {
		t.Fatalf("cancellation should not emit error/assistant: %v", log.events)
	}
}

func TestRunTurnCancellationDuringToolDoesNotPersistPartialTrace(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	cmd := fmt.Sprintf("echo started > %q; sleep 30", marker)
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		msg := toolCallMessage("bash_tool", map[string]any{
			"command": cmd,
			"reason":  "cancel runner mid-tool",
		})
		msg["content"] = "working"
		writeChatCompletion(w, msg, "tool_calls")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &fakeConversationStore{}
	log := &observerLog{}
	done := make(chan TurnResult, 1)
	go func() {
		done <- RunTurn(ctx, TurnRequest{
			ConversationID: "test",
			Prompt:         "run slow tool",
			Store:          store,
			Observer:       log.observer(),
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("bash tool did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	var result TurnResult
	select {
	case result = <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("RunTurn did not return after tool cancellation")
	}
	if !result.Cancelled || !errors.Is(result.Err, context.Canceled) {
		t.Fatalf("expected cancellation, got %+v", result)
	}
	if store.turnSaves != 0 {
		t.Fatalf("cancelled turn persisted %d times", store.turnSaves)
	}
	if len(result.NewMessages) != 0 {
		t.Fatalf("cancelled turn returned partial messages: %d", len(result.NewMessages))
	}
	if !log.hasPrefix("intermediate:working") {
		t.Fatalf("expected intermediate event before tool, got %v", log.events)
	}
	if !log.hasPrefix("tool_call:bash_tool") {
		t.Fatalf("expected tool_call event, got %v", log.events)
	}
	var sawCancelledResult bool
	for _, e := range log.events {
		if strings.HasPrefix(e, "tool_result:") && strings.Contains(e, "Tool cancelled.") {
			sawCancelledResult = true
		}
	}
	if !sawCancelledResult {
		t.Fatalf("expected cancelled tool result, got %v", log.events)
	}
	if !log.hasPrefix("cancelled") {
		t.Fatalf("missing cancelled observer event: %v", log.events)
	}
	if log.hasPrefix("assistant:") {
		t.Fatalf("cancelled turn emitted assistant: %v", log.events)
	}
}

func TestRunTurnLoadErrorDoesNotPersistOrRunModel(t *testing.T) {
	called := false
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		writeChatCompletion(w, map[string]any{"role": "assistant", "content": "should not happen"}, "stop")
	})
	store := &fakeConversationStore{loadErr: errors.New("db down")}
	log := &observerLog{}
	result := RunTurn(context.Background(), TurnRequest{
		ConversationID: "test",
		Prompt:         "hello",
		Store:          store,
		Observer:       log.observer(),
	})
	if !errors.Is(result.Err, store.loadErr) {
		t.Fatalf("result.Err = %v, want load error", result.Err)
	}
	if result.Cancelled {
		t.Fatal("load error should not be reported as cancellation")
	}
	if called {
		t.Fatal("model was called after load failure")
	}
	if len(store.userSaves) != 0 || store.turnSaves != 0 {
		t.Fatalf("load failure persisted: user=%v turns=%d", store.userSaves, store.turnSaves)
	}
	if !log.hasPrefix("error:Failed to load conversation") {
		t.Fatalf("missing load error observer event: %v", log.events)
	}
}

func TestRunTurnModelErrorReportsErrorAndDoesNotPersistPartialTrace(t *testing.T) {
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
	})
	store := &fakeConversationStore{}
	log := &observerLog{}
	result := RunTurn(context.Background(), TurnRequest{
		ConversationID: "test",
		Prompt:         "hello",
		Store:          store,
		Observer:       log.observer(),
	})
	if result.Err == nil {
		t.Fatal("expected model error")
	}
	if result.Cancelled {
		t.Fatal("model error should not be reported as cancellation")
	}
	if result.Response != "" || len(result.NewMessages) != 0 {
		t.Fatalf("unexpected result payload: %+v", result)
	}
	if store.turnSaves != 0 {
		t.Fatalf("model error persisted %d turns", store.turnSaves)
	}
	if !log.hasPrefix("error:") {
		t.Fatalf("missing error observer event: %v", log.events)
	}
	if log.hasPrefix("assistant:") || log.hasPrefix("cancelled") {
		t.Fatalf("unexpected observer events: %v", log.events)
	}
}

func TestRunTurnRecoversPanicAndDoesNotPersist(t *testing.T) {
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		writeChatCompletion(w, toolCallMessage("bash_tool", map[string]any{
			"command": "echo should-not-run",
			"reason":  "panic recovery test",
		}), "tool_calls")
	})
	store := &fakeConversationStore{}
	log := &observerLog{}
	observer := log.observer()
	observer.Status = func(string) { panic("boom") }

	result := RunTurn(context.Background(), TurnRequest{
		ConversationID: "test",
		Prompt:         "hello",
		Store:          store,
		Observer:       observer,
	})
	if result.Err == nil || !strings.Contains(result.Err.Error(), "panic: boom") {
		t.Fatalf("result.Err = %v, want panic recovery error", result.Err)
	}
	if result.Cancelled {
		t.Fatal("panic should not be reported as cancellation")
	}
	if result.Response != "" || len(result.NewMessages) != 0 {
		t.Fatalf("panic left partial result: %+v", result)
	}
	if store.turnSaves != 0 {
		t.Fatalf("panic persisted %d turns", store.turnSaves)
	}
	if !log.hasPrefix("error:panic: boom") {
		t.Fatalf("missing panic observer event: %v", log.events)
	}
	if log.hasPrefix("assistant:") || log.hasPrefix("cancelled") {
		t.Fatalf("unexpected observer events: %v", log.events)
	}
}
