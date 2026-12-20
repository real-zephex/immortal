use std::collections::{HashMap, VecDeque};
use std::sync::{Arc, Mutex, RwLock};
use std::time::{Duration, Instant};

use anyhow::{Result, anyhow};
use serde_json::Value;
use tokio::sync::mpsc as tokio_mpsc;
use tokio_util::sync::CancellationToken;

use crate::db::{Db, derive_title, new_web_id};
use crate::models::{
    ChatRequest, ChatResponse, EntryKind, Message, SYSTEM_PROMPT, TranscriptEntry, UiEvent,
    WebConversation, orchestrator_tools, subagent_tools,
};
use crate::scheduler::{TaskFired, TaskScheduler};
use crate::tools::{ToolContext, execute_tool, format_tool_details, summarize_tool_call};

const DEFAULT_QUEUE_LIMIT: usize = 16;
const MAX_TOOL_RESULT_UI: usize = 6000;

#[derive(Debug, Clone)]
pub struct Config {
    pub base_url: String,
    pub model: String,
    pub api_key: String,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            base_url: "https://openrouter.ai/api/v1".into(),
            model: "deepseek-v4-flash".into(),
            api_key: std::env::var("IMMORTAL_API_KEY").unwrap_or_default(),
        }
    }
}

#[derive(Debug, Clone)]
pub struct TelegramTurn {
    pub chat_id: i64,
    pub channel: String,
    pub prompt: String,
    pub ephemeral: bool,
}

#[derive(Debug, Clone)]
pub enum StoreKind {
    Web(String),
    Channel(String),
}

pub struct QueuedMessage {
    pub id: String,
    pub content: String,
}

#[derive(Default)]
struct Session {
    queue: VecDeque<QueuedMessage>,
    active: bool,
    active_cancel: Option<CancellationToken>,
}

pub struct AgentRuntime {
    pub db: Db,
    pub http: reqwest::Client,
    pub local_scheduler: TaskScheduler,
    pub telegram_scheduler: TaskScheduler,
    config: RwLock<Config>,
    events: async_channel::Sender<UiEvent>,
    handle: tokio::runtime::Handle,
    sessions: Mutex<HashMap<String, Session>>,
    started_at: Instant,
    pub telegram_tx: Mutex<Option<async_channel::Sender<TelegramTurn>>>,
    pub telegram_turn_tx: Mutex<Option<tokio_mpsc::UnboundedSender<TelegramTurn>>>,
}

#[derive(Default, Clone)]
pub struct TurnObserver {
    runtime: Option<Arc<AgentRuntime>>,
    conversation_id: Option<String>,
}

impl TurnObserver {
    pub fn new(runtime: Arc<AgentRuntime>, conversation_id: impl Into<String>) -> Self {
        Self {
            runtime: Some(runtime),
            conversation_id: Some(conversation_id.into()),
        }
    }

    pub fn none() -> Self {
        Self::default()
    }

    fn emit(&self, event: UiEvent) {
        if let Some(runtime) = &self.runtime {
            runtime.emit(event);
        }
    }

    fn conv_id(&self) -> String {
        self.conversation_id.clone().unwrap_or_default()
    }

    pub fn status(&self, text: &str) {
        self.emit(UiEvent::Status {
            conversation_id: self.conv_id(),
            content: text.to_string(),
        });
    }

    pub fn intermediate(&self, text: &str) {
        self.emit(UiEvent::Intermediate {
            conversation_id: self.conv_id(),
            content: text.to_string(),
        });
    }

    pub fn tool_call(&self, id: &str, tool: &str, summary: &str, details: &str) {
        self.emit(UiEvent::ToolCall {
            conversation_id: self.conv_id(),
            id: id.to_string(),
            tool: tool.to_string(),
            summary: summary.to_string(),
            details: details.to_string(),
        });
    }

    pub fn tool_result(&self, id: &str, tool: &str, result: &str) {
        self.emit(UiEvent::ToolResult {
            conversation_id: self.conv_id(),
            id: id.to_string(),
            tool: tool.to_string(),
            content: truncate_chars(result, MAX_TOOL_RESULT_UI),
        });
    }

    pub fn assistant(&self, text: &str) {
        self.emit(UiEvent::Assistant {
            conversation_id: self.conv_id(),
            content: text.to_string(),
        });
    }

    pub fn error(&self, text: &str) {
        self.emit(UiEvent::Error {
            conversation_id: self.conv_id(),
            content: text.to_string(),
        });
    }

    pub fn cancelled(&self) {
        self.emit(UiEvent::Status {
            conversation_id: self.conv_id(),
            content: "Run cancelled.".into(),
        });
    }
}

#[derive(Debug, Clone)]
pub struct TurnResult {
    pub response: String,
    pub cancelled: bool,
    pub error: Option<String>,
    pub new_messages: Vec<Message>,
}

impl AgentRuntime {
    pub fn new(
        db: Db,
        config: Config,
        events: async_channel::Sender<UiEvent>,
        handle: tokio::runtime::Handle,
    ) -> Arc<Self> {
        let http = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(30))
            .timeout(Duration::from_secs(180))
            .build()
            .unwrap_or_else(|_| reqwest::Client::new());
        Arc::new(Self {
            db,
            http,
            local_scheduler: TaskScheduler::new(),
            telegram_scheduler: TaskScheduler::new(),
            config: RwLock::new(config),
            events,
            handle,
            sessions: Mutex::new(HashMap::new()),
            started_at: Instant::now(),
            telegram_tx: Mutex::new(None),
            telegram_turn_tx: Mutex::new(None),
        })
    }

    pub fn emit(&self, event: UiEvent) {
        let _ = self.events.try_send(event);
    }

    pub fn tokio_handle(&self) -> &tokio::runtime::Handle {
        &self.handle
    }

    pub fn block_on<F: std::future::Future>(&self, future: F) -> F::Output {
        self.handle.block_on(future)
    }

    pub fn spawn<F>(&self, future: F) -> tokio::task::JoinHandle<F::Output>
    where
        F: std::future::Future + Send + 'static,
        F::Output: Send + 'static,
    {
        self.handle.spawn(future)
    }

    pub fn config_snapshot(&self) -> Config {
        self.config.read().unwrap().clone()
    }

    pub fn set_config(&self, config: Config) {
        let model = config.model.clone();
        *self.config.write().unwrap() = config;
        self.emit(UiEvent::ModelChanged { model });
    }

    pub fn set_model(&self, model: &str) {
        let mut cfg = self.config.write().unwrap();
        cfg.model = model.to_string();
        drop(cfg);
        self.emit(UiEvent::ModelChanged {
            model: model.to_string(),
        });
    }

    pub fn uptime_seconds(&self) -> u64 {
        self.started_at.elapsed().as_secs()
    }

    // ------------------------------------------------------------------
    // Conversation queue / workers
    // ------------------------------------------------------------------

    pub fn enqueue(
        self: &Arc<Self>,
        conversation_id: &str,
        content: &str,
    ) -> Result<String, String> {
        if conversation_id.trim().is_empty() || content.trim().is_empty() {
            return Err("conversation_id and content required".into());
        }
        if self.db.get_web_conversation(conversation_id).is_err() {
            return Err("conversation not found".into());
        }
        let message_id = new_web_id();
        let spawn_worker;
        let was_active;
        let depth;
        {
            let mut sessions = self.sessions.lock().unwrap();
            let session = sessions.entry(conversation_id.to_string()).or_default();
            if session.queue.len() >= DEFAULT_QUEUE_LIMIT {
                return Err("Queue is full — wait for the current run or stop it.".into());
            }
            was_active = session.active;
            session.queue.push_back(QueuedMessage {
                id: message_id.clone(),
                content: content.to_string(),
            });
            spawn_worker = !session.active;
            if spawn_worker {
                session.active = true;
            }
            depth = session.queue.len();
        }

        if was_active {
            self.emit(UiEvent::RunState {
                conversation_id: conversation_id.to_string(),
                running: true,
                queue_depth: depth,
            });
        }
        self.emit(UiEvent::User {
            conversation_id: conversation_id.to_string(),
            id: message_id.clone(),
            content: content.to_string(),
        });

        if spawn_worker {
            let runtime = Arc::clone(self);
            let conv_id = conversation_id.to_string();
            self.handle.spawn(async move {
                runtime.worker(conv_id).await;
            });
        }
        Ok(message_id)
    }

    async fn worker(self: Arc<Self>, conversation_id: String) {
        loop {
            let (message, token, depth) = {
                let mut sessions = self.sessions.lock().unwrap();
                let Some(session) = sessions.get_mut(&conversation_id) else {
                    return;
                };
                let Some(message) = session.queue.pop_front() else {
                    session.active = false;
                    session.active_cancel = None;
                    sessions.remove(&conversation_id);
                    drop(sessions);
                    self.emit(UiEvent::RunState {
                        conversation_id: conversation_id.clone(),
                        running: false,
                        queue_depth: 0,
                    });
                    return;
                };
                let token = CancellationToken::new();
                session.active = true;
                session.active_cancel = Some(token.clone());
                (message, token, session.queue.len())
            };

            self.emit(UiEvent::RunState {
                conversation_id: conversation_id.clone(),
                running: true,
                queue_depth: depth,
            });

            let observer = TurnObserver::new(Arc::clone(&self), conversation_id.clone());
            let ephemeral = message.content.starts_with("⏰ ");
            let result = self
                .run_turn(
                    &conversation_id,
                    &message.content,
                    ephemeral,
                    StoreKind::Web(conversation_id.clone()),
                    orchestrator_tools(),
                    None,
                    &token,
                    &observer,
                )
                .await;
            if result.cancelled {
                observer.cancelled();
            }

            let mut sessions = self.sessions.lock().unwrap();
            if let Some(session) = sessions.get_mut(&conversation_id) {
                session.active_cancel = None;
            }
        }
    }

    pub fn cancel_conversation(&self, conversation_id: &str) -> Vec<String> {
        let mut sessions = self.sessions.lock().unwrap();
        let Some(session) = sessions.get_mut(conversation_id) else {
            return Vec::new();
        };
        let mut dropped = Vec::new();
        while let Some(msg) = session.queue.pop_front() {
            if !msg.id.is_empty() {
                dropped.push(msg.id);
            }
        }
        let cancel = session.active_cancel.clone();
        drop(sessions);
        if !dropped.is_empty() {
            self.emit(UiEvent::QueueCleared {
                conversation_id: conversation_id.to_string(),
                ids: dropped.clone(),
            });
        }
        if let Some(token) = cancel {
            token.cancel();
        }
        dropped
    }

    pub fn state(&self, conversation_id: &str) -> (bool, usize) {
        let sessions = self.sessions.lock().unwrap();
        sessions
            .get(conversation_id)
            .map(|s| (s.active || !s.queue.is_empty(), s.queue.len()))
            .unwrap_or((false, 0))
    }

    pub fn is_running(&self, conversation_id: &str) -> bool {
        self.state(conversation_id).0
    }

    pub fn running_count(&self) -> usize {
        let sessions = self.sessions.lock().unwrap();
        sessions.values().filter(|s| s.active).count()
    }

    pub fn queued_count(&self) -> usize {
        let sessions = self.sessions.lock().unwrap();
        sessions.values().map(|s| s.queue.len()).sum()
    }

    async fn wait_idle(&self, conversation_id: &str, timeout: Duration) -> bool {
        let start = Instant::now();
        loop {
            if !self.is_running(conversation_id) {
                return true;
            }
            if start.elapsed() >= timeout {
                return false;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
    }

    // ------------------------------------------------------------------
    // Conversation CRUD
    // ------------------------------------------------------------------

    pub async fn create_conversation(&self, title: &str) -> Result<WebConversation> {
        let conv = self.db.create_web_conversation(title)?;
        self.emit(UiEvent::ConversationCreated {
            id: conv.id.clone(),
            title: conv.title.clone(),
        });
        self.emit(UiEvent::ConversationsChanged);
        Ok(conv)
    }

    pub fn rename_conversation(&self, id: &str, title: &str) -> Result<()> {
        let title = title.trim();
        if title.is_empty() {
            return Err(anyhow!("title cannot be empty"));
        }
        self.db.rename_web_conversation(id, title)?;
        self.emit(UiEvent::ConversationUpdated {
            id: id.to_string(),
            title: title.to_string(),
        });
        self.emit(UiEvent::ConversationsChanged);
        Ok(())
    }

    pub async fn delete_conversation(self: &Arc<Self>, id: &str) -> Result<()> {
        self.cancel_conversation(id);
        self.wait_idle(id, Duration::from_secs(5)).await;
        self.db.delete_web_conversation(id)?;
        self.emit(UiEvent::ConversationDeleted { id: id.to_string() });
        let remaining = self.db.list_web_conversations()?;
        if remaining.is_empty() {
            let conv = self.db.create_web_conversation("New chat")?;
            self.emit(UiEvent::ConversationCreated {
                id: conv.id,
                title: conv.title,
            });
        }
        self.emit(UiEvent::ConversationsChanged);
        Ok(())
    }

    pub async fn clear_conversation(&self, id: &str) -> Result<()> {
        if self.is_running(id) {
            return Err(anyhow!("Stop the current run before clearing this chat."));
        }
        self.db.save_web_conversation(id, &[])?;
        self.emit(UiEvent::ConversationCleared { id: id.to_string() });
        self.emit(UiEvent::ConversationsChanged);
        Ok(())
    }

    pub async fn clear_all_conversations(self: &Arc<Self>) -> Result<()> {
        let convs = self.db.list_web_conversations()?;
        for c in &convs {
            self.cancel_conversation(&c.id);
        }
        for c in &convs {
            self.wait_idle(&c.id, Duration::from_secs(5)).await;
        }
        self.db.clear_all_web_conversations()?;
        let conv = self.db.create_web_conversation("New chat")?;
        self.emit(UiEvent::ConversationCreated {
            id: conv.id,
            title: conv.title,
        });
        self.emit(UiEvent::ConversationsChanged);
        Ok(())
    }

    // ------------------------------------------------------------------
    // Transcript loading for UI
    // ------------------------------------------------------------------

    pub fn load_transcript(&self, conversation_id: &str) -> Vec<TranscriptEntry> {
        let messages = self.db.load_web_messages(conversation_id);
        let mut entries = Vec::new();
        let mut tool_names: HashMap<String, String> = HashMap::new();
        for message in messages {
            match message.role() {
                "user" => {
                    let content = message.text();
                    if !content.is_empty() {
                        entries.push(TranscriptEntry::simple(EntryKind::User, content));
                    }
                }
                "assistant" => {
                    let content = message.text();
                    if !content.is_empty() {
                        entries.push(TranscriptEntry::simple(EntryKind::Assistant, content));
                    }
                    if let Some(calls) = &message.tool_calls {
                        for call in calls {
                            tool_names.insert(call.id.clone(), call.function.name.clone());
                            let args: Value = serde_json::from_str(&call.function.arguments)
                                .unwrap_or(Value::Object(Default::default()));
                            let obj = args.as_object().cloned().unwrap_or_default();
                            let summary = summarize_tool_call(&call.function.name, &obj);
                            let details = format_tool_details(&call.function.name, &obj);
                            entries.push(TranscriptEntry::tool_call(
                                call.id.clone(),
                                call.function.name.clone(),
                                summary,
                                details,
                            ));
                        }
                    }
                }
                "tool" => {
                    let call_id = message.tool_call_id.clone().unwrap_or_default();
                    let tool = tool_names
                        .get(&call_id)
                        .cloned()
                        .unwrap_or_else(|| "tool".to_string());
                    entries.push(TranscriptEntry::tool_result(
                        call_id,
                        tool,
                        truncate_chars(message.text(), MAX_TOOL_RESULT_UI),
                    ));
                }
                _ => {}
            }
        }
        entries
    }

    // ------------------------------------------------------------------
    // Agent turn + model loop
    // ------------------------------------------------------------------

    pub async fn run_turn(
        self: &Arc<Self>,
        conversation_id: &str,
        prompt: &str,
        ephemeral: bool,
        store: StoreKind,
        tools: Vec<Value>,
        chat_id: Option<i64>,
        cancel: &CancellationToken,
        observer: &TurnObserver,
    ) -> TurnResult {
        let mut result = TurnResult {
            response: String::new(),
            cancelled: false,
            error: None,
            new_messages: Vec::new(),
        };
        if prompt.trim().is_empty() {
            let msg = "prompt is empty".to_string();
            observer.error(&msg);
            result.error = Some(msg);
            return result;
        }
        if cancel.is_cancelled() {
            result.cancelled = true;
            result.error = Some("cancelled".into());
            observer.cancelled();
            return result;
        }

        let mut params = match &store {
            StoreKind::Web(id) => self.db.load_web_messages(id),
            StoreKind::Channel(channel) => self.db.load_conversation(channel),
        };

        if params.is_empty() {
            let sys = Message::system(SYSTEM_PROMPT);
            if let StoreKind::Web(id) = &store {
                let _ = self.db.append_web_message(id, &sys);
            }
            params.push(sys);
        }

        let mut run_params = params.clone();
        if ephemeral {
            run_params.push(Message::user(prompt));
        } else {
            match &store {
                StoreKind::Web(id) => {
                    if let Err(e) = self.save_web_user_message(id, prompt) {
                        result.error = Some(format!("failed to save user message: {e}"));
                        observer.error(result.error.as_deref().unwrap_or(""));
                        return result;
                    }
                }
                StoreKind::Channel(_) => {}
            }
            run_params.push(Message::user(prompt));
        }
        let original_len = run_params.len();

        let ctx = ToolContext::new(Arc::clone(self), conversation_id.to_string(), chat_id);
        let loop_result = self
            .run_model_loop(&ctx, &mut run_params, &tools, observer, cancel)
            .await;

        if cancel.is_cancelled() {
            result.cancelled = true;
            result.error = Some("cancelled".into());
            observer.cancelled();
            return result;
        }

        match loop_result {
            Ok(response) => {
                result.response = response;
                if run_params.len() > original_len {
                    result.new_messages = run_params[original_len..].to_vec();
                }
            }
            Err(e) => {
                result.error = Some(e.to_string());
                return result;
            }
        }

        if !ephemeral && (!result.response.is_empty() || !result.new_messages.is_empty()) {
            let save_result = match &store {
                StoreKind::Web(id) => self
                    .db
                    .append_web_messages_batch(id, &result.new_messages)
                    .map(|_| ()),
                StoreKind::Channel(channel) => self.db.save_conversation(channel, &run_params),
            };
            if let Err(e) = save_result {
                result.error = Some(format!("failed to save turn: {e}"));
            }
        }

        if !result.response.is_empty() {
            observer.assistant(&result.response);
        } else if ephemeral {
            // Ephemeral runs with no text still finish normally.
        }

        result
    }

    fn save_web_user_message(&self, conversation_id: &str, prompt: &str) -> Result<()> {
        let user_msg = Message::user(prompt);
        self.db.append_web_message(conversation_id, &user_msg)?;
        if self.db.count_web_messages(conversation_id) <= 2 {
            let title = derive_title(prompt);
            if self
                .db
                .rename_web_conversation(conversation_id, &title)
                .is_ok()
            {
                self.emit(UiEvent::ConversationUpdated {
                    id: conversation_id.to_string(),
                    title,
                });
                self.emit(UiEvent::ConversationsChanged);
            }
        } else {
            self.db.touch_web_conversation(conversation_id);
            self.emit(UiEvent::ConversationsChanged);
        }
        Ok(())
    }

    pub async fn run_model_loop(
        &self,
        ctx: &ToolContext,
        messages: &mut Vec<Message>,
        tools: &[Value],
        observer: &TurnObserver,
        cancel: &CancellationToken,
    ) -> Result<String> {
        loop {
            if cancel.is_cancelled() {
                return Err(anyhow!("cancelled"));
            }
            let cfg = self.config_snapshot();
            if cfg.api_key.trim().is_empty() {
                let msg = "IMMORTAL_API_KEY environment variable not set. Set it in Settings or restart the app with IMMORTAL_API_KEY.".to_string();
                observer.error(&msg);
                return Err(anyhow!(msg));
            }
            let base = cfg.base_url.trim_end_matches('/');
            let endpoint = if base.ends_with("/chat/completions") {
                base.to_string()
            } else {
                format!("{base}/chat/completions")
            };
            let body = ChatRequest {
                model: cfg.model.clone(),
                messages: messages.clone(),
                tools: Some(tools.to_vec()),
                parallel_tool_calls: Some(true),
                reasoning_effort: Some("medium".into()),
            };

            let request = self
                .http
                .post(&endpoint)
                .bearer_auth(&cfg.api_key)
                .json(&body);
            let response = tokio::select! {
                _ = cancel.cancelled() => return Err(anyhow!("cancelled")),
                r = request.send() => match r {
                    Ok(resp) => resp,
                    Err(e) => {
                        let err = format!("LLM request failed: {e}");
                        observer.error(&err);
                        return Err(anyhow!(err));
                    }
                },
            };
            let status = response.status();
            if !status.is_success() {
                let text = tokio::select! {
                    _ = cancel.cancelled() => return Err(anyhow!("cancelled")),
                    t = response.text() => t.unwrap_or_default(),
                };
                let message = serde_json::from_str::<ChatResponse>(&text)
                    .ok()
                    .and_then(|r| r.error)
                    .map(|e| e.message)
                    .filter(|m| !m.is_empty())
                    .unwrap_or_else(|| truncate_chars(&text, 1000));
                let err = format!("LLM request failed ({}): {}", status.as_u16(), message);
                observer.error(&err);
                return Err(anyhow!(err));
            }
            let text = tokio::select! {
                _ = cancel.cancelled() => return Err(anyhow!("cancelled")),
                t = response.text() => match t {
                    Ok(text) => text,
                    Err(e) => {
                        let err = format!("failed to read response: {e}");
                        observer.error(&err);
                        return Err(anyhow!(err));
                    }
                },
            };
            let parsed: ChatResponse = match serde_json::from_str(&text) {
                Ok(parsed) => parsed,
                Err(e) => {
                    let err = format!("invalid response JSON: {e}: {}", truncate_chars(&text, 500));
                    observer.error(&err);
                    return Err(anyhow!(err));
                }
            };
            if let Some(err) = parsed.error {
                observer.error(&err.message);
                return Err(anyhow!(err.message));
            }
            let Some(choice) = parsed.choices.into_iter().next() else {
                let msg = "model returned no choices".to_string();
                observer.error(&msg);
                return Err(anyhow!(msg));
            };

            let response_message = choice.message;
            let content = response_message.content.clone().unwrap_or_default();
            let tool_calls = response_message
                .tool_calls
                .clone()
                .filter(|v| !v.is_empty());
            let assistant_msg = Message::assistant(Some(content.clone()), tool_calls.clone());
            messages.push(assistant_msg);

            let Some(tool_calls) = tool_calls else {
                return Ok(content);
            };

            if !content.is_empty() {
                observer.intermediate(&content);
            }

            for call in tool_calls {
                if cancel.is_cancelled() {
                    return Err(anyhow!("cancelled"));
                }
                let args_value: Value = match serde_json::from_str(&call.function.arguments) {
                    Ok(v) => v,
                    Err(e) => {
                        let err_text = format!("parsing arguments: {e}");
                        observer.error(&err_text);
                        let tool_result = format!("Error parsing arguments: {e}");
                        observer.tool_result(&call.id, &call.function.name, &tool_result);
                        messages.push(Message::tool(tool_result, call.id.clone()));
                        continue;
                    }
                };
                let args = args_value.as_object().cloned().unwrap_or_default();
                let summary = summarize_tool_call(&call.function.name, &args);
                let details = format_tool_details(&call.function.name, &args);
                observer.status(&format!("⚡ {summary}"));
                observer.tool_call(&call.id, &call.function.name, &summary, &details);

                let tool_result =
                    match execute_tool(ctx, &call.function.name, &args_value, cancel).await {
                        Ok(r) => r,
                        Err(e) => e.to_string(),
                    };
                if cancel.is_cancelled() {
                    let cancelled_result = if tool_result.trim().is_empty() {
                        "Tool cancelled.".to_string()
                    } else {
                        format!(
                            "{}\nTool cancelled.",
                            truncate_chars(&tool_result, MAX_TOOL_RESULT_UI)
                        )
                    };
                    observer.tool_result(&call.id, &call.function.name, &cancelled_result);
                    return Err(anyhow!("cancelled"));
                }
                observer.tool_result(&call.id, &call.function.name, &tool_result);
                messages.push(Message::tool(tool_result, call.id.clone()));
            }
        }
    }

    pub async fn run_subagent(
        self: Arc<Self>,
        id: i64,
        task: String,
        cancel: CancellationToken,
    ) -> Result<String> {
        let ctx = ToolContext::new(Arc::clone(&self), "__subagent__", None);
        let mut messages = vec![
            Message::system(crate::models::SUBAGENT_SYSTEM_PROMPT),
            Message::user(task),
        ];
        let tools = subagent_tools();
        let observer = TurnObserver::none();
        let output = tokio::select! {
            _ = cancel.cancelled() => return Err(anyhow!("cancelled")),
            result = self.run_model_loop(&ctx, &mut messages, &tools, &observer, &cancel) => result?,
        };
        let _ = id;
        Ok(output)
    }

    // ------------------------------------------------------------------
    // Scheduled task callbacks
    // ------------------------------------------------------------------

    pub fn fire_local_task(self: &Arc<Self>, fired: TaskFired) {
        let runtime = Arc::clone(self);
        self.handle.spawn(async move {
            let conv_id = if fired.conversation_id.trim().is_empty()
                || fired.conversation_id == "__subagent__"
            {
                runtime
                    .db
                    .list_web_conversations()
                    .ok()
                    .and_then(|v| v.first().map(|c| c.id.clone()))
                    .unwrap_or_default()
            } else {
                fired.conversation_id.clone()
            };
            if conv_id.is_empty() {
                runtime.emit(UiEvent::ConversationsChanged);
                return;
            }
            let prompt = format!("⏰ {}", fired.task);
            let _ = runtime.enqueue(&conv_id, &prompt);
            runtime.emit(UiEvent::TasksChanged);
        });
    }

    pub fn fire_telegram_task(&self, fired: TaskFired) {
        let Some(chat_id) = fired.chat_id else { return };
        if let Some(tx) = self.telegram_turn_tx.lock().unwrap().as_ref() {
            let _ = tx.send(TelegramTurn {
                chat_id,
                channel: fired.key,
                prompt: fired.task,
                ephemeral: true,
            });
        }
    }

    // ------------------------------------------------------------------
    // Telegram helpers
    // ------------------------------------------------------------------

    pub fn set_telegram_sender(&self, tx: tokio_mpsc::UnboundedSender<TelegramTurn>) {
        *self.telegram_turn_tx.lock().unwrap() = Some(tx);
    }

    pub async fn send_telegram_message(&self, chat_id: i64, text: &str) -> Result<()> {
        let token = std::env::var("TELEGRAM_BOT_TOKEN")
            .map_err(|_| anyhow!("TELEGRAM_BOT_TOKEN not set in environment"))?;
        for chunk in split_telegram_message(text, 4000) {
            let url = format!("https://api.telegram.org/bot{token}/sendMessage");
            let resp = self
                .http
                .post(url)
                .form(&[
                    ("chat_id", chat_id.to_string()),
                    ("text", chunk.to_string()),
                ])
                .send()
                .await
                .context_telegram()?;
            if !resp.status().is_success() {
                let status = resp.status();
                let body = resp.text().await.unwrap_or_default();
                return Err(anyhow!("Telegram sendMessage failed {status}: {body}"));
            }
        }
        Ok(())
    }
}

trait ContextTelegram<T> {
    fn context_telegram(self) -> Result<T>;
}

impl<T, E: std::fmt::Display> ContextTelegram<T> for std::result::Result<T, E> {
    fn context_telegram(self) -> Result<T> {
        self.map_err(|e| anyhow!("Telegram request failed: {e}"))
    }
}

pub fn split_telegram_message(text: &str, max_len: usize) -> Vec<String> {
    if max_len == 0 {
        return vec![text.to_string()];
    }
    let chars: Vec<char> = text.chars().collect();
    if chars.len() <= max_len {
        return vec![text.to_string()];
    }
    let mut out = Vec::new();
    let mut start = 0;
    while start < chars.len() {
        let end = (start + max_len).min(chars.len());
        out.push(chars[start..end].iter().collect());
        start = end;
    }
    out
}

pub fn truncate_chars(s: &str, max: usize) -> String {
    if s.chars().count() <= max {
        s.to_string()
    } else {
        let mut out: String = s.chars().take(max).collect();
        out.push_str("...");
        out
    }
}
