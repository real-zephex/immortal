use std::collections::HashMap;
use std::process::Stdio;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context as _, Result, anyhow};
use futures_util::future::join_all;
use serde_json::{Value, json};
use tokio::process::Command;
use tokio_util::sync::CancellationToken;

use crate::models::UiEvent;
use crate::runtime::AgentRuntime;
use crate::scheduler::TaskFired;
use crate::scheduler::{format_task_list, parse_interval};

const MAX_OUTPUT_SIZE: usize = 100 * 1024;
const WEB_BASE: &str = "https://s.jina.ai";
const URL_BASE: &str = "https://r.jina.ai";
const AGENT_MAIL_BASE: &str = "https://api.agentmail.to/v0";
const MAX_MAIL_TEXT_LEN: usize = 4000;
const MAX_MAIL_HTML_LEN: usize = 4000;

#[derive(Clone)]
pub struct ToolContext {
    pub runtime: Arc<AgentRuntime>,
    pub conversation_id: String,
    pub chat_id: Option<i64>,
}

impl ToolContext {
    pub fn new(
        runtime: Arc<AgentRuntime>,
        conversation_id: impl Into<String>,
        chat_id: Option<i64>,
    ) -> Self {
        Self {
            runtime,
            conversation_id: conversation_id.into(),
            chat_id,
        }
    }
}

pub async fn execute_tool(
    ctx: &ToolContext,
    tool_name: &str,
    args: &Value,
    cancel: &CancellationToken,
) -> Result<String> {
    if cancel.is_cancelled() {
        return Err(anyhow!("Tool cancelled."));
    }
    ctx.runtime.emit(UiEvent::Debug {
        message: format!("Executing tool: {tool_name} with args: {args}"),
    });
    let obj = args.as_object().cloned().unwrap_or_default();
    match tool_name {
        "bash_tool" => execute_bash(&obj, cancel).await,
        "spawn_agents" => execute_spawn_agents(ctx, &obj, cancel).await,
        "send_document_over_telegram" => execute_send_telegram(ctx, &obj, false).await,
        "send_image_over_telegram" => execute_send_telegram(ctx, &obj, true).await,
        "web_search" => web_search(&obj, cancel).await,
        "url_fetch" => url_fetch(&obj, cancel).await,
        "mail" => execute_mail(&obj, cancel).await,
        "schedule_task" => execute_schedule_task(ctx, &obj),
        "cancel_task" => execute_cancel_task(ctx, &obj),
        "list_scheduled_tasks" => execute_list_tasks(ctx),
        "local_schedule_task" => execute_local_schedule_task(ctx, &obj),
        "local_cancel_task" => execute_local_cancel_task(ctx, &obj),
        "local_list_scheduled_tasks" => {
            Ok(format_task_list(&ctx.runtime.local_scheduler.list(None)))
        }
        "memory_add" => execute_memory_add(ctx, &obj),
        "memory_view" => execute_memory_view(ctx),
        "memory_update" => execute_memory_update(ctx, &obj),
        "memory_delete" => execute_memory_delete(ctx, &obj),
        _ => Err(anyhow!("unknown tool: {tool_name}")),
    }
}

fn arg_str(args: &serde_json::Map<String, Value>, key: &str) -> String {
    args.get(key)
        .and_then(|v| v.as_str())
        .unwrap_or("")
        .to_string()
}

fn arg_bool(args: &serde_json::Map<String, Value>, key: &str) -> bool {
    args.get(key).and_then(|v| v.as_bool()).unwrap_or(false)
}

fn truncate_chars(s: &str, max: usize) -> String {
    if s.chars().count() <= max {
        s.to_string()
    } else {
        let mut out: String = s.chars().take(max).collect();
        out.push_str("...");
        out
    }
}

fn jina_key() -> Result<String> {
    std::env::var("JINA_API_KEY").map_err(|_| anyhow!("[ERROR] JINA_API_KEY not set"))
}

async fn web_search(
    args: &serde_json::Map<String, Value>,
    cancel: &CancellationToken,
) -> Result<String> {
    let topic = arg_str(args, "topic");
    if topic.is_empty() {
        return Err(anyhow!("[ERROR] Please provide a topic for the web search"));
    }
    let token = jina_key().map_err(|e| anyhow!("[ERROR] Failed to get Jina API key: {e}"))?;
    let url = format!("{WEB_BASE}?q={}", urlencoding::encode(&topic));
    let request = reqwest::Client::new()
        .get(url)
        .bearer_auth(token)
        .timeout(Duration::from_secs(30));
    let response = tokio::select! {
        _ = cancel.cancelled() => return Err(anyhow!("Tool cancelled.")),
        r = request.send() => r.context("[ERROR] Failed to execute web search")?,
    };
    let status = response.status();
    let body = response
        .text()
        .await
        .context("[ERROR] Failed to read response body")?;
    if !status.is_success() {
        return Err(anyhow!(
            "[ERROR] Web search failed with status {}: {}",
            status,
            truncate_chars(&body, 300)
        ));
    }
    Ok(truncate_to_limit(body))
}

async fn url_fetch(
    args: &serde_json::Map<String, Value>,
    cancel: &CancellationToken,
) -> Result<String> {
    let raw_url = arg_str(args, "url");
    if raw_url.is_empty() {
        return Err(anyhow!("[ERROR] Please provide a URL for the search"));
    }
    let token = jina_key().map_err(|e| anyhow!("[ERROR] Failed to get Jina API key: {e}"))?;
    let url = format!("{}/{}", URL_BASE.trim_end_matches('/'), raw_url);
    let request = reqwest::Client::new()
        .get(url)
        .bearer_auth(token)
        .header("X-Retain-Images", "none")
        .header("X-Return-Format", "text")
        .timeout(Duration::from_secs(30));
    let response = tokio::select! {
        _ = cancel.cancelled() => return Err(anyhow!("Tool cancelled.")),
        r = request.send() => r.context("[ERROR] Failed to execute URL fetch")?,
    };
    let status = response.status();
    let body = response
        .text()
        .await
        .context("[ERROR] Failed to read response body")?;
    if !status.is_success() {
        return Err(anyhow!(
            "[ERROR] URL fetch failed with status {}: {}",
            status,
            truncate_chars(&body, 300)
        ));
    }
    Ok(truncate_to_limit(body))
}

fn truncate_to_limit(body: String) -> String {
    if body.len() > MAX_OUTPUT_SIZE {
        let mut boundary = MAX_OUTPUT_SIZE;
        while boundary > 0 && !body.is_char_boundary(boundary) {
            boundary -= 1;
        }
        let mut out = body[..boundary].to_string();
        out.push_str("\n... (truncated)");
        out
    } else {
        body
    }
}

fn kill_process_tree(pid: Option<u32>) {
    let Some(pid) = pid else { return };
    #[cfg(unix)]
    {
        let _ = std::process::Command::new("kill")
            .args(["-9", &format!("-{pid}")])
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status();
    }
    #[cfg(windows)]
    {
        let _ = std::process::Command::new("taskkill")
            .args(["/PID", &pid.to_string(), "/T", "/F"])
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status();
    }
}

async fn execute_bash(
    args: &serde_json::Map<String, Value>,
    cancel: &CancellationToken,
) -> Result<String> {
    let command = arg_str(args, "command");
    let reason = arg_str(args, "reason");
    if command.is_empty() || reason.is_empty() {
        return Err(anyhow!(
            "[ERROR] Please make sure you are passing both the reason and command for this tool"
        ));
    }

    #[cfg(windows)]
    let mut cmd = {
        let mut c = Command::new("cmd");
        c.args(["/C", &command]);
        c
    };
    #[cfg(not(windows))]
    let mut cmd = {
        let mut c = Command::new("bash");
        c.args(["-c", &command]);
        c
    };

    let overrides = [
        ("TERM", "dumb"),
        ("DEBIAN_FRONTEND", "noninteractive"),
        ("GIT_TERMINAL_PROMPT", "0"),
        ("GIT_PAGER", "cat"),
        ("PAGER", "cat"),
        ("SSH_ASKPASS_REQUIRE", "never"),
    ];
    cmd.stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    // Remove env vars we override, then add ours.
    for (k, _) in overrides {
        cmd.env_remove(k);
    }
    for (k, v) in overrides {
        cmd.env(k, v);
    }

    #[cfg(unix)]
    {
        cmd.process_group(0);
    }
    #[cfg(windows)]
    {
        cmd.creation_flags(0x08000000); // CREATE_NO_WINDOW
    }

    let child = cmd.spawn().context("[ERROR] failed to start command")?;
    let pid = child.id();
    let mut wait_fut = Box::pin(child.wait_with_output());

    let mut cancelled = false;
    let mut timed_out = false;
    let output = tokio::select! {
        res = &mut wait_fut => res,
        _ = cancel.cancelled() => {
            cancelled = true;
            kill_process_tree(pid);
            (&mut wait_fut).await
        }
        _ = tokio::time::sleep(Duration::from_secs(30)) => {
            timed_out = true;
            kill_process_tree(pid);
            (&mut wait_fut).await
        }
    };

    let output = output.context("[ERROR] failed to wait for command")?;
    let mut combined = String::from_utf8_lossy(&output.stdout).to_string();
    let stderr = String::from_utf8_lossy(&output.stderr);
    if !stderr.is_empty() {
        if !combined.is_empty() && !combined.ends_with('\n') {
            combined.push('\n');
        }
        combined.push_str(&stderr);
    }

    if !output.status.success() {
        if !combined.is_empty() && !combined.ends_with('\n') {
            combined.push('\n');
        }
        if cancelled {
            combined.push_str("--- cancelled");
        } else if timed_out {
            combined.push_str("--- timed out after 30s");
        } else {
            combined.push_str(&format!("--- error: {}", output.status));
        }
    } else if cancelled {
        if !combined.is_empty() && !combined.ends_with('\n') {
            combined.push('\n');
        }
        combined.push_str("--- cancelled");
    } else if timed_out {
        if !combined.is_empty() && !combined.ends_with('\n') {
            combined.push('\n');
        }
        combined.push_str("--- timed out after 30s");
    }

    if cancelled {
        return Err(anyhow!("{}Tool cancelled.", combined));
    }
    Ok(truncate_to_limit(combined))
}

async fn execute_spawn_agents(
    ctx: &ToolContext,
    args: &serde_json::Map<String, Value>,
    cancel: &CancellationToken,
) -> Result<String> {
    let sub_agents = args
        .get("sub_agents")
        .and_then(|v| v.as_array())
        .ok_or_else(|| anyhow!("[ERROR] sub_agents must be an array"))?;

    let mut tasks: Vec<(i64, String)> = Vec::new();
    for raw in sub_agents {
        let obj = raw
            .as_object()
            .ok_or_else(|| anyhow!("[ERROR] each sub_agent must be an object"))?;
        let id = obj
            .get("id")
            .and_then(|v| v.as_i64().or_else(|| v.as_f64().map(|f| f as i64)))
            .ok_or_else(|| anyhow!("[ERROR] each sub_agent must have a numeric id"))?;
        let task = obj
            .get("task")
            .and_then(|v| v.as_str())
            .ok_or_else(|| anyhow!("[ERROR] each sub_agent must have a string task"))?
            .to_string();
        tasks.push((id, task));
    }
    if tasks.is_empty() {
        return Err(anyhow!("[ERROR] must provide at least one sub-agent"));
    }

    let futures = tasks.iter().map(|(id, task)| {
        let runtime = ctx.runtime.clone();
        let task = task.clone();
        let cancel = cancel.clone();
        let id = *id;
        async move { (id, runtime.run_subagent(id, task, cancel).await) }
    });
    let results: Vec<(i64, Result<String>)> = join_all(futures).await;

    if cancel.is_cancelled() {
        return Err(anyhow!("Tool cancelled."));
    }

    let mut result_map: HashMap<i64, String> = HashMap::new();
    for (id, res) in results {
        let text = match res {
            Ok(output) if !output.trim().is_empty() => format!("[Agent {id}]: {output}"),
            Ok(_) => format!("[Agent {id} FAILED]: sub-agent returned empty response"),
            Err(e) => {
                if cancel.is_cancelled() {
                    format!("[Agent {id} CANCELLED]")
                } else {
                    format!("[Agent {id} FAILED]: {e}")
                }
            }
        };
        result_map.insert(id, text);
    }
    let mut out = Vec::new();
    for (id, _) in &tasks {
        if let Some(line) = result_map.get(id) {
            out.push(line.clone());
        }
    }
    Ok(out.join("\n"))
}

// ------------------------------------------------------------------
// Telegram send helpers
// ------------------------------------------------------------------

async fn execute_send_telegram(
    ctx: &ToolContext,
    args: &serde_json::Map<String, Value>,
    is_image: bool,
) -> Result<String> {
    let filepath = arg_str(args, "filepath");
    if filepath.trim().is_empty() {
        return Err(anyhow!("filepath must be a non-empty string"));
    }
    let chat_id = ctx.chat_id.filter(|id| *id > 0).ok_or_else(|| {
        anyhow!(
            "telegram chat id is not set - this tool only works when communicating over Telegram"
        )
    })?;
    let token = std::env::var("TELEGRAM_BOT_TOKEN")
        .map_err(|_| anyhow!("TELEGRAM_BOT_TOKEN not set in environment"))?;
    let bytes = tokio::fs::read(&filepath)
        .await
        .with_context(|| format!("failed to read file: {filepath}"))?;
    let filename = std::path::Path::new(&filepath)
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("file")
        .to_string();
    let method = if is_image {
        "sendPhoto"
    } else {
        "sendDocument"
    };
    let field = if is_image { "photo" } else { "document" };
    let part = reqwest::multipart::Part::bytes(bytes).file_name(filename);
    let form = reqwest::multipart::Form::new()
        .text("chat_id", chat_id.to_string())
        .part(field, part);
    let url = format!("https://api.telegram.org/bot{token}/{method}");
    let resp = ctx
        .runtime
        .http
        .post(url)
        .multipart(form)
        .send()
        .await
        .context("failed to call Telegram API")?;
    if !resp.status().is_success() {
        let status = resp.status();
        let body = resp.text().await.unwrap_or_default();
        return Err(anyhow!("Telegram API error {status}: {body}"));
    }
    if is_image {
        Ok(format!("Successfully sent image to Telegram: {filepath}"))
    } else {
        Ok(format!(
            "Successfully sent document to Telegram: {filepath}"
        ))
    }
}

// ------------------------------------------------------------------
// AgentMail
// ------------------------------------------------------------------

fn mail_required(args: &serde_json::Map<String, Value>, key: &str) -> Result<String> {
    match args.get(key) {
        Some(Value::String(s)) if !s.trim().is_empty() => Ok(s.trim().to_string()),
        Some(_) => Err(anyhow!("argument '{key}' must be a non-empty string")),
        None => Err(anyhow!("missing required argument: {key}")),
    }
}

fn mail_optional(args: &serde_json::Map<String, Value>, key: &str) -> String {
    args.get(key)
        .and_then(|v| v.as_str())
        .map(|s| s.trim().to_string())
        .unwrap_or_default()
}

async fn execute_mail(
    args: &serde_json::Map<String, Value>,
    cancel: &CancellationToken,
) -> Result<String> {
    let result = execute_mail_inner(args, cancel).await;
    match result {
        Ok(v) => Ok(serde_json::to_string(&v)?),
        Err(e) => Ok(serde_json::to_string(
            &json!({"error": {"message": e.to_string()}}),
        )?),
    }
}

async fn execute_mail_inner(
    args: &serde_json::Map<String, Value>,
    cancel: &CancellationToken,
) -> Result<Value> {
    let action = mail_required(args, "action")?.to_lowercase();
    let api_key = std::env::var("AGENT_MAIL_API_KEY")
        .map_err(|_| anyhow!("AGENT_MAIL_API_KEY environment variable not set"))?;
    let inbox = std::env::var("INBOX_NAME")
        .map_err(|_| anyhow!("INBOX_NAME environment variable not set"))?;
    let inbox_escaped = urlencoding::encode(&inbox);
    let client = reqwest::Client::new();
    let base = format!("{AGENT_MAIL_BASE}/inboxes/{inbox_escaped}");

    let send = |req: reqwest::RequestBuilder| async {
        tokio::select! {
            _ = cancel.cancelled() => Err(anyhow!("Tool cancelled.")),
            r = req.send() => r.map_err(|e| anyhow!("error making AgentMail request: {e}")),
        }
    };

    match action.as_str() {
        "get_threads" => {
            let resp = send(client.get(format!("{base}/threads")).bearer_auth(&api_key)).await?;
            if !resp.status().is_success() {
                return Err(anyhow!(
                    "list threads failed with status {}",
                    resp.status().as_u16()
                ));
            }
            let data: Value = resp
                .json()
                .await
                .context("failed to parse threads response")?;
            let threads = data
                .get("threads")
                .and_then(|v| v.as_array())
                .cloned()
                .unwrap_or_default();
            let summaries: Vec<Value> = threads.iter().map(format_thread_summary).collect();
            Ok(json!({"action": action, "threads": summaries, "count": summaries.len()}))
        }
        "get_thread" => {
            let thread_id = mail_required(args, "thread_id")?;
            let resp = send(
                client
                    .get(format!(
                        "{base}/threads/{}",
                        urlencoding::encode(&thread_id)
                    ))
                    .bearer_auth(&api_key),
            )
            .await?;
            if !resp.status().is_success() {
                return Err(anyhow!(
                    "get thread failed with status {}",
                    resp.status().as_u16()
                ));
            }
            let data: Value = resp
                .json()
                .await
                .context("failed to parse thread response")?;
            Ok(json!({"action": action, "thread": format_thread_detail(&data)}))
        }
        "send_email" => {
            let to = mail_required(args, "to")?;
            let subject = mail_required(args, "subject")?;
            let text = mail_optional(args, "text");
            let html = mail_optional(args, "html");
            if text.is_empty() && html.is_empty() {
                return Err(anyhow!("either text or html must be provided"));
            }
            let resp = send(
                client
                    .post(format!("{base}/messages/send"))
                    .bearer_auth(&api_key)
                    .json(&json!({"to": to, "subject": subject, "text": text, "html": html})),
            )
            .await?;
            if !resp.status().is_success() {
                return Err(anyhow!(
                    "send failed with status {}",
                    resp.status().as_u16()
                ));
            }
            let data: Value = resp.json().await.context("failed to parse send response")?;
            Ok(json!({"action": action, "message": {
                "message_id": data.get("message_id").cloned().unwrap_or(Value::Null),
                "thread_id": data.get("thread_id").cloned().unwrap_or(Value::Null),
            }}))
        }
        "reply_to_message" => {
            let message_id = mail_required(args, "message_id")?;
            let to = mail_required(args, "to")?;
            let reply_to = mail_required(args, "reply_to")?;
            let text = mail_optional(args, "text");
            let html = mail_optional(args, "html");
            if text.is_empty() && html.is_empty() {
                return Err(anyhow!("either text or html must be provided"));
            }
            let resp = send(
                client
                    .post(format!(
                        "{base}/messages/{}/reply",
                        urlencoding::encode(&message_id)
                    ))
                    .bearer_auth(&api_key)
                    .json(&json!({"to": to, "text": text, "html": html, "reply_to": reply_to})),
            )
            .await?;
            if !resp.status().is_success() {
                return Err(anyhow!(
                    "reply failed with status {}",
                    resp.status().as_u16()
                ));
            }
            let data: Value = resp
                .json()
                .await
                .context("failed to parse reply response")?;
            Ok(json!({"action": action, "message": {
                "message_id": data.get("message_id").cloned().unwrap_or(Value::Null),
                "thread_id": data.get("thread_id").cloned().unwrap_or(Value::Null),
            }}))
        }
        "forward_message" => {
            let message_id = mail_required(args, "message_id")?;
            let to = mail_required(args, "to")?;
            let resp = send(
                client
                    .post(format!(
                        "{base}/messages/{}/forward",
                        urlencoding::encode(&message_id)
                    ))
                    .bearer_auth(&api_key)
                    .json(&json!({"to": to})),
            )
            .await?;
            if !resp.status().is_success() {
                return Err(anyhow!(
                    "forward failed with status {}",
                    resp.status().as_u16()
                ));
            }
            let data: Value = resp
                .json()
                .await
                .context("failed to parse forward response")?;
            Ok(json!({"action": action, "message": {
                "message_id": data.get("message_id").cloned().unwrap_or(Value::Null),
                "thread_id": data.get("thread_id").cloned().unwrap_or(Value::Null),
            }}))
        }
        "delete_thread" => {
            let thread_id = mail_required(args, "thread_id")?;
            let resp = send(
                client
                    .delete(format!(
                        "{base}/threads/{}",
                        urlencoding::encode(&thread_id)
                    ))
                    .bearer_auth(&api_key),
            )
            .await?;
            let status = resp.status();
            if !(status.is_success() || status.as_u16() == 202) {
                let body = resp.text().await.unwrap_or_default();
                let err: Value = serde_json::from_str(&body).unwrap_or(Value::Null);
                let name = err.get("name").and_then(|v| v.as_str()).unwrap_or("error");
                let message = err.get("message").and_then(|v| v.as_str()).unwrap_or(&body);
                return Err(anyhow!("{name}: {message}"));
            }
            Ok(json!({"action": action, "thread_id": thread_id, "ok": true}))
        }
        _ => Err(anyhow!(
            "unknown action '{action}': must be one of get_threads, get_thread, send_email, reply_to_message, forward_message, delete_thread"
        )),
    }
}

fn format_thread_summary(thread: &Value) -> Value {
    json!({
        "thread_id": thread.get("thread_id").cloned().unwrap_or(Value::Null),
        "subject": thread.get("subject").cloned().unwrap_or(Value::Null),
        "preview": thread.get("preview").cloned().unwrap_or(Value::Null),
        "message_count": thread.get("message_count").cloned().unwrap_or(Value::Null),
        "last_message_id": thread.get("last_message_id").cloned().unwrap_or(Value::Null),
        "senders": thread.get("senders").cloned().unwrap_or(Value::Null),
        "recipients": thread.get("recipients").cloned().unwrap_or(Value::Null),
        "timestamp": thread.get("timestamp").cloned().unwrap_or(Value::Null),
        "received_timestamp": thread.get("received_timestamp").cloned().unwrap_or(Value::Null),
        "sent_timestamp": thread.get("sent_timestamp").cloned().unwrap_or(Value::Null),
        "updated_at": thread.get("updated_at").cloned().unwrap_or(Value::Null),
        "created_at": thread.get("created_at").cloned().unwrap_or(Value::Null),
    })
}

fn format_thread_detail(thread: &Value) -> Value {
    let messages: Vec<Value> = thread
        .get("messages")
        .and_then(|v| v.as_array())
        .map(|arr| arr.iter().map(format_mail_message).collect())
        .unwrap_or_default();
    let mut out = format_thread_summary(thread);
    if let Some(obj) = out.as_object_mut() {
        obj.insert("messages".into(), Value::Array(messages));
    }
    out
}

fn format_mail_message(msg: &Value) -> Value {
    let text = msg.get("text").and_then(|v| v.as_str()).unwrap_or("");
    let html = msg.get("html").and_then(|v| v.as_str()).unwrap_or("");
    let extracted = msg
        .get("extracted_text")
        .and_then(|v| v.as_str())
        .unwrap_or("");
    let (text, text_trunc) = truncate_mail_content(text, MAX_MAIL_TEXT_LEN);
    let (html, html_trunc) = truncate_mail_content(html, MAX_MAIL_HTML_LEN);
    let (extracted, extracted_trunc) = truncate_mail_content(extracted, MAX_MAIL_TEXT_LEN);
    let mut out = json!({
        "message_id": msg.get("message_id").cloned().unwrap_or(Value::Null),
        "from": msg.get("from").cloned().unwrap_or(Value::Null),
        "to": msg.get("to").cloned().unwrap_or(Value::Null),
        "subject": msg.get("subject").cloned().unwrap_or(Value::Null),
        "preview": msg.get("preview").cloned().unwrap_or(Value::Null),
        "timestamp": msg.get("timestamp").cloned().unwrap_or(Value::Null),
        "updated_at": msg.get("updated_at").cloned().unwrap_or(Value::Null),
        "created_at": msg.get("created_at").cloned().unwrap_or(Value::Null),
        "text": text,
        "html": html,
        "extracted_text": extracted,
    });
    if let Some(obj) = out.as_object_mut() {
        if text_trunc {
            obj.insert("text_truncated".into(), Value::Bool(true));
        }
        if html_trunc {
            obj.insert("html_truncated".into(), Value::Bool(true));
        }
        if extracted_trunc {
            obj.insert("extracted_text_truncated".into(), Value::Bool(true));
        }
    }
    out
}

fn truncate_mail_content(value: &str, max_len: usize) -> (String, bool) {
    let chars: Vec<char> = value.chars().collect();
    if chars.len() <= max_len {
        (value.to_string(), false)
    } else {
        let mut s: String = chars[..max_len].iter().collect();
        s.push_str("...");
        (s, true)
    }
}

// ------------------------------------------------------------------
// Scheduling tools
// ------------------------------------------------------------------

fn execute_schedule_task(
    ctx: &ToolContext,
    args: &serde_json::Map<String, Value>,
) -> Result<String> {
    let task = arg_str(args, "task");
    let interval_str = arg_str(args, "interval");
    let repeat = arg_bool(args, "repeat");
    if task.is_empty() || interval_str.is_empty() {
        return Err(anyhow!("task and interval are required"));
    }
    let chat_id = ctx
        .chat_id
        .filter(|id| *id > 0)
        .ok_or_else(|| anyhow!("telegram chat id is not set"))?;
    let interval = parse_interval(&interval_str)
        .map_err(|e| anyhow!("invalid interval '{interval_str}': {e}"))?;
    let channel = format!("telegram:{chat_id}");
    let runtime = ctx.runtime.clone();
    let id = ctx.runtime.telegram_scheduler.add(
        channel.clone(),
        channel,
        Some(chat_id),
        task.clone(),
        interval,
        repeat,
        move |fired: TaskFired| runtime.fire_telegram_task(fired),
    );
    let repeat_str = if repeat {
        format!(
            "repeating every {}",
            crate::scheduler::format_duration(interval)
        )
    } else {
        "one-shot".to_string()
    };
    Ok(format!("Task scheduled [{id}]: {task} ({repeat_str})"))
}

fn execute_cancel_task(ctx: &ToolContext, args: &serde_json::Map<String, Value>) -> Result<String> {
    let task_id = arg_str(args, "task_id");
    if task_id.is_empty() {
        return Err(anyhow!("task_id is required"));
    }
    ctx.runtime.telegram_scheduler.cancel(&task_id)?;
    Ok(format!("Task {task_id} cancelled."))
}

fn execute_list_tasks(ctx: &ToolContext) -> Result<String> {
    let chat_id = ctx
        .chat_id
        .filter(|id| *id > 0)
        .ok_or_else(|| anyhow!("telegram chat id is not set"))?;
    let key = format!("telegram:{chat_id}");
    let tasks = ctx.runtime.telegram_scheduler.list(Some(&key));
    Ok(format_task_list(&tasks))
}

fn execute_local_schedule_task(
    ctx: &ToolContext,
    args: &serde_json::Map<String, Value>,
) -> Result<String> {
    let task = arg_str(args, "task");
    let interval_str = arg_str(args, "interval");
    let repeat = arg_bool(args, "repeat");
    if task.is_empty() || interval_str.is_empty() {
        return Err(anyhow!("task and interval are required"));
    }
    let interval = parse_interval(&interval_str)
        .map_err(|e| anyhow!("invalid interval '{interval_str}': {e}"))?;
    let runtime = ctx.runtime.clone();
    let id = ctx.runtime.local_scheduler.add(
        "local",
        ctx.conversation_id.clone(),
        None,
        task.clone(),
        interval,
        repeat,
        move |fired| runtime.fire_local_task(fired),
    );
    let repeat_str = if repeat {
        format!(
            "repeating every {}",
            crate::scheduler::format_duration(interval)
        )
    } else {
        "one-shot".to_string()
    };
    ctx.runtime.emit(UiEvent::TasksChanged);
    Ok(format!("Task scheduled [{id}]: {task} ({repeat_str})"))
}

fn execute_local_cancel_task(
    ctx: &ToolContext,
    args: &serde_json::Map<String, Value>,
) -> Result<String> {
    let task_id = arg_str(args, "task_id");
    if task_id.is_empty() {
        return Err(anyhow!("task_id is required"));
    }
    ctx.runtime.local_scheduler.cancel(&task_id)?;
    ctx.runtime.emit(UiEvent::TasksChanged);
    Ok(format!("Task {task_id} cancelled."))
}

// ------------------------------------------------------------------
// Memory tools
// ------------------------------------------------------------------

fn execute_memory_add(ctx: &ToolContext, args: &serde_json::Map<String, Value>) -> Result<String> {
    let content = arg_str(args, "content");
    if content.trim().is_empty() {
        return Err(anyhow!("content is required"));
    }
    let record = ctx.runtime.db.add_memory(&content)?;
    ctx.runtime.emit(UiEvent::MemoriesChanged);
    Ok(format!("Stored memory [{}]: {}", record.id, record.content))
}

fn execute_memory_view(ctx: &ToolContext) -> Result<String> {
    let records = ctx.runtime.db.list_memories()?;
    if records.is_empty() {
        return Ok("No memories stored.".to_string());
    }
    let mut out = String::new();
    for r in records {
        out.push_str(&format!("[{}] {}\n", r.id, r.content));
    }
    Ok(out)
}

fn execute_memory_update(
    ctx: &ToolContext,
    args: &serde_json::Map<String, Value>,
) -> Result<String> {
    let id = arg_str(args, "memory_id");
    let content = arg_str(args, "content");
    if id.is_empty() || content.trim().is_empty() {
        return Err(anyhow!("memory_id and content are required"));
    }
    ctx.runtime.db.update_memory(&id, &content)?;
    ctx.runtime.emit(UiEvent::MemoriesChanged);
    Ok(format!("Memory {id} updated."))
}

fn execute_memory_delete(
    ctx: &ToolContext,
    args: &serde_json::Map<String, Value>,
) -> Result<String> {
    let id = arg_str(args, "memory_id");
    if id.is_empty() {
        return Err(anyhow!("memory_id is required"));
    }
    ctx.runtime.db.delete_memory(&id)?;
    ctx.runtime.emit(UiEvent::MemoriesChanged);
    Ok(format!("Memory {id} deleted."))
}

pub fn summarize_tool_call(name: &str, args: &serde_json::Map<String, Value>) -> String {
    let val = |key: &str| args.get(key).and_then(|v| v.as_str()).unwrap_or("");
    match name {
        "bash_tool" => {
            let cmd = val("command");
            if !cmd.is_empty() {
                return format!("bash: {}", truncate_chars(cmd, 60));
            }
        }
        "spawn_agents" => {
            if let Some(agents) = args.get("sub_agents").and_then(|v| v.as_array()) {
                return format!("spawn {} sub-agents", agents.len());
            }
            return "spawn agents".into();
        }
        "web_search" => {
            let topic = val("topic");
            if !topic.is_empty() {
                return format!("search: {}", truncate_chars(topic, 60));
            }
        }
        "url_fetch" => {
            let u = val("url");
            if !u.is_empty() {
                return format!("fetch: {}", truncate_chars(u, 60));
            }
        }
        "mail" => {
            let action = val("action");
            if !action.is_empty() {
                return format!("mail: {action}");
            }
        }
        "schedule_task" | "local_schedule_task" => {
            let task = val("task");
            if !task.is_empty() {
                return format!("schedule: {}", truncate_chars(task, 60));
            }
        }
        "memory_add" => {
            let content = val("content");
            if !content.is_empty() {
                return format!("memory add: {}", truncate_chars(content, 60));
            }
        }
        "memory_view" => return "list memories".into(),
        "memory_delete" => {
            let id = val("memory_id");
            if !id.is_empty() {
                return format!("memory delete: {id}");
            }
        }
        "memory_update" => {
            let id = val("memory_id");
            if !id.is_empty() {
                return format!("memory update: {id}");
            }
        }
        "send_document_over_telegram" => {
            let path = val("filepath");
            if !path.is_empty() {
                return format!("send document: {path}");
            }
        }
        "send_image_over_telegram" => {
            let path = val("filepath");
            if !path.is_empty() {
                return format!("send image: {path}");
            }
        }
        "cancel_task" | "local_cancel_task" => {
            let id = val("task_id");
            if !id.is_empty() {
                return format!("cancel task: {id}");
            }
        }
        "list_scheduled_tasks" | "local_list_scheduled_tasks" => return "list tasks".into(),
        _ => {}
    }
    let reason = val("reason");
    if !reason.is_empty() {
        return truncate_chars(reason, 60);
    }
    name.to_string()
}

pub fn format_tool_details(name: &str, args: &serde_json::Map<String, Value>) -> String {
    let val = |key: &str| args.get(key).and_then(|v| v.as_str()).unwrap_or("");
    match name {
        "bash_tool" => {
            let cmd = val("command");
            let reason = val("reason");
            let mut out = String::new();
            if !cmd.is_empty() {
                out.push_str("Command: ");
                out.push_str(cmd);
            }
            if !reason.is_empty() {
                if !out.is_empty() {
                    out.push('\n');
                }
                out.push_str("Reason:  ");
                out.push_str(reason);
            }
            out
        }
        "spawn_agents" => {
            let mut out = String::new();
            if let Some(agents) = args.get("sub_agents").and_then(|v| v.as_array()) {
                for (i, raw) in agents.iter().enumerate() {
                    if let Some(task) = raw.get("task").and_then(|v| v.as_str()) {
                        if !task.is_empty() {
                            out.push_str(&format!("  Agent {}: {task}\n", i + 1));
                        }
                    }
                }
            }
            let reason = val("reason");
            if !reason.is_empty() {
                out.push_str("Reason: ");
                out.push_str(reason);
            }
            out.trim_end_matches('\n').to_string()
        }
        "web_search" => format!("Query: {}", val("topic")),
        "url_fetch" => format!("URL: {}", val("url")),
        "mail" => {
            let mut out = format!("Action: {}", val("action"));
            for (label, key) in [
                ("To", "to"),
                ("Subject", "subject"),
                ("Thread", "thread_id"),
                ("Message", "message_id"),
            ] {
                let v = val(key);
                if !v.is_empty() {
                    out.push_str(&format!("\n{label}: {v}"));
                }
            }
            out
        }
        "schedule_task" | "local_schedule_task" => {
            let repeat = arg_bool(args, "repeat");
            let repeat_str = if repeat { "repeating" } else { "one-shot" };
            format!(
                "Task:     {}\nInterval: {} ({repeat_str})",
                val("task"),
                val("interval")
            )
        }
        "memory_add" => format!("Content: {}", val("content")),
        "memory_view" | "list_scheduled_tasks" | "local_list_scheduled_tasks" => String::new(),
        "memory_delete" => format!("ID: {}", val("memory_id")),
        "memory_update" => format!("ID:      {}\nContent: {}", val("memory_id"), val("content")),
        "send_document_over_telegram" | "send_image_over_telegram" => {
            format!("File: {}", val("filepath"))
        }
        "cancel_task" | "local_cancel_task" => format!("Task ID: {}", val("task_id")),
        _ => String::new(),
    }
}
