package utils

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

func initMockOpenAITest(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-release:
				cancel()
			case <-ctx.Done():
			}
		}()
		handler(w, r.WithContext(ctx))
	}))
	oldClient := openaiClient
	oldModel, _ := currentModel.Load().(string)
	openaiClient = openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(srv.URL),
	)
	SetModel("test-model")
	t.Cleanup(func() {
		close(release)
		srv.Close()
		openaiClient = oldClient
		if oldModel != "" {
			SetModel(oldModel)
		}
	})
	return srv
}

func writeChatCompletion(w http.ResponseWriter, message map[string]any, finish string) {
	if finish == "" {
		finish = "stop"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion",
		"created": 1,
		"model":   "test-model",
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finish,
			},
		},
	})
}

func toolCallMessage(name string, args map[string]any) map[string]any {
	raw, _ := json.Marshal(args)
	return map[string]any{
		"role":    "assistant",
		"content": "",
		"tool_calls": []any{
			map[string]any{
				"id":   "call_test",
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(raw),
				},
			},
		},
	}
}

func TestExecuteBashCancellationKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	marker := filepath.Join(dir, "started")
	cmd := fmt.Sprintf("echo started > %q; sleep 30 & echo $! > %q; wait", marker, pidFile)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := ExecuteToolContext(ctx, "bash_tool", map[string]any{
			"command": cmd,
			"reason":  "verify process group cancellation",
		})
		done <- result{out: out, err: err}
	}()

	// Wait until both the shell and its background child are running.
	deadline := time.Now().Add(3 * time.Second)
	var childPID int
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if childPID > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID <= 0 {
		cancel()
		t.Fatalf("background child did not start")
	}

	start := time.Now()
	cancel()

	var res result
	select {
	case res = <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("bash tool did not return promptly after cancellation")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancellation took too long: %s", elapsed)
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v (output %q)", res.err, res.out)
	}
	if !strings.Contains(res.out, "--- cancelled") {
		t.Fatalf("expected cancelled marker in output, got %q", res.out)
	}

	// The child must have been killed with the shell's process group.
	deadline = time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child %d is still alive (err=%v)", childPID, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExecuteBashTimeoutKillsProcessGroup(t *testing.T) {
	oldTimeout := bashTimeout
	bashTimeout = 150 * time.Millisecond
	t.Cleanup(func() { bashTimeout = oldTimeout })

	start := time.Now()
	out, err := ExecuteTool("bash_tool", map[string]any{
		"command": "sleep 30",
		"reason":  "verify timeout",
	})
	if err != nil {
		t.Fatalf("timeout should not be returned as error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}
	if !strings.Contains(out, "timed out after 150ms") {
		t.Fatalf("expected timeout marker, got %q", out)
	}
}

func TestHTTPToolsHonorCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	oldWeb, oldURL, oldMail := webSearchBaseURL, urlFetchBaseURL, agentMailBaseURL
	webSearchBaseURL, urlFetchBaseURL, agentMailBaseURL = srv.URL, srv.URL, srv.URL
	t.Cleanup(func() {
		webSearchBaseURL, urlFetchBaseURL, agentMailBaseURL = oldWeb, oldURL, oldMail
	})
	t.Setenv("JINA_API_KEY", "test-jina")
	t.Setenv("AGENT_MAIL_API_KEY", "test-mail")
	t.Setenv("INBOX_NAME", "inbox")

	cases := []struct {
		name string
		args map[string]any
	}{
		{"web_search", map[string]any{"topic": "golang"}},
		{"url_fetch", map[string]any{"url": "https://example.com"}},
		{"mail", map[string]any{"action": "get_threads"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Drain any stale signal.
			select {
			case <-started:
			default:
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := ExecuteToolContext(ctx, tc.name, tc.args)
				done <- err
			}()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s request did not start", tc.name)
			}
			start := time.Now()
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("%s: expected context.Canceled, got %v", tc.name, err)
				}
				if time.Since(start) > 2*time.Second {
					t.Fatalf("%s cancellation took too long", tc.name)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s did not return after cancellation", tc.name)
			}
		})
	}
}

func TestSpawnAgentsHonorsCancellation(t *testing.T) {
	started := make(chan struct{}, 2)
	initMockOpenAITest(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := ExecuteToolContext(ctx, "spawn_agents", map[string]any{
			"sub_agents": []any{
				map[string]any{"id": float64(1), "task": "task one"},
				map[string]any{"id": float64(2), "task": "task two"},
			},
			"reason": "verify sub-agent cancellation",
		})
		done <- result{out: out, err: err}
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("sub-agent %d request did not start", i+1)
		}
	}

	start := time.Now()
	cancel()
	select {
	case res := <-done:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v (output %q)", res.err, res.out)
		}
		if time.Since(start) > 3*time.Second {
			t.Fatal("sub-agent cancellation took too long")
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("spawn_agents did not return after cancellation")
	}
}
