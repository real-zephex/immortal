package utils

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func waitSubscriberEnvelope(t *testing.T, ch <-chan Envelope, timeout time.Duration, desc string, match func(Envelope) bool) Envelope {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case env, ok := <-ch:
			if !ok {
				t.Fatalf("subscriber channel closed while waiting for %s", desc)
			}
			if match(env) {
				return env
			}
		case <-deadline:
			t.Fatalf("timed out waiting for subscriber event: %s", desc)
		}
	}
}

func waitClientEnvelope(t *testing.T, ch <-chan []byte, timeout time.Duration, desc string, match func(Envelope) bool) Envelope {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case raw := <-ch:
			var env Envelope
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("decode client envelope: %v", err)
			}
			if match(env) {
				return env
			}
		case <-deadline:
			t.Fatalf("timed out waiting for client event: %s", desc)
		}
	}
}

func TestWebServerWithManagerSharesEventsAndQueue(t *testing.T) {
	db := newTestWebDB(t)
	conv, err := CreateWebConversation(db, "Shared")
	if err != nil {
		t.Fatal(err)
	}
	manager := NewWebManager(db)
	ws := NewWebServerWithManager(make(chan Event, 1), db, manager)
	if ws.manager != manager {
		t.Fatal("WebServerWithManager did not use the provided manager")
	}

	client := &wsClient{send: make(chan []byte, 64), done: make(chan struct{})}
	ws.mu.Lock()
	ws.clients[client] = true
	ws.mu.Unlock()

	subCh, unsubscribe := manager.Subscribe(64)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
	started := make(chan string, 4)
	manager.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		started <- req.Prompt
		select {
		case <-release:
			return TurnResult{Response: "ok"}
		case <-ctx.Done():
			return TurnResult{Cancelled: true, Err: ctx.Err()}
		}
	}
	defer func() {
		unsubscribe()
		releaseRun()
		ws.closeAllClients()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		manager.Shutdown(ctx)
	}()

	// A publish initiated by one surface (the TUI) reaches both the web
	// clients and in-process subscribers.
	manager.Publish(Envelope{Type: "conversation_updated", ConversationID: conv.ID, Content: "From TUI"})
	waitClientEnvelope(t, client.send, time.Second, "TUI publish on web client", func(e Envelope) bool {
		return e.Type == "conversation_updated" && e.ConversationID == conv.ID && e.Content == "From TUI"
	})
	waitSubscriberEnvelope(t, subCh, time.Second, "TUI publish on subscriber", func(e Envelope) bool {
		return e.Type == "conversation_updated" && e.ConversationID == conv.ID
	})

	// A message coming through the web handler uses the shared manager, and a
	// concurrent TUI enqueue for the same conversation is serialized behind it.
	ws.handleClientEnvelope(client, Envelope{
		Type:           "chat_message",
		ConversationID: conv.ID,
		ID:             "web-1",
		Content:        "from web",
	})
	select {
	case prompt := <-started:
		if prompt != "from web" {
			t.Fatalf("started prompt = %q, want from web", prompt)
		}
	case <-time.After(time.Second):
		t.Fatal("web-originated run did not start")
	}
	if err := manager.Enqueue(context.Background(), conv.ID, "tui-1", "from tui"); err != nil {
		t.Fatalf("TUI enqueue to shared conversation: %v", err)
	}
	waitSubscriberEnvelope(t, subCh, time.Second, "queued user echo", func(e Envelope) bool {
		return e.Type == "user" && e.ID == "tui-1" && e.ConversationID == conv.ID
	})
	select {
	case prompt := <-started:
		t.Fatalf("second prompt %q started before first finished", prompt)
	case <-time.After(80 * time.Millisecond):
	}
	if depth := manager.QueueDepth(conv.ID); depth != 1 {
		t.Fatalf("queue depth = %d, want 1", depth)
	}
	releaseRun()
	select {
	case prompt := <-started:
		if prompt != "from tui" {
			t.Fatalf("second started prompt = %q, want from tui", prompt)
		}
	case <-time.After(time.Second):
		t.Fatal("queued TUI prompt did not start")
	}
	waitForCondition(t, 2*time.Second, "shared queue drains", func() bool {
		return !manager.IsRunning(conv.ID)
	})
}

func TestWebServerWithManagerNilCreatesManager(t *testing.T) {
	db := newTestWebDB(t)
	ws := NewWebServerWithManager(make(chan Event, 1), db, nil)
	if ws.manager == nil {
		t.Fatal("expected fallback manager")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ws.manager.Shutdown(ctx)
}
