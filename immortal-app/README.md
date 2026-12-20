# Immortal Agent (Rust + GPUI desktop app)

A native desktop port of the Go Immortal Agent. It keeps the same agent
workflow, SQLite state, tools, memories, scheduling, Telegram integration and
OpenAI-compatible model loop, but runs as a single GPUI application window
instead of a TUI/web server.

## Features

- **Native GPUI desktop UI** — compact modern workspace with a sidebar for
  multi-chat management, empty-state prompt suggestions, transcript with
  collapsible tool calls/results, queued messages, Stop/cancel, memories panel,
  scheduled tasks panel, and model/API settings panel.
- **Rendered markdown** — assistant messages render CommonMark/GFM natively in
  GPUI: headings, bold/italic/strikethrough, inline code, fenced code blocks
  with language labels, ordered/unordered/task lists, blockquotes, tables,
  horizontal rules, and links.
- **OpenAI-compatible agent loop** — defaults to
  `https://openrouter.ai/api/v1` and model `deepseek-v4-flash`, with
  `reasoning_effort = "medium"` and parallel tool calls.
- **Persistent SQLite state** — same database file as the Go app
  (`~/.immortal-agent.db`), tables `web_conversations`, `web_messages`,
  `conversations`, and `memories`. Existing chats are imported/displayed.
- **Per-conversation FIFO queue** — messages sent while the agent is busy are
  queued (up to 16); Stop cancels the active run and drops the queue.
- **Tools**
  - `bash_tool` — non-interactive shell commands, 30 s timeout, 100 KB output
    cap, process-group kill on Unix / tree kill on Windows, no TTY/stdin.
  - `spawn_agents` — parallel sub-agents with their own fresh conversation.
  - `web_search` / `url_fetch` — Jina Search and Jina Reader (`JINA_API_KEY`).
  - `mail` — AgentMail inbox/thread actions (`AGENT_MAIL_API_KEY`, `INBOX_NAME`).
  - `memory_add` / `memory_view` / `memory_update` / `memory_delete` —
    SHA-256 content-addressed long-term memories.
  - `local_schedule_task` / `local_cancel_task` /
    `local_list_scheduled_tasks` — one-shot and repeating local timers that
    fire as `⏰ ...` turns.
  - Telegram tools: `schedule_task`, `cancel_task`, `list_scheduled_tasks`,
    `send_document_over_telegram`, `send_image_over_telegram`.
- **Telegram bot** — polling, `/start`, `/help`, `/clear`, reply-to context,
  and voice-message transcription through Groq
  (`TELEGRAM_BOT_TOKEN`, `GROQ_API_KEY`). Starts only when
  `TELEGRAM_BOT_TOKEN` is set and `--no-tg` is not passed.

## Requirements

- Rust `1.100.1` (pinned in `rust-toolchain.toml`; needed because
  `gpui-macros 0.3.0` uses `trim_prefix`, stabilized later than 1.97).
- Platform requirements for GPUI:
  - **Linux**: a Wayland or X11 session plus the usual GPUI Linux build
    dependencies (Vulkan/wgpu, X11 or Wayland client development libraries,
    `libxkbcommon`, fontconfig, etc.).
  - **Windows**: MSVC Rust toolchain (`x86_64-pc-windows-msvc`).
  - **macOS**: Xcode command line tools / Metal-capable macOS.

## Build and run

The GPUI backend is selected natively by `gpui_platform`, so build the app on
the target operating system.

On Linux the app prefers the X11 backend (including XWayland) whenever
`DISPLAY` is set, and uses Wayland when only `WAYLAND_DISPLAY` is available.
Set `IMMORTAL_WAYLAND=1` to force Wayland when both are available. The
repository vendors a small patch to `gpui_platform_linux` 0.3.0
(`vendor/gpui_platform_linux`) so compositors that send keyboard events before
the keymap event no longer trigger a panic. On X11 the app also defaults to a
1.0 UI scale unless `Xft.dpi` is configured, avoiding overly zoomed-in layouts
on 1080p laptop panels; set `GPUI_X11_SCALE_FACTOR=randr` or a numeric value
such as `2` for HiDPI displays.

```sh
cd immortal-app

# Linux (produces target/release/immortal-app)
cargo build --release
./target/release/immortal-app

# Windows (produces target\release\immortal-app.exe)
cargo build --release
.\target\release\immortal-app.exe

# macOS (produces target/release/immortal-app)
cargo build --release
./target/release/immortal-app
```

To create a minimal macOS `.app` bundle from the release binary:

```sh
mkdir -p Immortal.app/Contents/MacOS
cp target/release/immortal-app Immortal.app/Contents/MacOS/immortal-app
cat > Immortal.app/Contents/Info.plist <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
 "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleExecutable</key><string>immortal-app</string>
  <key>CFBundleIdentifier</key><string>dev.immortal.agent</string>
  <key>CFBundleName</key><string>Immortal Agent</string>
  <key>CFBundlePackageType</key><string>APPL</string>
</dict></plist>
PLIST
open Immortal.app
```

## Environment variables

| Variable | Purpose |
| --- | --- |
| `IMMORTAL_API_KEY` | API key for the OpenAI-compatible LLM endpoint (also editable in Settings). |
| `JINA_API_KEY` | Required for `web_search` and `url_fetch`. |
| `TELEGRAM_BOT_TOKEN` | Optional Telegram bot token; enables the bot on startup. |
| `GROQ_API_KEY` | Optional Groq key for Telegram voice transcription. |
| `AGENT_MAIL_API_KEY` | Optional AgentMail API key for the `mail` tool. |
| `INBOX_NAME` | Optional AgentMail inbox name for the `mail` tool. |
| `IMMORTAL_WAYLAND` | Set to `1` on Linux to force the Wayland backend instead of X11. |
| `GPUI_X11_SCALE_FACTOR` | X11 scale override: a number (e.g. `2`) or `randr` for DPI auto-detection. Defaults to `1.0` when unset and no `Xft.dpi` is set. |

## Command-line flags

```text
immortal-app [OPTIONS]

--base-url <URL>   LLM API base URL (default: https://openrouter.ai/api/v1)
--model <MODEL>    LLM model name (default: deepseek-v4-flash)
--no-tg            disable the Telegram bot even if TELEGRAM_BOT_TOKEN is set
--clear            clear all conversation history and exit
-h, --help         show help
```

## Data

State lives in `~/.immortal-agent.db`, matching the Go application. Telegram
and legacy background conversations use `conversations` partitioned by channel
(`telegram:<chat_id>`, `default`); the desktop chats use
`web_conversations` / `web_messages`. The Settings panel edits the model,
base URL and API key in memory for the current session.

## Tests

```sh
cargo test
```

The test suite covers markdown parsing, memory deduplication, interval
parsing, and a full mock-server agent turn with a real `bash_tool` call and
SQLite persistence.

## Module layout

```text
src/main.rs       entrypoint, CLI flags, tokio runtime, Telegram startup
src/ui.rs         GPUI views, event pump, chat/memories/tasks/settings panels
src/markdown.rs   CommonMark/GFM parser and native GPUI markdown renderer
src/theme.rs      shared color tokens for the compact desktop theme
src/runtime.rs    agent turn loop, queue manager, cancellation, events, Telegram send
src/models.rs     message/tool schemas, system prompts, tool definitions, UI events
src/db.rs         SQLite schema, chat/message/memory persistence
src/tools.rs      all tool implementations
src/scheduler.rs  local/Telegram timer scheduler and interval parser
src/telegram.rs   Telegram polling bot, commands, voice transcription
src/tests.rs      unit/integration tests
vendor/           patched gpui_platform_linux for safe Wayland keyboard handling
```
