# Immortal Agent

<video src="brag-output/brag.mp4" width="100%" controls poster="brag-output/brag.jpg"></video>

Immortal Agent is a small Go agent runtime that stays alive after a model finishes a response. It accepts work from long-running input loops, sends that work through an OpenAI-compatible chat-completions model with tools, persists conversation state, and then waits for the next event.

The current project has four primary input paths:

- **TUI Mode**: A high-performance terminal interface built with Bubble Tea for interactive usage.
- **WebSocket Web UI**: A browser-based chat interface with real-time tool call visibility.
- **Telegram polling**: When `TELEGRAM_BOT_TOKEN` is set, run a Telegram bot loop and answer messages in Telegram.
- **File polling**: Read tasks from `messages.txt`, process them, and append answers to `responses.txt`.

It is still intentionally small. There is no framework layer, no queue service, and no separate worker process.

## Motive

The main goal is to make an agent process that does not die after one final model response.

In many agent setups, a run starts with one input, the model thinks, calls tools if needed, emits a final response, and the run is over. After that final response, the model cannot wake itself back up. Something outside the run has to start a new run.

Immortal Agent keeps the outer process alive. One LLM/tool loop can finish, but the Go process keeps waiting for more input. A file write, Telegram message, web socket message, or internal scheduled task can wake the agent again.

## Architecture

`main.go` coordinates multiple goroutines:
1. **Event Bus**: Asynchronous channel handling (`utils.Event`) that routes inputs to the agent.
2. **runAgent**: The core orchestrator that manages SQLite persistence and the LLM tool-calling loop.
3. **TUI**: A Model-Update-View interface (`tui/`) for local interaction.
4. **WebSocket Server**: Browser-based chat UI with real-time tool call visibility.
5. **Telegram Bot**: Background polling for messaging and media handling.
6. **Schedulers**: Background tickers for both Telegram and local task execution.

### Real-time Tool Call Visibility

The agent provides real-time feedback during tool execution via a hook system:

- **Intermediate Messages**: When the model outputs content before tool calls, it's displayed immediately via `IntermediateHook` without clearing the thinking indicator.
- **Tool Call Logs**: Each tool execution broadcasts structured logs (`TOOL:name|||summary|||details`) via `PrintHook`.
- **Status Updates**: Tool status updates flow through `StatusHook`.

This works identically across all interfaces (TUI, WebSocket, Telegram).

## Provider

The active client is in `utils/openai.go`.

It uses `github.com/openai/openai-go/v3` with a configurable base URL and model:

```bash
./immortal --base-url https://openrouter.ai/api/v1 --model deepseek-v4-flash
```

Defaults:
- base URL: `https://openrouter.ai/api/v1`
- model: `deepseek-v4-flash`
- API key environment variable: `IMMORTAL_API_KEY`

## Quick Start

```bash
export IMMORTAL_API_KEY="..."

go build -o immortal
./immortal
```

By default, `./immortal` will start in **TUI mode** if a terminal is detected.

### Flags

| Flag | Description |
|------|-------------|
| `--base-url` | LLM API base URL (default: `https://openrouter.ai/api/v1`) |
| `--model` | LLM model name (default: `deepseek-v4-flash`) |
| `--tui` | Force TUI mode |
| `--no-tui` | Disable TUI mode (headless) |
| `--web` | Enable WebSocket web server on `:8080` |
| `--no-tg` | Disable Telegram bot |
| `--clear` | Clear all conversation history and exit |
| `--test` | Test mode — no TUI, no Telegram |

## TUI

The terminal UI runs on Bubble Tea and supports multiple persistent chats in addition to a modal command menu.

### Chats
- Chats are stored in the same `web_conversations` / `web_messages` tables as the Web UI, so terminal and browser surfaces see the same conversations.
- Each chat has its own history, draft, unread marker, and run state. Running chats continue in the background (different chats run in parallel) while you switch between them.
- Switching to a chat reloads its canonical history from SQLite and shows the current run state; live tool traces from time spent in another chat are not replayed.
- The legacy `default` conversation is migrated into the conversation list on first start.

### Slash commands
| Command | Action |
| --- | --- |
| `/menu` or `Ctrl+P` | Open the on-screen command menu |
| `/new [title]` | Create and switch to a new chat |
| `/chats` | Browse, switch, rename, or delete chats |
| `/rename [title]` | Rename the current chat |
| `/delete` | Delete the current chat (with confirmation) |
| `/clear` | Clear the current chat (refuses while it is running) |
| `/clear all` | Stop and clear all chats, leaving one fresh chat |
| `/model <name>` | Change the active model |
| `/memories` | List stored long-term memories |
| `/tasks` | List active background scheduled tasks |
| `/status` | Show system status and session stats |
| `/help` | Show all commands and keybindings |
| `/exit` or `/quit` | Exit |

### Menu and keys
- `Ctrl+P` opens a grouped modal menu with arrow/`j`/`k` navigation, `Enter` to select, and `Esc` to go back/close. It includes chat actions, model change, memories, scheduled tasks, status, help, and exit.
- `Esc` closes an open menu first. With no menu open it cancels only the active chat's run and drops its queued messages; other chats keep running.
- `Alt+Enter` inserts a newline, `↑`/`↓` navigates prompt history, and `PgUp`/`PgDn` scroll the conversation.
- Messages sent while the active chat is running are queued (bounded per-conversation queue) and start when the current run finishes.

## WebSocket Web UI

When `--web` is passed, the agent starts an HTTP server on `:8080` with a self-contained, embedded operator console.

### Features
- **Multi-conversation**: create, rename, search, delete, and clear conversations from the sidebar; each conversation keeps its own history in SQLite.
- **Live run view**: user messages, agent notes, tool calls, tool results, and the final reply stream in order. Each tool call is an expandable trace with arguments and output.
- **Run controls**: stop a running agent with the stop button or `Esc`; stopping cancels the active run (model request, bash process groups, HTTP tools, and sub-agents) and drops queued messages. Messages sent while a run is active are queued and start when the current run finishes.
- **Bounded per-conversation queue**: each conversation has its own worker and FIFO queue (up to 16 pending messages); conversations run in parallel while messages within one conversation stay serialized. Full queues return a `queue_error`.
- **Connection health**: the WebSocket uses ping/pong heartbeats and read/write deadlines; slow clients whose send buffer fills are disconnected so they can reconnect and resync.
- **Run inspector**: live telemetry (model, uptime, PID, connected clients, active runs, queued messages, run state) plus per-conversation activity and message/tool counts.
- **Markdown + export**: replies render headings, lists, tables, blockquotes, links, and code blocks with copy buttons; any conversation exports to Markdown via `/api/export?conversation_id=...`.
- **Resilient**: the UI reconnects automatically, reloads canonical history plus the current `run_state` (without replaying in-progress tool traces), drops messages whose queue entries were cleared, works on mobile, and uses no external CDN or font requests.

### Keyboard shortcuts
| Action | Shortcut |
| --- | --- |
| Send message | `Enter` |
| New line | `Shift+Enter` |
| New session | `Mod+Shift+O` |
| Find session | `Mod+K` |
| Stop active run | `Esc` |

### HTTP API
- `GET /api/conversations` — conversation list as JSON.
- `GET /api/status` — runtime telemetry (model, uptime, PID, clients, conversation count).
- `GET /api/export?conversation_id=<id>` — download a conversation as Markdown.

### Protocol

All WebSocket messages are JSON objects with a `type` field and a `conversation_id` where relevant. Client messages may include `conversation_id` to target a specific conversation.

**Client → Server:**
```json
{"type": "chat_message", "conversation_id": "...", "content": "your message"}
{"type": "create_conversation", "content": "optional title"}
{"type": "select_conversation", "conversation_id": "..."}
{"type": "rename_conversation", "conversation_id": "...", "content": "new title"}
{"type": "delete_conversation", "conversation_id": "..."}
{"type": "clear_conversation", "conversation_id": "..."}
{"type": "cancel_conversation", "conversation_id": "..."}
{"type": "list_conversations"}
```

**Server → Client:**
```json
{"type": "conversations", "conversations": [...]}
{"type": "history", "conversation_id": "...", "content": "[]"}   // JSON-encoded message history
{"type": "conversation_created|conversation_deleted|conversation_cleared|conversation_updated", "conversation_id": "...", "content": "..."}
{"type": "user", "conversation_id": "...", "id": "...", "content": "..."}
{"type": "intermediate", "conversation_id": "...", "content": "..."}
{"type": "tool_call", "conversation_id": "...", "id": "...", "tool": "...", "summary": "...", "details": "..."}
{"type": "tool_result", "conversation_id": "...", "id": "...", "tool": "...", "content": "..."}
{"type": "status", "conversation_id": "...", "content": "..."}
{"type": "run_state", "conversation_id": "...", "content": "running|idle", "queue_depth": 2}
{"type": "assistant", "conversation_id": "...", "content": "..."}
{"type": "error", "conversation_id": "...", "content": "..."}
{"type": "queue_error", "conversation_id": "...", "id": "...", "content": "..."}
{"type": "queue_cleared", "conversation_id": "...", "ids": ["..."]}
```

On connect and on reconnect the server sends `history` plus the current `run_state` for the selected conversation. In-progress tool traces are not replayed; clients rebuild the transcript from canonical history and then follow live events.

### Usage Examples

```bash
# Web UI only (headless)
./immortal --web --no-tui --no-tg

# Web + TUI simultaneously
./immortal --web

# Web + Telegram
./immortal --web --no-tui
```

## Telegram

Telegram support starts automatically when `TELEGRAM_BOT_TOKEN` is set.

Features:
- **Voice Transcription**: Voice messages are transcribed using Groq Whisper (`GROQ_API_KEY` required).
- **Media Tools**: The agent can send documents and images back via `send_document_over_telegram` and `send_image_over_telegram`.
- **Scheduled Tasks**: Ephemeral task firing with the `⏰` prefix.

## Persistent State

State is stored in SQLite at `~/.immortal-agent.db`. TUI and Web chats share `web_conversations` / `web_messages`; Telegram and background tasks use the `conversations` table partitioned by `channel` (for example `default` or `telegram:<chat_id>`). Long-term memories are stored in a separate `memories` table, indexed by content hash.

## Tools

### Core Tools
- `bash_tool`: Run local commands with 30s timeout. Non-interactive (new session, no controlling terminal or stdin); use `sudo -n` and configure `NOPASSWD` if privileged commands need a password.
- `spawn_agents`: Parallelize tasks using sub-agents.
- `web_search`: Search via Jina (`JINA_API_KEY` required).
- `url_fetch`: Read URL content via Jina.
- `mail`: Full AgentMail inbox management.

### Memory Tools
- `memory_add`: Store a fact or preference for long-term recall. Deduplicates by content.
- `memory_view`: List all stored memories.
- `memory_update`: Update an existing memory by ID.
- `memory_delete`: Remove a memory by ID.

### Scheduling Tools
- **Telegram**: `schedule_task`, `cancel_task`, `list_scheduled_tasks`.
- **Local**: `local_schedule_task`, `local_cancel_task`, `local_list_scheduled_tasks`.

## Files

```text
.
├── main.go              # Lifecycle, DB init, event routing
├── tui/                 # Bubble Tea TUI components and styling
│   ├── tui.go
│   ├── chats.go         # shared multi-chat state and event routing
│   ├── menu.go          # modal command menu and chat picker
│   ├── commands.go      # slash commands and prompt submission
│   ├── styles.go
│   ├── tui_test.go
│   ├── multichat_test.go
│   ├── intermediate_test.go
│   └── full_flow_test.go
└── utils/
    ├── db.go            # SQLite conversation persistence
    ├── openai.go        # Tool schemas and LLM loop
    ├── telegram.go      # Bot logic and voice transcription
    ├── tool_mail.go     # AgentMail integration
    ├── tools_manager.go # Tool dispatcher
    ├── local_scheduler.go # Background local task manager
    ├── scheduler.go     # Telegram task manager
    ├── memory.go        # Long-term memory (SQLite)
    ├── events.go        # Event types and channels
    ├── groq.go          # Groq API client (voice, chat)
    ├── hooks.go         # Debug/print/intermediate hooks
    ├── webserver.go     # WebSocket server and embedded UI
    └── intermediate_demo_test.go
```

## Requirements

- Go `1.25.10`
- `IMMORTAL_API_KEY`
- Bash
- Optional: `TELEGRAM_BOT_TOKEN`, `GROQ_API_KEY`, `JINA_API_KEY`, `AGENT_MAIL_API_KEY`.

## License

MIT.
