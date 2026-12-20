use std::sync::Arc;
use std::time::Duration;

use anyhow::{Result, anyhow};
use serde_json::Value;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;

use crate::models::telegram_tools;
use crate::runtime::{AgentRuntime, StoreKind, TelegramTurn, TurnObserver};

pub fn start_telegram_bot(runtime: Arc<AgentRuntime>) {
    let Ok(token) = std::env::var("TELEGRAM_BOT_TOKEN") else {
        return;
    };
    if token.trim().is_empty() {
        return;
    }
    let (tx, rx) = mpsc::unbounded_channel::<TelegramTurn>();
    runtime.set_telegram_sender(tx.clone());

    tokio::spawn(async move {
        let consumer_runtime = Arc::clone(&runtime);
        tokio::spawn(async move {
            telegram_consumer(consumer_runtime, rx).await;
        });
        if let Err(e) = telegram_poll_loop(runtime, token, tx).await {
            eprintln!("[telegram] poll loop stopped: {e}");
        }
    });
}

async fn telegram_poll_loop(
    runtime: Arc<AgentRuntime>,
    token: String,
    tx: mpsc::UnboundedSender<TelegramTurn>,
) -> Result<()> {
    let mut offset: i64 = 0;
    loop {
        let url = format!("https://api.telegram.org/bot{token}/getUpdates");
        let response = runtime
            .http
            .get(&url)
            .query(&{
                let mut params = vec![("timeout".to_string(), "30".to_string())];
                if offset > 0 {
                    params.push(("offset".to_string(), offset.to_string()));
                }
                params
            })
            .timeout(Duration::from_secs(45))
            .send()
            .await;
        let response = match response {
            Ok(r) => r,
            Err(e) => {
                eprintln!("[telegram] getUpdates error: {e}");
                tokio::time::sleep(Duration::from_secs(2)).await;
                continue;
            }
        };
        let data: Value = match response.json().await {
            Ok(v) => v,
            Err(e) => {
                eprintln!("[telegram] invalid getUpdates response: {e}");
                tokio::time::sleep(Duration::from_secs(2)).await;
                continue;
            }
        };
        let updates = data
            .get("result")
            .and_then(|v| v.as_array())
            .cloned()
            .unwrap_or_default();
        for update in updates {
            if let Some(update_id) = update.get("update_id").and_then(|v| v.as_i64()) {
                offset = offset.max(update_id + 1);
            }
            let Some(message) = update.get("message") else {
                continue;
            };
            let Some(chat_id) = message
                .get("chat")
                .and_then(|c| c.get("id"))
                .and_then(|v| v.as_i64())
            else {
                continue;
            };
            if let Some(text) = message.get("text").and_then(|v| v.as_str()) {
                if text.starts_with('/') {
                    handle_command(&runtime, chat_id, text).await;
                    continue;
                }
            }

            let mut received = message
                .get("text")
                .and_then(|v| v.as_str())
                .map(|s| s.trim().to_string())
                .unwrap_or_default();

            // Voice messages -> Groq Whisper transcription.
            if let Some(voice) = message.get("voice") {
                if let Some(file_id) = voice.get("file_id").and_then(|v| v.as_str()) {
                    match transcribe_voice(&runtime, &token, file_id).await {
                        Ok(text) => {
                            received = text;
                        }
                        Err(e) => {
                            let _ = runtime
                                .send_telegram_message(
                                    chat_id,
                                    &format!("Error transcribing audio: {e}"),
                                )
                                .await;
                            continue;
                        }
                    }
                }
            }

            // Reply-to context.
            if let Some(reply) = message.get("reply_to_message") {
                if let Some(reply_text) = reply.get("text").and_then(|v| v.as_str()) {
                    let reply_text = reply_text.trim();
                    if !reply_text.is_empty() {
                        if !received.is_empty() {
                            received = format!(
                                "Reply context:\n{reply_text}\n\nUser message:\n{received}"
                            );
                        } else {
                            received = format!("Reply context:\n{reply_text}");
                        }
                    }
                }
            }

            if received.is_empty() {
                continue;
            }

            let turn = TelegramTurn {
                chat_id,
                channel: format!("telegram:{chat_id}"),
                prompt: received,
                ephemeral: false,
            };
            if tx.send(turn).is_err() {
                return Ok(());
            }
        }
    }
}

async fn handle_command(runtime: &Arc<AgentRuntime>, chat_id: i64, text: &str) {
    let cmd = text
        .split_whitespace()
        .next()
        .unwrap_or("")
        .trim_start_matches('/')
        .split('@')
        .next()
        .unwrap_or("");
    let reply = match cmd {
        "start" => "👋 Welcome to Immortal Agent!\nUse /help to see available commands.".to_string(),
        "help" => "📋 Available Commands\n\n/start - Show welcome message\n/help - Show this help menu\n/clear - Clear conversation history for this chat".to_string(),
        "clear" => {
            runtime.db.clear_conversation(&format!("telegram:{chat_id}"));
            "✅ Conversation history cleared for this chat.".to_string()
        }
        other => format!("Unknown command: /{other}"),
    };
    let _ = runtime.send_telegram_message(chat_id, &reply).await;
}

async fn telegram_consumer(
    runtime: Arc<AgentRuntime>,
    mut rx: mpsc::UnboundedReceiver<TelegramTurn>,
) {
    while let Some(turn) = rx.recv().await {
        let prompt = if turn.ephemeral {
            format!("⏰ {}", turn.prompt)
        } else {
            turn.prompt.clone()
        };
        let cancel = CancellationToken::new();
        let observer = TurnObserver::none();
        let result = runtime
            .run_turn(
                &turn.channel,
                &prompt,
                turn.ephemeral,
                StoreKind::Channel(turn.channel.clone()),
                telegram_tools(),
                Some(turn.chat_id),
                &cancel,
                &observer,
            )
            .await;
        if result.cancelled {
            continue;
        }
        let mut response = result.response;
        if response.trim().is_empty() {
            response = "I'm sorry, I couldn't process that request.".to_string();
        }
        if let Err(e) = runtime.send_telegram_message(turn.chat_id, &response).await {
            eprintln!("[telegram] failed to send message to {}: {e}", turn.chat_id);
        }
    }
}

async fn transcribe_voice(
    runtime: &Arc<AgentRuntime>,
    token: &str,
    file_id: &str,
) -> Result<String> {
    let groq_key = std::env::var("GROQ_API_KEY")
        .map_err(|_| anyhow!("GROQ_API_KEY not set in environment"))?;
    let get_file_url = format!("https://api.telegram.org/bot{token}/getFile");
    let resp = runtime
        .http
        .get(get_file_url)
        .query(&[("file_id", file_id)])
        .send()
        .await?;
    let data: Value = resp.json().await?;
    if !data.get("ok").and_then(|v| v.as_bool()).unwrap_or(false) {
        return Err(anyhow!("Telegram getFile returned error"));
    }
    let file_path = data
        .get("result")
        .and_then(|r| r.get("file_path"))
        .and_then(|v| v.as_str())
        .ok_or_else(|| anyhow!("Telegram getFile missing file_path"))?;
    let file_url = format!("https://api.telegram.org/file/bot{token}/{file_path}");
    let audio = runtime.http.get(file_url).send().await?.bytes().await?;

    let part = reqwest::multipart::Part::bytes(audio.to_vec()).file_name("voice.ogg");
    let form = reqwest::multipart::Form::new()
        .text("model", "whisper-large-v3-turbo")
        .part("file", part);
    let resp = runtime
        .http
        .post("https://api.groq.com/openai/v1/audio/transcriptions")
        .bearer_auth(groq_key)
        .multipart(form)
        .send()
        .await?;
    if !resp.status().is_success() {
        let status = resp.status();
        let body = resp.text().await.unwrap_or_default();
        return Err(anyhow!("Groq transcription failed {status}: {body}"));
    }
    let data: Value = resp.json().await?;
    Ok(data
        .get("text")
        .and_then(|v| v.as_str())
        .unwrap_or("")
        .to_string())
}
