package utils

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
)

func newTestWebDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open in-memory db: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })

	_, err = db.Exec(`
		CREATE TABLE web_conversations (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT 'New chat',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE web_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			conversation_id TEXT NOT NULL REFERENCES web_conversations(id) ON DELETE CASCADE,
			role TEXT NOT NULL,
			raw_json TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
	`)
	if err != nil {
		t.Fatalf("create web tables: %v", err)
	}
	return db
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"Audit nginx + systemd units": "audit-nginx-systemd-units",
		"   ":                         "immortal-chat",
		"***":                         "immortal-chat",
		"Hello__World!!":              "hello-world",
	}
	for in, want := range cases {
		if got := sanitizeFilename(in); got != want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExportMarkdown(t *testing.T) {
	db := newTestWebDB(t)
	conv, err := CreateWebConversation(db, "Audit / nginx")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := AppendWebMessage(db, conv.ID, openai.UserMessage("Check nginx")); err != nil {
		t.Fatalf("append user: %v", err)
	}
	if err := AppendWebMessage(db, conv.ID, openai.AssistantMessage("All good.")); err != nil {
		t.Fatalf("append assistant: %v", err)
	}

	ws := NewWebServer(make(chan Event, 1), db)
	body, err := ws.exportMarkdown(conv.ID)
	if err != nil {
		t.Fatalf("exportMarkdown: %v", err)
	}
	for _, want := range []string{"# Audit / nginx", "## You\n\nCheck nginx", "## Immortal\n\nAll good."} {
		if !strings.Contains(body, want) {
			t.Errorf("export missing %q:\n%s", want, body)
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/export?conversation_id="+conv.ID, nil)
	ws.handleExportAPI(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Errorf("content-type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, `filename="audit-nginx.md"`) {
		t.Errorf("content-disposition = %q", cd)
	}
}

func TestStatusAPIShape(t *testing.T) {
	db := newTestWebDB(t)
	ws := NewWebServer(make(chan Event, 1), db)
	ws.Model = "test-model"

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	ws.handleStatusAPI(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if out["model"] != "test-model" {
		t.Errorf("model = %v", out["model"])
	}
	for _, key := range []string{"uptime_seconds", "pid", "clients", "conversations"} {
		if _, ok := out[key]; !ok {
			t.Errorf("status missing %q", key)
		}
	}
}

func TestWebUIServesModelWithoutExternalAssets(t *testing.T) {
	html := string(indexHTML)
	if !strings.Contains(html, "__MODEL__") {
		t.Fatal("embedded web UI is missing the __MODEL__ placeholder")
	}
	for _, forbidden := range []string{"fonts.googleapis.com", "fonts.gstatic.com", "cdn.jsdelivr.net"} {
		if strings.Contains(html, forbidden) {
			t.Errorf("embedded web UI still references external asset %q", forbidden)
		}
	}
}
