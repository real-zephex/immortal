package utils

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestWebManagerSerializesConversationAndRunsOthersInParallel(t *testing.T) {
	db := newTestWebDB(t)
	convA, err := CreateWebConversation(db, "A")
	if err != nil {
		t.Fatal(err)
	}
	convB, err := CreateWebConversation(db, "B")
	if err != nil {
		t.Fatal(err)
	}

	manager := NewWebManager(db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		manager.Shutdown(ctx)
	})

	started := make(chan string, 8)
	release := make(chan struct{})
	manager.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		select {
		case started <- req.Prompt:
		case <-ctx.Done():
			return TurnResult{Cancelled: true, Err: ctx.Err()}
		}
		select {
		case <-release:
			return TurnResult{Response: "reply:" + req.Prompt}
		case <-ctx.Done():
			return TurnResult{Cancelled: true, Err: ctx.Err()}
		}
	}

	ctx := context.Background()
	if err := manager.Enqueue(ctx, convA.ID, "a1", "A1"); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-started:
		if p != "A1" {
			t.Fatalf("first A prompt = %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("A1 did not start")
	}

	// A second message on the same conversation must wait.
	if err := manager.Enqueue(ctx, convA.ID, "a2", "A2"); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-started:
		t.Fatalf("A2 started while A1 was still running: %q", p)
	case <-time.After(80 * time.Millisecond):
	}

	// A different conversation runs in parallel while A is blocked.
	if err := manager.Enqueue(ctx, convB.ID, "b1", "B1"); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-started:
		if p != "B1" {
			t.Fatalf("parallel prompt = %q, want B1", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("B1 did not run in parallel")
	}
	// A2 still must not have started.
	select {
	case p := <-started:
		t.Fatalf("A2 started before A1 finished: %q", p)
	default:
	}

	close(release)
	select {
	case p := <-started:
		if p != "A2" {
			t.Fatalf("expected A2 after release, got %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("A2 did not start after A1 finished")
	}

	waitForCondition(t, 2*time.Second, "all runs idle", func() bool {
		return !manager.IsRunning(convA.ID) && !manager.IsRunning(convB.ID)
	})
}

func TestWebManagerQueueFullAndCancelDropsQueue(t *testing.T) {
	db := newTestWebDB(t)
	conv, err := CreateWebConversation(db, "Queue")
	if err != nil {
		t.Fatal(err)
	}

	manager := NewWebManager(db)
	manager.queueLimit = 2
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		manager.Shutdown(ctx)
	})

	started := make(chan string, 8)
	manager.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		started <- req.Prompt
		<-ctx.Done()
		return TurnResult{Cancelled: true, Err: ctx.Err()}
	}

	ctx := context.Background()
	if err := manager.Enqueue(ctx, conv.ID, "id-active", "active"); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-started:
		if p != "active" {
			t.Fatalf("active prompt = %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active run did not start")
	}

	if err := manager.Enqueue(ctx, conv.ID, "id-q1", "q1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Enqueue(ctx, conv.ID, "id-q2", "q2"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Enqueue(ctx, conv.ID, "id-q3", "q3"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull, got %v", err)
	}
	if !manager.IsRunning(conv.ID) {
		t.Fatal("conversation should be running")
	}
	if depth := manager.QueueDepth(conv.ID); depth != 2 {
		t.Fatalf("queue depth = %d, want 2", depth)
	}

	dropped := manager.CancelConversation(conv.ID)
	if !reflect.DeepEqual(dropped, []string{"id-q1", "id-q2"}) {
		t.Fatalf("dropped = %v, want [id-q1 id-q2]", dropped)
	}
	waitForCondition(t, 2*time.Second, "session cleanup after cancel", func() bool {
		return !manager.IsRunning(conv.ID)
	})

	// No queued prompt should ever have started.
	select {
	case p := <-started:
		t.Fatalf("queued prompt started after cancellation: %q", p)
	default:
	}
	if depth := manager.QueueDepth(conv.ID); depth != 0 {
		t.Fatalf("queue depth after cancel = %d", depth)
	}
}

func TestWebManagerStopAndWaitExclusive(t *testing.T) {
	db := newTestWebDB(t)
	conv, err := CreateWebConversation(db, "Delete")
	if err != nil {
		t.Fatal(err)
	}
	manager := NewWebManager(db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		manager.Shutdown(ctx)
	})

	started := make(chan struct{}, 1)
	manager.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		started <- struct{}{}
		<-ctx.Done()
		time.Sleep(40 * time.Millisecond)
		return TurnResult{Cancelled: true, Err: ctx.Err()}
	}

	if err := manager.Enqueue(context.Background(), conv.ID, "active", "active"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}
	if err := manager.Enqueue(context.Background(), conv.ID, "queued", "queued"); err != nil {
		t.Fatal(err)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	dropped, err := manager.StopAndWait(stopCtx, conv.ID)
	if err != nil {
		t.Fatalf("StopAndWait: %v", err)
	}
	if time.Since(start) < 30*time.Millisecond {
		t.Fatal("StopAndWait returned before the active worker exited")
	}
	if !reflect.DeepEqual(dropped, []string{"queued"}) {
		t.Fatalf("dropped = %v, want [queued]", dropped)
	}
	if err := manager.Enqueue(context.Background(), conv.ID, "new", "new"); !errors.Is(err, ErrConversationBusy) {
		t.Fatalf("Enqueue while exclusive = %v, want ErrConversationBusy", err)
	}
	manager.EndExclusive(conv.ID)
	if manager.IsRunning(conv.ID) {
		t.Fatal("stopped conversation still reports running")
	}
}

func TestWebManagerShutdownCancelsRunsAndRejectsNewWork(t *testing.T) {
	db := newTestWebDB(t)
	convA, _ := CreateWebConversation(db, "A")
	convB, _ := CreateWebConversation(db, "B")

	manager := NewWebManager(db)
	started := make(chan string, 4)
	manager.runner = func(ctx context.Context, req TurnRequest) TurnResult {
		started <- req.Prompt
		<-ctx.Done()
		return TurnResult{Cancelled: true, Err: ctx.Err()}
	}

	if err := manager.Enqueue(context.Background(), convA.ID, "a", "A"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Enqueue(context.Background(), convB.ID, "b", "B"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("run did not start")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	manager.Shutdown(ctx)

	if manager.RunningCount() != 0 || manager.QueuedCount() != 0 {
		t.Fatalf("counts after shutdown: running=%d queued=%d", manager.RunningCount(), manager.QueuedCount())
	}
	if err := manager.Enqueue(context.Background(), convA.ID, "x", "nope"); !errors.Is(err, ErrManagerShuttingDown) {
		t.Fatalf("Enqueue after shutdown = %v, want ErrManagerShuttingDown", err)
	}
}

func TestWebManagerCancellationDoesNotPersistPartialToolTrace(t *testing.T) {
	db := newTestWebDB(t)
	conv, err := CreateWebConversation(db, "Cancel integration")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	cmd := fmt.Sprintf("echo started > %q; sleep 30", marker)
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		writeChatCompletion(w, toolCallMessage("bash_tool", map[string]any{
			"command": cmd,
			"reason":  "integration cancellation test",
		}), "tool_calls")
	})

	manager := NewWebManager(db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		manager.Shutdown(ctx)
	})

	if err := manager.Enqueue(context.Background(), conv.ID, "m1", "run the slow tool"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "bash tool marker", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})

	start := time.Now()
	dropped := manager.CancelConversation(conv.ID)
	if len(dropped) != 0 {
		t.Fatalf("dropped = %v, want none", dropped)
	}
	waitForCondition(t, 3*time.Second, "cancelled conversation cleanup", func() bool {
		return !manager.IsRunning(conv.ID)
	})
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancellation cleanup took %s", elapsed)
	}

	params := LoadWebMessages(db, conv.ID)
	roles := make([]string, 0, len(params))
	for _, p := range params {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var msg struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		roles = append(roles, msg.Role)
	}
	if !reflect.DeepEqual(roles, []string{"system", "user"}) {
		t.Fatalf("persisted roles = %v, want [system user] (no partial tool trace)", roles)
	}
}

func TestWebManagerSubscribeReceivesEventsAndClosesOnUnsubscribe(t *testing.T) {
	db := newTestWebDB(t)
	manager := NewWebManager(db)
	ch, unsubscribe := manager.Subscribe(4)

	manager.Publish(Envelope{Type: "status", Content: "hello", ConversationID: "c1"})
	select {
	case env := <-ch:
		if env.Type != "status" || env.Content != "hello" {
			t.Fatalf("subscriber event = %+v", env)
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber did not receive published event")
	}

	unsubscribe()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("subscriber channel should be closed after unsubscribe")
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber channel was not closed")
	}
	// Calling unsubscribe twice must be safe.
	unsubscribe()
}
