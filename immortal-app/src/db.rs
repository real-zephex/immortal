use std::path::PathBuf;
use std::sync::{Arc, Mutex};

use anyhow::{Context, Result, anyhow};
use rusqlite::{Connection, OptionalExtension, params};
use sha2::{Digest, Sha256};
use uuid::Uuid;

use crate::models::{MemoryRecord, Message, WebConversation};

#[derive(Clone)]
pub struct Db {
    conn: Arc<Mutex<Connection>>,
}

impl Db {
    pub fn open_default() -> Result<Self> {
        let home = dirs::home_dir().context("failed to determine home directory")?;
        Self::open(home.join(".immortal-agent.db"))
    }

    pub fn open(path: PathBuf) -> Result<Self> {
        let conn = Connection::open(&path)
            .with_context(|| format!("failed to open database {}", path.display()))?;
        let _ = conn.execute_batch(
            "PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON;",
        );
        let db = Self {
            conn: Arc::new(Mutex::new(conn)),
        };
        db.init_schema()?;
        db.migrate_legacy_web_conversation();
        Ok(db)
    }

    fn init_schema(&self) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute_batch(
            r#"
            CREATE TABLE IF NOT EXISTS conversations (
                channel TEXT PRIMARY KEY,
                params_json TEXT NOT NULL,
                updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
            );
            CREATE TABLE IF NOT EXISTS memories (
                id         TEXT PRIMARY KEY,
                content    TEXT NOT NULL,
                updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
            );
            CREATE TABLE IF NOT EXISTS web_conversations (
                id TEXT PRIMARY KEY,
                title TEXT NOT NULL DEFAULT 'New chat',
                created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
                updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
            );
            CREATE TABLE IF NOT EXISTS web_messages (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                conversation_id TEXT NOT NULL REFERENCES web_conversations(id) ON DELETE CASCADE,
                role TEXT NOT NULL,
                raw_json TEXT NOT NULL,
                created_at DATETIME DEFAULT CURRENT_TIMESTAMP
            );
            CREATE INDEX IF NOT EXISTS idx_web_messages_conv ON web_messages(conversation_id, id);
            "#,
        )
        .context("failed to create database schema")?;
        Ok(())
    }

    // ------------------------------------------------------------------
    // Channel conversations (Telegram / legacy)
    // ------------------------------------------------------------------

    pub fn save_conversation(&self, channel: &str, params: &[Message]) -> Result<()> {
        let data = serde_json::to_string(params)?;
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "INSERT INTO conversations (channel, params_json) VALUES (?1, ?2)
             ON CONFLICT(channel) DO UPDATE SET params_json = ?2, updated_at = CURRENT_TIMESTAMP",
            params![channel, data],
        )?;
        Ok(())
    }

    pub fn load_conversation(&self, channel: &str) -> Vec<Message> {
        let conn = self.conn.lock().unwrap();
        let data: Option<String> = conn
            .query_row(
                "SELECT params_json FROM conversations WHERE channel = ?1",
                params![channel],
                |row| row.get(0),
            )
            .optional()
            .ok()
            .flatten();
        let Some(data) = data else {
            return Vec::new();
        };
        serde_json::from_str(&data).unwrap_or_default()
    }

    pub fn clear_conversation(&self, channel: &str) {
        let conn = self.conn.lock().unwrap();
        let _ = conn.execute(
            "DELETE FROM conversations WHERE channel = ?1",
            params![channel],
        );
    }

    pub fn clear_all_channel_conversations(&self) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute("DELETE FROM conversations", [])?;
        Ok(())
    }

    // ------------------------------------------------------------------
    // Multi-chat (web_conversations / web_messages)
    // ------------------------------------------------------------------

    pub fn create_web_conversation(&self, title: &str) -> Result<WebConversation> {
        let title = if title.trim().is_empty() {
            "New chat"
        } else {
            title.trim()
        };
        let id = new_web_id();
        {
            let conn = self.conn.lock().unwrap();
            conn.execute(
                "INSERT INTO web_conversations (id, title) VALUES (?1, ?2)",
                params![id, title],
            )?;
        }
        self.get_web_conversation(&id)
    }

    pub fn get_web_conversation(&self, id: &str) -> Result<WebConversation> {
        let conn = self.conn.lock().unwrap();
        conn.query_row(
            "SELECT id, title, created_at, updated_at FROM web_conversations WHERE id = ?1",
            params![id],
            |row| {
                Ok(WebConversation {
                    id: row.get(0)?,
                    title: row.get(1)?,
                    created_at: row.get(2)?,
                    updated_at: row.get(3)?,
                })
            },
        )
        .with_context(|| format!("conversation {id} not found"))
    }

    pub fn list_web_conversations(&self) -> Result<Vec<WebConversation>> {
        let conn = self.conn.lock().unwrap();
        let mut stmt = conn.prepare(
            "SELECT id, title, created_at, updated_at FROM web_conversations ORDER BY updated_at DESC, rowid DESC",
        )?;
        let rows = stmt.query_map([], |row| {
            Ok(WebConversation {
                id: row.get(0)?,
                title: row.get(1)?,
                created_at: row.get(2)?,
                updated_at: row.get(3)?,
            })
        })?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    pub fn delete_web_conversation(&self, id: &str) -> Result<()> {
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction()?;
        tx.execute(
            "DELETE FROM web_messages WHERE conversation_id = ?1",
            params![id],
        )?;
        tx.execute("DELETE FROM web_conversations WHERE id = ?1", params![id])?;
        tx.commit()?;
        Ok(())
    }

    pub fn rename_web_conversation(&self, id: &str, title: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        conn.execute(
            "UPDATE web_conversations SET title = ?1, updated_at = CURRENT_TIMESTAMP WHERE id = ?2",
            params![title, id],
        )?;
        Ok(())
    }

    pub fn touch_web_conversation(&self, id: &str) {
        let conn = self.conn.lock().unwrap();
        let _ = conn.execute(
            "UPDATE web_conversations SET updated_at = CURRENT_TIMESTAMP WHERE id = ?1",
            params![id],
        );
    }

    pub fn append_web_message(&self, conversation_id: &str, message: &Message) -> Result<()> {
        let raw = serde_json::to_string(message)?;
        {
            let conn = self.conn.lock().unwrap();
            conn.execute(
                "INSERT INTO web_messages (conversation_id, role, raw_json) VALUES (?1, ?2, ?3)",
                params![conversation_id, message.role(), raw],
            )?;
        }
        self.touch_web_conversation(conversation_id);
        Ok(())
    }

    pub fn append_web_messages_batch(
        &self,
        conversation_id: &str,
        messages: &[Message],
    ) -> Result<()> {
        if messages.is_empty() {
            return Ok(());
        }
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction()?;
        for message in messages {
            let raw = serde_json::to_string(message)?;
            tx.execute(
                "INSERT INTO web_messages (conversation_id, role, raw_json) VALUES (?1, ?2, ?3)",
                params![conversation_id, message.role(), raw],
            )?;
        }
        tx.commit()?;
        drop(conn);
        self.touch_web_conversation(conversation_id);
        Ok(())
    }

    pub fn load_web_messages(&self, conversation_id: &str) -> Vec<Message> {
        let conn = self.conn.lock().unwrap();
        let mut stmt = match conn
            .prepare("SELECT raw_json FROM web_messages WHERE conversation_id = ?1 ORDER BY id ASC")
        {
            Ok(s) => s,
            Err(_) => return Vec::new(),
        };
        let rows = match stmt.query_map(params![conversation_id], |row| row.get::<_, String>(0)) {
            Ok(r) => r,
            Err(_) => return Vec::new(),
        };
        let mut out = Vec::new();
        for raw in rows.flatten() {
            if let Ok(message) = serde_json::from_str::<Message>(&raw) {
                out.push(message);
            }
        }
        out
    }

    pub fn count_web_messages(&self, conversation_id: &str) -> usize {
        let conn = self.conn.lock().unwrap();
        conn.query_row(
            "SELECT COUNT(*) FROM web_messages WHERE conversation_id = ?1",
            params![conversation_id],
            |row| row.get::<_, i64>(0),
        )
        .unwrap_or(0) as usize
    }

    pub fn save_web_conversation(&self, conversation_id: &str, params: &[Message]) -> Result<()> {
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction()?;
        tx.execute(
            "DELETE FROM web_messages WHERE conversation_id = ?1",
            params![conversation_id],
        )?;
        for message in params {
            let raw = serde_json::to_string(message)?;
            tx.execute(
                "INSERT INTO web_messages (conversation_id, role, raw_json) VALUES (?1, ?2, ?3)",
                params![conversation_id, message.role(), raw],
            )?;
        }
        tx.commit()?;
        drop(conn);
        self.touch_web_conversation(conversation_id);
        Ok(())
    }

    pub fn clear_all_web_conversations(&self) -> Result<()> {
        let mut conn = self.conn.lock().unwrap();
        let tx = conn.transaction()?;
        tx.execute("DELETE FROM web_messages", [])?;
        tx.execute("DELETE FROM web_conversations", [])?;
        tx.commit()?;
        Ok(())
    }

    fn migrate_legacy_web_conversation(&self) {
        let count: i64 = {
            let conn = self.conn.lock().unwrap();
            conn.query_row("SELECT COUNT(*) FROM web_conversations", [], |row| {
                row.get(0)
            })
            .unwrap_or(0)
        };
        if count > 0 {
            return;
        }
        let legacy = self.load_conversation("default");
        if legacy.is_empty() {
            return;
        }
        if let Ok(conv) = self.create_web_conversation("Imported") {
            let _ = self.save_web_conversation(&conv.id, &legacy);
        }
    }

    // ------------------------------------------------------------------
    // Memories
    // ------------------------------------------------------------------

    pub fn add_memory(&self, content: &str) -> Result<MemoryRecord> {
        let content = content.trim();
        if content.is_empty() {
            return Err(anyhow!("memory content cannot be empty"));
        }
        let id = hash_content(content);
        {
            let conn = self.conn.lock().unwrap();
            conn.execute(
                "INSERT INTO memories (id, content, updated_at) VALUES (?1, ?2, CURRENT_TIMESTAMP)
                 ON CONFLICT(id) DO UPDATE SET content = excluded.content, updated_at = CURRENT_TIMESTAMP",
                params![id, content],
            )?;
        }
        Ok(MemoryRecord {
            id,
            content: content.to_string(),
            updated_at: String::new(),
        })
    }

    pub fn list_memories(&self) -> Result<Vec<MemoryRecord>> {
        let conn = self.conn.lock().unwrap();
        let mut stmt = conn.prepare(
            "SELECT id, content, updated_at FROM memories ORDER BY updated_at DESC, rowid DESC",
        )?;
        let rows = stmt.query_map([], |row| {
            Ok(MemoryRecord {
                id: row.get(0)?,
                content: row.get(1)?,
                updated_at: row.get(2)?,
            })
        })?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    pub fn update_memory(&self, id: &str, content: &str) -> Result<()> {
        let content = content.trim();
        if content.is_empty() {
            return Err(anyhow!("memory content cannot be empty"));
        }
        let conn = self.conn.lock().unwrap();
        let n = conn.execute(
            "UPDATE memories SET content = ?1, updated_at = CURRENT_TIMESTAMP WHERE id = ?2",
            params![content, id],
        )?;
        if n == 0 {
            return Err(anyhow!("memory {id} not found"));
        }
        Ok(())
    }

    pub fn delete_memory(&self, id: &str) -> Result<()> {
        let conn = self.conn.lock().unwrap();
        let n = conn.execute("DELETE FROM memories WHERE id = ?1", params![id])?;
        if n == 0 {
            return Err(anyhow!("memory {id} not found"));
        }
        Ok(())
    }
}

pub fn hash_content(content: &str) -> String {
    let mut hasher = Sha256::new();
    hasher.update(content.as_bytes());
    let digest = hasher.finalize();
    let mut out = String::with_capacity(digest.len() * 2);
    for byte in digest {
        use std::fmt::Write;
        let _ = write!(&mut out, "{byte:02x}");
    }
    out
}

pub fn new_web_id() -> String {
    Uuid::new_v4().to_string()
}

pub fn derive_title(s: &str) -> String {
    let s = s.trim();
    if s.is_empty() {
        return "New chat".into();
    }
    let chars: Vec<char> = s.chars().collect();
    if chars.len() > 40 {
        let mut title: String = chars[..40].iter().collect();
        title.push_str("...");
        title
    } else {
        s.to_string()
    }
}
