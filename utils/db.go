package utils

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	_ "modernc.org/sqlite"
)

var DB *sql.DB

func InitDB() *sql.DB {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("Failed to get home directory: %v", err)
	}

	dbPath := filepath.Join(home, ".immortal-agent.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		log.Fatalf("Failed to open database: %v", err)
	}

	_, _ = db.Exec(`PRAGMA journal_mode=WAL`)
	_, _ = db.Exec(`PRAGMA busy_timeout=5000`)
	_, _ = db.Exec(`PRAGMA foreign_keys=ON`)

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS conversations (
			channel TEXT PRIMARY KEY,
			params_json TEXT NOT NULL,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		log.Fatalf("Failed to create conversations table: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS memories (
			id         TEXT PRIMARY KEY,
			content    TEXT NOT NULL,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		log.Fatalf("Failed to create memories table: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS web_conversations (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT 'New chat',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		log.Fatalf("Failed to create web_conversations table: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS web_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			conversation_id TEXT NOT NULL REFERENCES web_conversations(id) ON DELETE CASCADE,
			role TEXT NOT NULL,
			raw_json TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		log.Fatalf("Failed to create web_messages table: %v", err)
	}

	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS idx_web_messages_conv ON web_messages(conversation_id, id)`)
	if err != nil {
		log.Fatalf("Failed to create web_messages index: %v", err)
	}

	migrateLegacyWebConversation(db)

	return db
}

// SaveConversation stores the full params array as JSON for a channel.
// This preserves user, assistant, tool call, and tool result messages.
func SaveConversation(db *sql.DB, channel string, params []openai.ChatCompletionMessageParamUnion) {
	data, err := json.Marshal(params)
	if err != nil {
		log.Printf("Failed to marshal conversation: %v", err)
		return
	}

	_, err = db.Exec(
		`INSERT INTO conversations (channel, params_json) VALUES (?, ?)
		 ON CONFLICT(channel) DO UPDATE SET params_json = ?, updated_at = CURRENT_TIMESTAMP`,
		channel, string(data), string(data),
	)
	if err != nil {
		log.Printf("Failed to save conversation: %v", err)
	}
}

// LoadConversation loads the full params array from JSON for a channel.
func LoadConversation(db *sql.DB, channel string) []openai.ChatCompletionMessageParamUnion {
	var data string
	err := db.QueryRow("SELECT params_json FROM conversations WHERE channel = ?", channel).Scan(&data)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		log.Printf("Failed to load conversation: %v", err)
		return nil
	}

	var params []openai.ChatCompletionMessageParamUnion
	if err := json.Unmarshal([]byte(data), &params); err != nil {
		log.Printf("Failed to unmarshal conversation: %v", err)
		return nil
	}
	return params
}

func TelegramChannel(chatID int64) string {
	return fmt.Sprintf("telegram:%d", chatID)
}

func ClearConversations(db *sql.DB) {
	_, err := db.Exec("DELETE FROM conversations")
	if err != nil {
		log.Printf("Failed to clear conversations: %v", err)
	}
}

func ClearConversation(db *sql.DB, channel string) {
	_, err := db.Exec("DELETE FROM conversations WHERE channel = ?", channel)
	if err != nil {
		log.Printf("Failed to clear conversation %s: %v", channel, err)
	}
}

// ---------------------------------------------------------------------------
// Web multi-chat persistence
// ---------------------------------------------------------------------------

type WebConversation struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func CreateWebConversation(db *sql.DB, title string) (WebConversation, error) {
	if title == "" {
		title = "New chat"
	}
	id := newWebID()
	_, err := db.Exec(`INSERT INTO web_conversations (id, title) VALUES (?, ?)`, id, title)
	if err != nil {
		return WebConversation{}, err
	}
	return GetWebConversation(db, id)
}

func GetWebConversation(db *sql.DB, id string) (WebConversation, error) {
	var c WebConversation
	err := db.QueryRow(`SELECT id, title, created_at, updated_at FROM web_conversations WHERE id=?`, id).Scan(&c.ID, &c.Title, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

func ListWebConversations(db *sql.DB) ([]WebConversation, error) {
	rows, err := db.Query(`SELECT id, title, created_at, updated_at FROM web_conversations ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebConversation
	for rows.Next() {
		var c WebConversation
		if err := rows.Scan(&c.ID, &c.Title, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func DeleteWebConversation(db *sql.DB, id string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Explicitly remove messages as well as relying on ON DELETE CASCADE:
	// SQLite foreign_keys is a per-connection pragma and may be off on pooled
	// connections opened later.
	if _, err := tx.Exec(`DELETE FROM web_messages WHERE conversation_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM web_conversations WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func RenameWebConversation(db *sql.DB, id, title string) error {
	_, err := db.Exec(`UPDATE web_conversations SET title=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, title, id)
	return err
}

func TouchWebConversation(db *sql.DB, id string) {
	_, _ = db.Exec(`UPDATE web_conversations SET updated_at=CURRENT_TIMESTAMP WHERE id=?`, id)
}

// deriveTitle creates a short title from first user message
func deriveTitle(s string) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) > 40 {
		r := []rune(s)
		return string(r[:40]) + "..."
	}
	if s == "" {
		return "New chat"
	}
	return s
}

func trimSpace(s string) string { return strings.TrimSpace(s) }

func timeNowUnixNano() int64 { return time.Now().UnixNano() }
func randInt63() int64       { return rand.Int63() }

func AppendWebMessage(db *sql.DB, conversationID string, param openai.ChatCompletionMessageParamUnion) error {
	raw, err := json.Marshal(param)
	if err != nil {
		return err
	}
	// extract role for index
	var tmp map[string]any
	_ = json.Unmarshal(raw, &tmp)
	role, _ := tmp["role"].(string)
	if role == "" {
		role = "unknown"
	}
	_, err = db.Exec(`INSERT INTO web_messages (conversation_id, role, raw_json) VALUES (?, ?, ?)`, conversationID, role, string(raw))
	if err != nil {
		return err
	}
	TouchWebConversation(db, conversationID)
	return nil
}

// AppendWebMessagesBatch appends multiple params atomically and updates title if first batch
func AppendWebMessagesBatch(db *sql.DB, conversationID string, params []openai.ChatCompletionMessageParamUnion) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, p := range params {
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		var tmp map[string]any
		_ = json.Unmarshal(raw, &tmp)
		role, _ := tmp["role"].(string)
		if role == "" {
			role = "unknown"
		}
		if _, err := tx.Exec(`INSERT INTO web_messages (conversation_id, role, raw_json) VALUES (?, ?, ?)`, conversationID, role, string(raw)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	TouchWebConversation(db, conversationID)
	return nil
}

func LoadWebMessages(db *sql.DB, conversationID string) []openai.ChatCompletionMessageParamUnion {
	rows, err := db.Query(`SELECT raw_json FROM web_messages WHERE conversation_id=? ORDER BY id ASC`, conversationID)
	if err != nil {
		log.Printf("LoadWebMessages query failed: %v", err)
		return nil
	}
	defer rows.Close()
	var out []openai.ChatCompletionMessageParamUnion
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var p openai.ChatCompletionMessageParamUnion
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			log.Printf("LoadWebMessages unmarshal failed: %v", err)
			continue
		}
		out = append(out, p)
	}
	return out
}

func CountWebMessages(db *sql.DB, conversationID string) int {
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM web_messages WHERE conversation_id=?`, conversationID).Scan(&n)
	return n
}

// SaveWebConversation replaces all messages for a conversation (used for import)
func SaveWebConversation(db *sql.DB, conversationID string, params []openai.ChatCompletionMessageParamUnion) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM web_messages WHERE conversation_id=?`, conversationID); err != nil {
		return err
	}
	for _, p := range params {
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		var tmp map[string]any
		_ = json.Unmarshal(raw, &tmp)
		role, _ := tmp["role"].(string)
		if role == "" {
			role = "unknown"
		}
		if _, err := tx.Exec(`INSERT INTO web_messages (conversation_id, role, raw_json) VALUES (?, ?, ?)`, conversationID, role, string(raw)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	TouchWebConversation(db, conversationID)
	return nil
}

func ClearWebConversations(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM web_messages`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM web_conversations`); err != nil {
		return err
	}
	return tx.Commit()
}

func newWebID() string {
	// use timestamp + random suffix without extra deps
	return fmt.Sprintf("%d-%d", timeNowUnixNano(), randInt63())
}

// NewWebID returns a fresh identifier for conversations and queued messages.
func NewWebID() string { return newWebID() }

func migrateLegacyWebConversation(db *sql.DB) {
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM web_conversations`).Scan(&cnt); err != nil {
		return
	}
	if cnt > 0 {
		return
	}
	// migrate legacy "default" conversation if exists
	var data string
	if err := db.QueryRow(`SELECT params_json FROM conversations WHERE channel='default'`).Scan(&data); err != nil {
		return
	}
	var params []openai.ChatCompletionMessageParamUnion
	if err := json.Unmarshal([]byte(data), &params); err != nil || len(params) == 0 {
		return
	}
	c, err := CreateWebConversation(db, "Imported")
	if err != nil {
		return
	}
	_ = SaveWebConversation(db, c.ID, params)
	log.Printf("[db] migrated legacy default conversation to web conv %s (%d msgs)", c.ID, len(params))
}
