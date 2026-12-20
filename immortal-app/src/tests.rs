use std::time::Duration;

use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

use crate::db::Db;
use crate::models::UiEvent;
use crate::runtime::{AgentRuntime, Config};
use crate::scheduler::parse_interval;

async fn read_http_request(socket: &mut tokio::net::TcpStream) -> String {
    let mut buf = Vec::new();
    let mut tmp = [0u8; 4096];
    let header_end;
    loop {
        let n = socket.read(&mut tmp).await.unwrap();
        if n == 0 {
            return String::new();
        }
        buf.extend_from_slice(&tmp[..n]);
        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
            header_end = pos + 4;
            break;
        }
    }
    let headers = String::from_utf8_lossy(&buf[..header_end]).to_string();
    let content_length = headers
        .lines()
        .find_map(|line| {
            let lower = line.to_ascii_lowercase();
            lower
                .strip_prefix("content-length:")
                .and_then(|v| v.trim().parse::<usize>().ok())
        })
        .unwrap_or(0);
    while buf.len() < header_end + content_length {
        let n = socket.read(&mut tmp).await.unwrap();
        if n == 0 {
            break;
        }
        buf.extend_from_slice(&tmp[..n]);
    }
    String::from_utf8_lossy(&buf).to_string()
}

async fn write_http_json(socket: &mut tokio::net::TcpStream, body: &str) {
    let response = format!(
        "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
        body.len(),
        body
    );
    socket.write_all(response.as_bytes()).await.unwrap();
    socket.flush().await.unwrap();
}

#[tokio::test]
async fn runtime_tool_loop_persists_web_turn() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();

    let server = tokio::spawn(async move {
        // First model call: ask for bash_tool.
        let (mut socket, _) = listener.accept().await.unwrap();
        let req = read_http_request(&mut socket).await;
        assert!(req.contains("\"tools\""));
        assert!(req.contains("bash_tool"));
        assert!(req.contains("run command"));
        let first = serde_json::json!({
            "choices": [{
                "message": {
                    "role": "assistant",
                    "content": "Let me run it.",
                    "tool_calls": [{
                        "id": "call_1",
                        "type": "function",
                        "function": {
                            "name": "bash_tool",
                            "arguments": "{\"command\":\"printf hello-from-tool\",\"reason\":\"test\"}"
                        }
                    }]
                }
            }]
        })
        .to_string();
        write_http_json(&mut socket, &first).await;

        // Second model call: receives the tool result and answers.
        let (mut socket, _) = listener.accept().await.unwrap();
        let req = read_http_request(&mut socket).await;
        assert!(req.contains("hello-from-tool"));
        let second = serde_json::json!({
            "choices": [{
                "message": {
                    "role": "assistant",
                    "content": "Final answer: tool succeeded."
                }
            }]
        })
        .to_string();
        write_http_json(&mut socket, &second).await;
    });

    let tmp = std::env::temp_dir().join(format!("immortal-test-{}", uuid::Uuid::new_v4()));
    std::fs::create_dir_all(&tmp).unwrap();
    let db = Db::open(tmp.join("test.db")).unwrap();
    let (tx, rx) = async_channel::unbounded();
    let runtime = AgentRuntime::new(
        db.clone(),
        Config {
            base_url: format!("http://{addr}/v1"),
            model: "mock-model".into(),
            api_key: "test-key".into(),
        },
        tx,
        tokio::runtime::Handle::current(),
    );

    let conv = runtime.create_conversation("Test chat").await.unwrap();
    runtime.enqueue(&conv.id, "run command").unwrap();

    let mut saw_tool_call = false;
    let mut saw_tool_result = false;
    let mut saw_assistant = false;
    let deadline = tokio::time::Instant::now() + Duration::from_secs(10);
    while tokio::time::Instant::now() < deadline && !saw_assistant {
        let timeout = tokio::time::timeout(Duration::from_millis(200), rx.recv()).await;
        if let Ok(Ok(event)) = timeout {
            match event {
                UiEvent::ToolCall { summary, .. } => {
                    assert!(summary.contains("bash"));
                    saw_tool_call = true;
                }
                UiEvent::ToolResult { content, .. } => {
                    assert!(content.contains("hello-from-tool"));
                    saw_tool_result = true;
                }
                UiEvent::Assistant { content, .. } => {
                    assert!(content.contains("Final answer"));
                    saw_assistant = true;
                }
                UiEvent::Error { content, .. } => panic!("unexpected error event: {content}"),
                _ => {}
            }
        }
    }
    assert!(saw_tool_call, "expected tool call event");
    assert!(saw_tool_result, "expected tool result event");
    assert!(saw_assistant, "expected assistant event");
    server.await.unwrap();

    let msgs = db.load_web_messages(&conv.id);
    let roles: Vec<&str> = msgs.iter().map(|m| m.role()).collect();
    assert_eq!(
        roles,
        vec!["system", "user", "assistant", "tool", "assistant"]
    );
    assert!(msgs[3].text().contains("hello-from-tool"));
    assert!(msgs[4].text().contains("Final answer"));
    let transcript = runtime.load_transcript(&conv.id);
    assert!(
        transcript
            .iter()
            .any(|e| matches!(e.kind, crate::models::EntryKind::ToolCall))
    );
    assert!(
        transcript
            .iter()
            .any(|e| matches!(e.kind, crate::models::EntryKind::ToolResult))
    );
    let convs = db.list_web_conversations().unwrap();
    assert_eq!(convs[0].title, "run command");

    let _ = std::fs::remove_dir_all(&tmp);
}

#[test]
fn memory_dedup_and_interval_parsing() {
    let tmp = std::env::temp_dir().join(format!("immortal-mem-{}", uuid::Uuid::new_v4()));
    std::fs::create_dir_all(&tmp).unwrap();
    let db = Db::open(tmp.join("test.db")).unwrap();
    let a = db.add_memory("User prefers dark mode").unwrap();
    let b = db.add_memory("User prefers dark mode").unwrap();
    assert_eq!(a.id, b.id);
    assert_eq!(db.list_memories().unwrap().len(), 1);
    db.update_memory(&a.id, "User prefers light mode").unwrap();
    assert_eq!(
        db.list_memories().unwrap()[0].content,
        "User prefers light mode"
    );
    db.delete_memory(&a.id).unwrap();
    assert!(db.list_memories().unwrap().is_empty());
    let _ = std::fs::remove_dir_all(&tmp);

    assert_eq!(parse_interval("10m").unwrap(), Duration::from_secs(600));
    assert_eq!(parse_interval("1h30m").unwrap(), Duration::from_secs(5400));
    assert_eq!(parse_interval("daily").unwrap(), Duration::from_secs(86400));
    assert!(parse_interval("nope").is_err());
}
