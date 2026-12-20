package tui

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"immortal/utils"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/openai/openai-go/v3"
)

func newTUITestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
		PRAGMA foreign_keys=ON;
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
		t.Fatalf("create test schema: %v", err)
	}
	return db
}

func newTUITestModel(t *testing.T, db *sql.DB, manager *utils.WebManager) (*tuiModel, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	modelName := "test-model"
	ta := textarea.New()
	ta.SetWidth(70)
	vp := viewport.New(80, 20)
	m := &tuiModel{
		db:       db,
		ctx:      ctx,
		cancel:   cancel,
		manager:  manager,
		textarea: ta,
		viewport: vp,
		width:    100,
		height:   32,
		model:    &modelName,
	}
	m.initializeChats()
	t.Cleanup(cancel)
	return m, cancel
}

func testManager(t *testing.T, db *sql.DB) *utils.WebManager {
	t.Helper()
	manager := utils.NewWebManager(db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		manager.Shutdown(ctx)
	})
	return manager
}

func pressKey(m *tuiModel, key tea.KeyMsg) {
	m.Update(key)
}

func runeKey(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func drainEvents(m *tuiModel, ch <-chan utils.Envelope) {
	for {
		select {
		case env := <-ch:
			m.Update(managerEventMsg{env: env})
		default:
			return
		}
	}
}

func waitForTUI(t *testing.T, timeout time.Duration, desc string, m *tuiModel, ch <-chan utils.Envelope, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if ch != nil {
			drainEvents(m, ch)
		}
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func activeChat(m *tuiModel) utils.WebConversation {
	for _, c := range m.chats {
		if c.ID == m.activeChatID {
			return c
		}
	}
	return utils.WebConversation{}
}

func chatByTitle(t *testing.T, m *tuiModel, title string) utils.WebConversation {
	t.Helper()
	for _, c := range m.chats {
		if c.Title == title {
			return c
		}
	}
	t.Fatalf("chat %q not found in %+v", title, m.chats)
	return utils.WebConversation{}
}

func TestCommandMenuKeyboardAndSlashOpenClose(t *testing.T) {
	m, _ := newTUITestModel(t, nil, nil)
	m.width = 100
	m.height = 32

	pressKey(m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if m.menu.mode != menuMain {
		t.Fatalf("Ctrl+P mode = %v, want main menu", m.menu.mode)
	}
	if m.menu.cursor != 0 {
		t.Fatalf("initial menu cursor = %d, want 0", m.menu.cursor)
	}
	view := m.View()
	for _, want := range []string{"COMMAND MENU", "New chat", "Switch chat", "Change model", "Exit"} {
		if !strings.Contains(view, want) {
			t.Fatalf("menu view missing %q:\n%s", want, view)
		}
	}

	pressKey(m, runeKey("j"))
	if m.menu.cursor != 1 {
		t.Fatalf("after j cursor = %d, want 1", m.menu.cursor)
	}
	pressKey(m, tea.KeyMsg{Type: tea.KeyUp})
	if m.menu.cursor != 0 {
		t.Fatalf("after up cursor = %d, want 0", m.menu.cursor)
	}
	pressKey(m, tea.KeyMsg{Type: tea.KeyDown})
	pressKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuChats {
		t.Fatalf("selecting Switch chat mode = %v, want chats menu", m.menu.mode)
	}
	pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.menu.mode != menuMain {
		t.Fatalf("Esc from chats mode = %v, want main menu", m.menu.mode)
	}
	pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.menu.mode != menuClosed {
		t.Fatalf("Esc from main mode = %v, want closed", m.menu.mode)
	}

	m.textarea.SetValue("/menu")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuMain {
		t.Fatalf("/menu mode = %v, want main menu", m.menu.mode)
	}
	pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.menu.mode != menuClosed {
		t.Fatalf("Esc should close /menu, got %v", m.menu.mode)
	}
	m.textarea.SetValue("/chats")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuChats {
		t.Fatalf("/chats mode = %v, want chats menu", m.menu.mode)
	}
	pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.menu.mode != menuClosed {
		t.Fatalf("Esc should close chats then main menu, got %v", m.menu.mode)
	}
}

func TestMenuNewChatAndSlashRenamePersist(t *testing.T) {
	db := newTUITestDB(t)
	m, _ := newTUITestModel(t, db, nil)
	if len(m.chats) != 1 || m.activeChatID == "" {
		t.Fatalf("expected one initial chat, got %+v active=%q", m.chats, m.activeChatID)
	}
	firstID := m.activeChatID

	// Menu item 0: New chat.
	pressKey(m, tea.KeyMsg{Type: tea.KeyCtrlP})
	pressKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuClosed {
		t.Fatalf("new chat should close menu, mode=%v", m.menu.mode)
	}
	if len(m.chats) != 2 || m.activeChatID == firstID {
		t.Fatalf("menu new chat did not create/select a chat: chats=%+v active=%q", m.chats, m.activeChatID)
	}

	// Slash commands.
	m.textarea.SetValue("/new Work")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.chats) != 3 {
		t.Fatalf("chats after /new Work = %d, want 3", len(m.chats))
	}
	work := activeChat(m)
	if work.Title != "Work" {
		t.Fatalf("active chat title = %q, want Work", work.Title)
	}

	m.textarea.SetValue("/rename Project Alpha")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got := activeChat(m).Title; got != "Project Alpha" {
		t.Fatalf("title after /rename = %q", got)
	}
	if _, err := utils.GetWebConversation(db, work.ID); err != nil {
		t.Fatalf("renamed conversation missing from db: %v", err)
	}
	if got := activeChat(m).Title; got != "Project Alpha" {
		t.Fatalf("renamed title = %q", got)
	}

	// Rename through the menu input overlay.
	pressKey(m, tea.KeyMsg{Type: tea.KeyCtrlP})
	pressKey(m, runeKey("j"))
	pressKey(m, runeKey("j"))
	pressKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuRename {
		t.Fatalf("rename menu mode = %v", m.menu.mode)
	}
	m.menu.input = "Renamed"
	pressKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuClosed {
		t.Fatalf("rename should close menu, mode=%v", m.menu.mode)
	}
	if got := activeChat(m).Title; got != "Renamed" || m.chatTitle(work.ID) != "Renamed" {
		t.Fatalf("menu rename title = %q / %q", got, m.chatTitle(work.ID))
	}
}

func TestMultiChatSwitchLoadsCanonicalHistoryAndIsolatesDrafts(t *testing.T) {
	db := newTUITestDB(t)
	m, _ := newTUITestModel(t, db, nil)
	first := activeChat(m)
	if err := utils.AppendWebMessage(db, first.ID, openai.UserMessage("first user")); err != nil {
		t.Fatal(err)
	}
	if err := utils.AppendWebMessage(db, first.ID, openai.AssistantMessage("first reply")); err != nil {
		t.Fatal(err)
	}
	// Re-select so the seeded canonical history is loaded.
	m.selectChat(first.ID)
	content := m.renderContent()
	if !strings.Contains(content, "first user") || !strings.Contains(content, "first reply") {
		t.Fatalf("seeded history not loaded: %q", content)
	}

	m.textarea.SetValue("/new Second")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	second := activeChat(m)
	if second.ID == first.ID {
		t.Fatal("new chat should switch active id")
	}
	if got := m.renderContent(); strings.Contains(got, "first user") || strings.Contains(got, "first reply") {
		t.Fatalf("new chat leaked previous chat history: %q", got)
	}
	m.textarea.SetValue("draft in second")

	// Open the command menu and navigate to the first chat while keeping the
	// unsent draft. Ctrl+P is used instead of /chats because slash input would
	// replace the draft in the composer.
	pressKey(m, tea.KeyMsg{Type: tea.KeyCtrlP})
	pressKey(m, runeKey("j"))
	pressKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuChats {
		t.Fatalf("chats menu mode = %v", m.menu.mode)
	}
	target := 0
	for i, c := range m.chats {
		if c.ID == first.ID {
			target = i
		}
	}
	steps := target - m.menu.cursor
	for steps < 0 {
		pressKey(m, tea.KeyMsg{Type: tea.KeyUp})
		steps++
	}
	for steps > 0 {
		pressKey(m, tea.KeyMsg{Type: tea.KeyDown})
		steps--
	}
	pressKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuClosed {
		t.Fatalf("switching chats should close menu, mode=%v", m.menu.mode)
	}
	if m.activeChatID != first.ID {
		t.Fatalf("active chat = %q, want first %q", m.activeChatID, first.ID)
	}
	if m.chatDrafts[second.ID] != "draft in second" {
		t.Fatalf("second chat draft was not preserved: %q", m.chatDrafts[second.ID])
	}
	if got := m.renderContent(); !strings.Contains(got, "first reply") || strings.Contains(got, "draft in second") {
		t.Fatalf("canonical history for first chat wrong: %q", got)
	}

	// Switch back: draft restored and first chat draft stored.
	m.textarea.SetValue("draft in first")
	m.selectChat(second.ID)
	if m.activeChatID != second.ID {
		t.Fatal("did not switch back to second chat")
	}
	if m.textarea.Value() != "draft in second" {
		t.Fatalf("restored draft = %q", m.textarea.Value())
	}
	if m.chatDrafts[first.ID] != "draft in first" {
		t.Fatalf("first draft not stored: %q", m.chatDrafts[first.ID])
	}
}

func TestDeleteAndClearChatUpdateDBAndSelection(t *testing.T) {
	db := newTUITestDB(t)
	m, _ := newTUITestModel(t, db, nil)
	first := activeChat(m)
	_ = utils.AppendWebMessage(db, first.ID, openai.UserMessage("keep?"))
	m.selectChat(first.ID)

	m.textarea.SetValue("/clear")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if n := utils.CountWebMessages(db, first.ID); n != 0 {
		t.Fatalf("messages after /clear = %d, want 0", n)
	}

	m.textarea.SetValue("/new Second")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	second := activeChat(m)
	_ = utils.AppendWebMessage(db, second.ID, openai.UserMessage("delete me"))

	m.textarea.SetValue("/delete")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu.mode != menuConfirmDelete {
		t.Fatalf("/delete menu mode = %v", m.menu.mode)
	}
	pressKey(m, runeKey("y"))
	if m.menu.mode != menuClosed {
		t.Fatalf("delete should close menu, mode=%v", m.menu.mode)
	}
	if _, err := utils.GetWebConversation(db, second.ID); err == nil {
		t.Fatal("deleted conversation still exists in DB")
	}
	if utils.CountWebMessages(db, second.ID) != 0 {
		t.Fatal("deleted conversation messages were not removed")
	}
	if m.activeChatID == second.ID || len(m.chats) != 1 || m.chats[0].ID != first.ID {
		t.Fatalf("after delete active=%q chats=%+v", m.activeChatID, m.chats)
	}

	// Clear all chats leaves a single fresh chat.
	m.chats = append(m.chats, utils.WebConversation{ID: "extra", Title: "Extra"})
	_, _ = utils.CreateWebConversation(db, "Extra real")
	m.textarea.SetValue("/clear all")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	convs, err := utils.ListWebConversations(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) != 1 || len(m.chats) != 1 || m.activeChatID != convs[0].ID {
		t.Fatalf("after /clear all convs=%+v chats=%+v active=%q", convs, m.chats, m.activeChatID)
	}
}

func newTUIMockOpenAI(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Setenv("IMMORTAL_API_KEY", "test-key")
	if err := utils.InitOpenAIClient(srv.URL, "test-model"); err != nil {
		t.Fatalf("init mock openai client: %v", err)
	}
	t.Cleanup(srv.Close)
}

type mockChatRequest struct {
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

func lastUserPrompt(r *http.Request) string {
	var req mockChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return ""
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			return req.Messages[i].Content
		}
	}
	return ""
}

func writeMockChatReply(t *testing.T, w http.ResponseWriter, content string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion",
		"created": 1,
		"model":   "test-model",
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": content},
				"finish_reason": "stop",
			},
		},
	})
}

func TestEscStopsOnlyActiveChatAndDropsItsQueue(t *testing.T) {
	db := newTUITestDB(t)
	started := make(chan string, 8)
	releaseBackground := make(chan struct{})
	newTUIMockOpenAI(t, func(w http.ResponseWriter, r *http.Request) {
		prompt := lastUserPrompt(r)
		started <- prompt
		switch prompt {
		case "background prompt":
			select {
			case <-releaseBackground:
				writeMockChatReply(t, w, "reply:background prompt")
			case <-r.Context().Done():
			}
		case "queued prompt":
			t.Errorf("queued prompt should have been dropped, but reached the model")
		default:
			<-r.Context().Done()
		}
	})
	// Register the manager cleanup after the mock server so Shutdown cancels
	// in-flight HTTP requests before httptest.Server.Close waits on them.
	manager := testManager(t, db)

	m, _ := newTUITestModel(t, db, manager)
	envCh, unsubscribe := manager.Subscribe(256)
	t.Cleanup(unsubscribe)
	chatA := activeChat(m)
	chatB, err := m.createChat("Background")
	if err != nil {
		t.Fatal(err)
	}
	m.selectChat(chatA.ID)

	m.textarea.SetValue("active prompt")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	select {
	case prompt := <-started:
		if prompt != "active prompt" {
			t.Fatalf("started prompt %q", prompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat A runner did not start")
	}
	waitForTUI(t, time.Second, "chat A active run", m, envCh, func() bool {
		return m.thinking && len(m.entries) == 1
	})

	m.textarea.SetValue("queued prompt")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	waitForTUI(t, time.Second, "chat A queued prompt", m, envCh, func() bool {
		return m.pending == 2 && len(m.entries) == 2
	})

	// Start chat B in the background while chat A stays selected.
	if err := manager.Enqueue(context.Background(), chatB.ID, "b-msg", "background prompt"); err != nil {
		t.Fatal(err)
	}
	select {
	case prompt := <-started:
		if prompt != "background prompt" {
			t.Fatalf("background started prompt %q", prompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat B runner did not start")
	}
	waitForTUI(t, time.Second, "background unread marker", m, envCh, func() bool {
		return m.chatUnread[chatB.ID] && len(m.entries) == 2
	})

	// Esc with the menu open only closes the menu and leaves the runs alive.
	pressKey(m, tea.KeyMsg{Type: tea.KeyCtrlP})
	pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if !m.manager.IsRunning(chatA.ID) || !m.manager.IsRunning(chatB.ID) {
		t.Fatal("Esc closing the menu must not cancel active chats")
	}

	// Esc with no menu cancels only chat A and drops its queued user entry.
	pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	waitForTUI(t, 2*time.Second, "chat A cancelled and chat B still running", m, envCh, func() bool {
		if m.manager.IsRunning(chatA.ID) {
			return false
		}
		for _, e := range m.entries {
			if e.kind == entryUser && e.text == "queued prompt" {
				return false
			}
		}
		return m.manager.IsRunning(chatB.ID) && len(m.entries) == 2
	})
	if got := m.renderContent(); !strings.Contains(got, "Task aborted") {
		t.Fatalf("cancelled chat missing abort notice: %q", got)
	}
	if got := m.renderContent(); strings.Contains(got, "background prompt") {
		t.Fatalf("background chat output leaked into active chat: %q", got)
	}

	// Finishing chat B should not inject its reply into chat A.
	close(releaseBackground)
	select {
	case prompt := <-started:
		t.Fatalf("unexpected extra model request %q", prompt)
	default:
	}
	waitForTUI(t, 2*time.Second, "chat B finished", m, envCh, func() bool {
		return !m.manager.IsRunning(chatB.ID)
	})
	if got := m.renderContent(); strings.Contains(got, "reply:background prompt") {
		t.Fatalf("background reply leaked into active chat: %q", got)
	}
	// Switching to chat B later must show its canonical history.
	m.selectChat(chatB.ID)
	if got := m.renderContent(); !strings.Contains(got, "background prompt") || !strings.Contains(got, "reply:background prompt") {
		t.Fatalf("chat B canonical history missing: %q", got)
	}
}

func TestSubmitPromptQueueFullShowsError(t *testing.T) {
	db := newTUITestDB(t)
	started := make(chan struct{}, 1)
	newTUIMockOpenAI(t, func(w http.ResponseWriter, r *http.Request) {
		_ = lastUserPrompt(r) // consume the request body so close/cancel is observed
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})
	manager := testManager(t, db)
	m, _ := newTUITestModel(t, db, manager)
	envCh, unsubscribe := manager.Subscribe(256)
	t.Cleanup(unsubscribe)

	m.textarea.SetValue("m1")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not start")
	}
	// 16 queued messages fill the default per-conversation queue.
	for i := 2; i <= 17; i++ {
		m.textarea.SetValue("m" + strconv.Itoa(i))
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	}
	m.textarea.SetValue("m18-overflow")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	waitForTUI(t, time.Second, "queue full error", m, envCh, func() bool {
		return strings.Contains(m.renderContent(), "Queue is full")
	})
	if strings.Contains(m.renderContent(), "m18-overflow") {
		t.Fatalf("rejected prompt should not be displayed as sent: %q", m.renderContent())
	}
}

func TestMenuFitsShortTerminalAndKeepsSelectionVisible(t *testing.T) {
	m, _ := newTUITestModel(t, nil, nil)
	m.width = 58
	m.height = 11
	pressKey(m, tea.KeyMsg{Type: tea.KeyCtrlP})
	items := mainMenuItems()
	// Move to the last action; the windowed menu must keep it visible.
	for i := 0; i < len(items)-1; i++ {
		pressKey(m, runeKey("j"))
	}
	if m.menu.cursor != len(items)-1 {
		t.Fatalf("cursor = %d, want %d", m.menu.cursor, len(items)-1)
	}
	view := m.View()
	lines := strings.Split(view, "\n")
	if len(lines) > m.height {
		t.Fatalf("menu view has %d lines, exceeds height %d", len(lines), m.height)
	}
	assertLinesWithin(t, "menu view", view, m.width)
	if !strings.Contains(view, items[len(items)-1].label) {
		t.Fatalf("selected action %q scrolled out of view:\n%s", items[len(items)-1].label, view)
	}
}
