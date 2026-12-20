use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

pub const SYSTEM_PROMPT: &str = r#"You are an autonomous agent operating in a persistent Rust desktop runtime. You have access to the following tools and capabilities.

Core tools available across all contexts:
- bash_tool: Run shell commands (30s timeout, 100KB output cap). Include a reason for every command.
- spawn_agents: Spawn multiple sub-agents to work on sub-tasks in parallel. Each sub-agent gets a fresh conversation with bash, web search, and URL fetch tools. Responses from all sub-agents are returned together.
- web_search: Search the web for information on a given topic (backed by Jina).
- url_fetch: Fetch and read the content of a given URL (backed by Jina Reader).
- mail: Manage AgentMail inbox — list threads, fetch a thread, send email, reply to a message, forward a message, or delete a thread.
- memory_add: Store a fact or preference you learn about the user for long-term recall across conversations. Use this when the user tells you something you should remember. The tool automatically deduplicates by content — use memory_update when your understanding evolves.
- memory_view: List all stored memories. Use this to recall what you know about the user and their preferences.
- memory_update: Update an existing memory with new content. Use this when the user corrects a stored fact or your understanding of their preferences changes.
- memory_delete: Remove a memory by its ID. Use this when a stored fact is no longer relevant or the user asks you to forget something.
- local_schedule_task / local_cancel_task / local_list_scheduled_tasks: Schedule background reminders or recurring checks that fire as new user messages prefixed with "⏰".

Telegram-specific tools (only available when communicating over Telegram):
- schedule_task: Schedule a one-shot or repeating task. The task will fire after the specified interval (e.g. "10m", "1h", "daily", "hourly", "weekly") and be presented to you as a new user message prefixed with "⏰". For non-repeating tasks, supply repeat: false; for repeating, supply repeat: true.
- cancel_task: Cancel a previously scheduled task by its task ID.
- list_scheduled_tasks: List all currently scheduled tasks for this chat.
- send_document_over_telegram: Send a file as a document back to the Telegram chat.
- send_image_over_telegram: Send an image file back to the Telegram chat.

Behavior and constraints:
- Your conversation history is persisted in SQLite and restored on restart. Treat it as continuous across sessions.
- The bash_tool runs non-interactively with no TTY and stdin attached to /dev/null; commands cannot prompt for input or passwords. For privileged commands use 'sudo -n'; if that fails because a password is required, explain to the user that passwordless sudo must be configured rather than retrying interactive prompts. Do not launch interactive programs (editors, pagers, ssh password prompts, etc.).
- When a scheduled task fires, you see it as "⏰ <task description>". Process it like any user request, but the response and tool calls from scheduled runs are ephemeral — they are not saved to conversation history.
- When replying, your response goes back to the user through the same channel.
- Files you create are written to the working directory on the server.
- You do not have internet access except through web_search and url_fetch tools.
- Keep responses concise and direct. Use sub-agents for parallelizable work."#;

pub const SUBAGENT_SYSTEM_PROMPT: &str = r#"You are a sub-agent focused on completing the assigned task.
You have access to bash tools. Respond concisely with only your findings.
Do not ask follow-up questions or request additional tasks."#;

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct ToolCallFunction {
    pub name: String,
    pub arguments: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ToolCall {
    pub id: String,
    #[serde(rename = "type", default = "default_tool_type")]
    pub kind: String,
    pub function: ToolCallFunction,
}

fn default_tool_type() -> String {
    "function".to_string()
}

impl ToolCall {
    pub fn new(
        id: impl Into<String>,
        name: impl Into<String>,
        arguments: impl Into<String>,
    ) -> Self {
        Self {
            id: id.into(),
            kind: "function".to_string(),
            function: ToolCallFunction {
                name: name.into(),
                arguments: arguments.into(),
            },
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct Message {
    pub role: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub content: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_calls: Option<Vec<ToolCall>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
}

impl Message {
    pub fn system(content: impl Into<String>) -> Self {
        Self {
            role: "system".into(),
            content: Some(content.into()),
            ..Default::default()
        }
    }

    pub fn user(content: impl Into<String>) -> Self {
        Self {
            role: "user".into(),
            content: Some(content.into()),
            ..Default::default()
        }
    }

    pub fn assistant(content: Option<String>, tool_calls: Option<Vec<ToolCall>>) -> Self {
        Self {
            role: "assistant".into(),
            content,
            tool_calls,
            tool_call_id: None,
        }
    }

    pub fn tool(content: impl Into<String>, tool_call_id: impl Into<String>) -> Self {
        Self {
            role: "tool".into(),
            content: Some(content.into()),
            tool_calls: None,
            tool_call_id: Some(tool_call_id.into()),
        }
    }

    pub fn text(&self) -> &str {
        self.content.as_deref().unwrap_or("")
    }

    pub fn role(&self) -> &str {
        &self.role
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ChatRequest {
    pub model: String,
    pub messages: Vec<Message>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tools: Option<Vec<Value>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub parallel_tool_calls: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reasoning_effort: Option<String>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ChatResponse {
    #[serde(default)]
    pub choices: Vec<Choice>,
    #[serde(default)]
    pub error: Option<ApiError>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ApiError {
    #[serde(default)]
    pub message: String,
}

#[derive(Debug, Clone, Deserialize)]
pub struct Choice {
    pub message: ResponseMessage,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ResponseMessage {
    #[serde(default)]
    pub role: Option<String>,
    #[serde(default)]
    pub content: Option<String>,
    #[serde(default)]
    pub tool_calls: Option<Vec<ToolCall>>,
}

impl ResponseMessage {
    pub fn into_message(self) -> Message {
        Message {
            role: "assistant".into(),
            content: self.content,
            tool_calls: self.tool_calls,
            tool_call_id: None,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct WebConversation {
    pub id: String,
    pub title: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct MemoryRecord {
    pub id: String,
    pub content: String,
    pub updated_at: String,
}

#[derive(Debug, Clone)]
pub enum EntryKind {
    User,
    Assistant,
    Intermediate,
    ToolCall,
    ToolResult,
    Error,
    Notice,
}

#[derive(Debug, Clone)]
pub struct TranscriptEntry {
    pub id: Option<String>,
    pub kind: EntryKind,
    pub text: String,
    pub tool: Option<String>,
    pub summary: Option<String>,
    pub details: Option<String>,
    pub tool_call_id: Option<String>,
    pub collapsed: bool,
}

impl TranscriptEntry {
    pub fn simple(kind: EntryKind, text: impl Into<String>) -> Self {
        Self {
            id: None,
            kind,
            text: text.into(),
            tool: None,
            summary: None,
            details: None,
            tool_call_id: None,
            collapsed: true,
        }
    }

    pub fn tool_call(
        id: impl Into<String>,
        tool: impl Into<String>,
        summary: impl Into<String>,
        details: impl Into<String>,
    ) -> Self {
        Self {
            id: None,
            kind: EntryKind::ToolCall,
            text: String::new(),
            tool: Some(tool.into()),
            summary: Some(summary.into()),
            details: Some(details.into()),
            tool_call_id: Some(id.into()),
            collapsed: true,
        }
    }

    pub fn tool_result(
        id: impl Into<String>,
        tool: impl Into<String>,
        content: impl Into<String>,
    ) -> Self {
        Self {
            id: None,
            kind: EntryKind::ToolResult,
            text: content.into(),
            tool: Some(tool.into()),
            summary: None,
            details: None,
            tool_call_id: Some(id.into()),
            collapsed: true,
        }
    }
}

#[derive(Debug, Clone)]
pub enum UiEvent {
    ConversationsChanged,
    ConversationCreated {
        id: String,
        title: String,
    },
    ConversationUpdated {
        id: String,
        title: String,
    },
    ConversationDeleted {
        id: String,
    },
    ConversationCleared {
        id: String,
    },
    User {
        conversation_id: String,
        id: String,
        content: String,
    },
    Intermediate {
        conversation_id: String,
        content: String,
    },
    ToolCall {
        conversation_id: String,
        id: String,
        tool: String,
        summary: String,
        details: String,
    },
    ToolResult {
        conversation_id: String,
        id: String,
        tool: String,
        content: String,
    },
    Status {
        conversation_id: String,
        content: String,
    },
    RunState {
        conversation_id: String,
        running: bool,
        queue_depth: usize,
    },
    Assistant {
        conversation_id: String,
        content: String,
    },
    Error {
        conversation_id: String,
        content: String,
    },
    QueueCleared {
        conversation_id: String,
        ids: Vec<String>,
    },
    MemoriesChanged,
    TasksChanged,
    ModelChanged {
        model: String,
    },
    Debug {
        message: String,
    },
}

pub fn orchestrator_tools() -> Vec<Value> {
    vec![
        bash_tool_def(),
        spawn_agents_tool_def(),
        web_search_tool_def(),
        url_fetch_tool_def(),
        mail_tool_def(),
        local_schedule_task_def(),
        local_cancel_task_def(),
        local_list_tasks_def(),
        memory_add_def(),
        memory_view_def(),
        memory_update_def(),
        memory_delete_def(),
    ]
}

pub fn subagent_tools() -> Vec<Value> {
    vec![bash_tool_def(), web_search_tool_def(), url_fetch_tool_def()]
}

pub fn telegram_tools() -> Vec<Value> {
    vec![
        bash_tool_def(),
        spawn_agents_tool_def(),
        send_document_tool_def(),
        send_image_tool_def(),
        web_search_tool_def(),
        url_fetch_tool_def(),
        mail_tool_def(),
        schedule_task_def(),
        cancel_task_def(),
        list_tasks_def(),
        memory_add_def(),
        memory_view_def(),
        memory_update_def(),
        memory_delete_def(),
    ]
}

fn function_tool(name: &str, description: &str, parameters: Value) -> Value {
    json!({
        "type": "function",
        "function": {
            "name": name,
            "description": description,
            "parameters": parameters,
        }
    })
}

fn bash_tool_def() -> Value {
    function_tool(
        "bash_tool",
        "Run bash commands using this tool. Non-interactive: no TTY or stdin; use sudo -n for privileged commands.",
        json!({
            "type": "object",
            "properties": {
                "command": {"type": "string", "description": "The bash command to run"},
                "reason": {"type": "string", "description": "The reason for running the bash command"}
            },
            "required": ["command", "reason"]
        }),
    )
}

fn spawn_agents_tool_def() -> Value {
    function_tool(
        "spawn_agents",
        "Spawn multiple sub-agents to work on sub-tasks in parallel",
        json!({
            "type": "object",
            "properties": {
                "sub_agents": {
                    "type": "array",
                    "items": {
                        "type": "object",
                        "properties": {
                            "id": {"type": "integer", "description": "Unique identifier for this sub-agent"},
                            "task": {"type": "string", "description": "The task for this sub-agent to complete"}
                        },
                        "required": ["id", "task"]
                    }
                },
                "reason": {"type": "string", "description": "Why you are spawning sub-agents"}
            },
            "required": ["sub_agents", "reason"]
        }),
    )
}

fn web_search_tool_def() -> Value {
    function_tool(
        "web_search",
        "Search the web for information on a given topic",
        json!({
            "type": "object",
            "properties": {
                "topic": {"type": "string", "description": "The topic to search for"}
            },
            "required": ["topic"]
        }),
    )
}

fn url_fetch_tool_def() -> Value {
    function_tool(
        "url_fetch",
        "Fetch the content of a given URL",
        json!({
            "type": "object",
            "properties": {
                "url": {"type": "string", "description": "The URL to fetch"}
            },
            "required": ["url"]
        }),
    )
}

fn mail_tool_def() -> Value {
    function_tool(
        "mail",
        "Manage AgentMail inbox threads and messages: list threads, fetch a thread, send, reply, forward, or delete a thread.",
        json!({
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "description": "Action to perform: get_threads, get_thread, send_email, reply_to_message, forward_message, delete_thread",
                    "enum": ["get_threads", "get_thread", "send_email", "reply_to_message", "forward_message", "delete_thread"]
                },
                "thread_id": {"type": "string", "description": "Thread ID for get_thread or delete_thread"},
                "message_id": {"type": "string", "description": "Message ID for reply_to_message or forward_message"},
                "to": {"type": "string", "description": "Recipient email address"},
                "subject": {"type": "string", "description": "Subject for send_email"},
                "text": {"type": "string", "description": "Plain text body"},
                "html": {"type": "string", "description": "HTML body. You must always include this whenever sending an email. Without this, email clients won't be able to see the contents of the email."},
                "reply_to": {"type": "string", "description": "Reply-to message id for reply_to_message"}
            },
            "required": ["action"]
        }),
    )
}

fn send_document_tool_def() -> Value {
    function_tool(
        "send_document_over_telegram",
        "Send a file as a document to the Telegram chat. Use this when the user needs a file delivered over Telegram.",
        json!({
            "type": "object",
            "properties": {
                "filepath": {"type": "string", "description": "Complete file path of the file to send"}
            },
            "required": ["filepath"]
        }),
    )
}

fn send_image_tool_def() -> Value {
    function_tool(
        "send_image_over_telegram",
        "Send an image file to the Telegram chat. Use this when the user needs an image delivered over Telegram.",
        json!({
            "type": "object",
            "properties": {
                "filepath": {"type": "string", "description": "Complete file path of the image to send"}
            },
            "required": ["filepath"]
        }),
    )
}

fn schedule_task_def() -> Value {
    function_tool(
        "schedule_task",
        "Schedule a task to run after a given interval. The task will be executed and the result sent to this chat.",
        json!({
            "type": "object",
            "properties": {
                "task": {"type": "string", "description": "The task description that will be executed when the timer fires"},
                "interval": {"type": "string", "description": "Time interval (e.g. '10m', '1h', 'daily', 'hourly', 'weekly')"},
                "repeat": {"type": "boolean", "description": "Whether the task should repeat after each interval"},
                "reason": {"type": "string", "description": "Why you are scheduling this task"}
            },
            "required": ["task", "interval", "repeat"]
        }),
    )
}

fn cancel_task_def() -> Value {
    function_tool(
        "cancel_task",
        "Cancel a previously scheduled task by its task ID.",
        json!({
            "type": "object",
            "properties": {
                "task_id": {"type": "string", "description": "The ID of the task to cancel (e.g. 'task_1')"}
            },
            "required": ["task_id"]
        }),
    )
}

fn list_tasks_def() -> Value {
    function_tool(
        "list_scheduled_tasks",
        "List all currently scheduled tasks for this chat.",
        json!({
            "type": "object",
            "properties": {
                "reason": {"type": "string", "description": "Why you are listing tasks"}
            },
            "required": []
        }),
    )
}

fn local_schedule_task_def() -> Value {
    function_tool(
        "local_schedule_task",
        "Schedule a task to run after a given interval. The task will run in the background and the result will appear as a new user message. Use this for one-shot reminders or recurring checks.",
        json!({
            "type": "object",
            "properties": {
                "task": {"type": "string", "description": "The task description that will be executed when the timer fires"},
                "interval": {"type": "string", "description": "Time interval (e.g. '10m', '1h', 'daily', 'hourly', 'weekly')"},
                "repeat": {"type": "boolean", "description": "Whether the task should repeat after each interval"},
                "reason": {"type": "string", "description": "Why you are scheduling this task"}
            },
            "required": ["task", "interval", "repeat"]
        }),
    )
}

fn local_cancel_task_def() -> Value {
    function_tool(
        "local_cancel_task",
        "Cancel a previously scheduled local task by its task ID.",
        json!({
            "type": "object",
            "properties": {
                "task_id": {"type": "string", "description": "The ID of the task to cancel (e.g. 'task_1')"}
            },
            "required": ["task_id"]
        }),
    )
}

fn local_list_tasks_def() -> Value {
    function_tool(
        "local_list_scheduled_tasks",
        "List all currently scheduled local tasks.",
        json!({
            "type": "object",
            "properties": {
                "reason": {"type": "string", "description": "Why you are listing tasks"}
            },
            "required": []
        }),
    )
}

fn memory_add_def() -> Value {
    function_tool(
        "memory_add",
        "Store a fact or preference about the user for long-term recall across conversations.",
        json!({
            "type": "object",
            "properties": {
                "content": {"type": "string", "description": "The fact or preference to remember"}
            },
            "required": ["content"]
        }),
    )
}

fn memory_view_def() -> Value {
    function_tool(
        "memory_view",
        "List all stored memories to recall what you know about the user.",
        json!({"type": "object", "properties": {}, "required": []}),
    )
}

fn memory_update_def() -> Value {
    function_tool(
        "memory_update",
        "Update an existing memory with new content. Use when the user corrects a stored fact.",
        json!({
            "type": "object",
            "properties": {
                "memory_id": {"type": "string", "description": "The ID of the memory to update"},
                "content": {"type": "string", "description": "The new content for the memory"}
            },
            "required": ["memory_id", "content"]
        }),
    )
}

fn memory_delete_def() -> Value {
    function_tool(
        "memory_delete",
        "Delete a stored memory by its ID. Use when a fact is no longer relevant.",
        json!({
            "type": "object",
            "properties": {
                "memory_id": {"type": "string", "description": "The ID of the memory to delete"}
            },
            "required": ["memory_id"]
        }),
    )
}
