use std::sync::Arc;
use std::time::Duration;

use gpui::{
    AnyElement, App, Bounds, ClipboardItem, Context, FocusHandle, Focusable, FontWeight,
    KeyDownEvent, MouseButton, ScrollHandle, SharedString, Window, WindowBounds, WindowOptions,
    div, prelude::*, px, rgb, size,
};

use crate::markdown::{CopyHandler, markdown_view};
use crate::models::{EntryKind, MemoryRecord, TranscriptEntry, UiEvent, WebConversation};
use crate::runtime::{AgentRuntime, Config};
use crate::scheduler::{ScheduledTaskInfo, format_duration};
use crate::theme::*;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Panel {
    None,
    Memories,
    Tasks,
    Settings,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum InputTarget {
    Chat,
    Model,
    BaseUrl,
    ApiKey,
    Rename,
}

pub struct AppView {
    runtime: Arc<AgentRuntime>,
    focus_handle: FocusHandle,

    conversations: Vec<WebConversation>,
    active_id: Option<String>,
    entries: Vec<TranscriptEntry>,
    running: bool,
    queue_depth: usize,
    status: Option<String>,

    input: String,
    input_target: InputTarget,
    error_banner: Option<String>,

    panel: Panel,
    memories: Vec<MemoryRecord>,
    tasks: Vec<(bool, ScheduledTaskInfo)>,

    settings_model: String,
    settings_base_url: String,
    settings_api_key: String,
    rename_input: String,
    renaming_id: Option<String>,

    caret_on: bool,
    copied_entry: Option<usize>,

    transcript_scroll: ScrollHandle,
    sidebar_scroll: ScrollHandle,
    panel_scroll: ScrollHandle,
}

impl Focusable for AppView {
    fn focus_handle(&self, _cx: &App) -> FocusHandle {
        self.focus_handle.clone()
    }
}

impl AppView {
    fn new(
        runtime: Arc<AgentRuntime>,
        mut event_rx: async_channel::Receiver<UiEvent>,
        cx: &mut Context<Self>,
    ) -> Self {
        let cfg = runtime.config_snapshot();
        let conversations = runtime.db.list_web_conversations().unwrap_or_default();
        let active_id = conversations.first().map(|c| c.id.clone());
        let entries = active_id
            .as_deref()
            .map(|id| runtime.load_transcript(id))
            .unwrap_or_default();
        let (running, queue_depth) = active_id
            .as_deref()
            .map(|id| runtime.state(id))
            .unwrap_or((false, 0));
        let memories = runtime.db.list_memories().unwrap_or_default();
        let mut tasks = Vec::new();
        for t in runtime.local_scheduler.list(None) {
            tasks.push((false, t));
        }
        for t in runtime.telegram_scheduler.list(None) {
            tasks.push((true, t));
        }

        let view = Self {
            runtime: Arc::clone(&runtime),
            focus_handle: cx.focus_handle(),
            conversations,
            active_id,
            entries,
            running,
            queue_depth,
            status: None,
            input: String::new(),
            input_target: InputTarget::Chat,
            error_banner: None,
            panel: Panel::None,
            memories,
            tasks,
            settings_model: cfg.model,
            settings_base_url: cfg.base_url,
            settings_api_key: cfg.api_key,
            rename_input: String::new(),
            renaming_id: None,
            caret_on: true,
            copied_entry: None,
            transcript_scroll: ScrollHandle::new(),
            sidebar_scroll: ScrollHandle::new(),
            panel_scroll: ScrollHandle::new(),
        };
        let _ = &mut event_rx;

        // Event pump: bridge the tokio runtime into the GPUI foreground thread.
        cx.spawn(async move |this, cx| {
            while let Ok(event) = event_rx.recv().await {
                let updated = this.update(cx, |view, cx| {
                    view.handle_event(event);
                    cx.notify();
                });
                if updated.is_err() {
                    break;
                }
            }
        })
        .detach();

        // Blink the text caret about twice per second.
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor()
                    .timer(Duration::from_millis(530))
                    .await;
                let updated = this.update(cx, |view, cx| {
                    view.caret_on = !view.caret_on;
                    cx.notify();
                });
                if updated.is_err() {
                    break;
                }
            }
        })
        .detach();

        view
    }

    fn handle_event(&mut self, event: UiEvent) {
        match event {
            UiEvent::ConversationsChanged => {
                self.reload_conversations();
            }
            UiEvent::ConversationCreated { id, .. } => {
                self.reload_conversations();
                if self.active_id.is_none() {
                    self.open_conversation(&id);
                }
            }
            UiEvent::ConversationUpdated { id, title } => {
                if let Some(c) = self.conversations.iter_mut().find(|c| c.id == id) {
                    c.title = title;
                } else {
                    self.reload_conversations();
                }
            }
            UiEvent::ConversationDeleted { id } => {
                if self.active_id.as_deref() == Some(id.as_str()) {
                    self.active_id = None;
                    self.entries.clear();
                    self.running = false;
                    self.queue_depth = 0;
                    self.status = None;
                }
                self.reload_conversations();
                if self.active_id.is_none() {
                    if let Some(first) = self.conversations.first().cloned() {
                        self.open_conversation(&first.id);
                    }
                }
            }
            UiEvent::ConversationCleared { id } => {
                if self.active_id.as_deref() == Some(id.as_str()) {
                    self.entries.clear();
                    self.scroll_to_bottom();
                }
            }
            UiEvent::User {
                conversation_id,
                id,
                content,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    let mut entry = TranscriptEntry::simple(EntryKind::User, content);
                    entry.id = Some(id);
                    self.entries.push(entry);
                    self.status = None;
                    self.scroll_to_bottom();
                }
            }
            UiEvent::Intermediate {
                conversation_id,
                content,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str())
                    && !content.trim().is_empty()
                {
                    self.entries
                        .push(TranscriptEntry::simple(EntryKind::Intermediate, content));
                    self.scroll_to_bottom();
                }
            }
            UiEvent::ToolCall {
                conversation_id,
                id,
                tool,
                summary,
                details,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    self.entries
                        .push(TranscriptEntry::tool_call(id, tool, summary, details));
                    self.scroll_to_bottom();
                }
            }
            UiEvent::ToolResult {
                conversation_id,
                id,
                tool,
                content,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    self.entries
                        .push(TranscriptEntry::tool_result(id, tool, content));
                    self.scroll_to_bottom();
                }
            }
            UiEvent::Status {
                conversation_id,
                content,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    if content == "Run cancelled." {
                        self.status = None;
                    } else {
                        self.status = Some(content);
                    }
                }
            }
            UiEvent::RunState {
                conversation_id,
                running,
                queue_depth,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    self.running = running;
                    self.queue_depth = queue_depth;
                }
            }
            UiEvent::Assistant {
                conversation_id,
                content,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    let ephemeral = self
                        .entries
                        .iter()
                        .rev()
                        .find(|e| matches!(e.kind, EntryKind::User))
                        .map(|e| e.text.starts_with("⏰ "))
                        .unwrap_or(false);
                    if ephemeral {
                        if !content.trim().is_empty() {
                            self.entries
                                .push(TranscriptEntry::simple(EntryKind::Assistant, content));
                        }
                    } else {
                        // The runtime persists the whole turn before emitting Assistant.
                        // Reloading keeps the view correct even if the user switched away
                        // while tool calls were streaming.
                        self.entries = self.runtime.load_transcript(&conversation_id);
                    }
                    self.status = None;
                    self.scroll_to_bottom();
                }
            }
            UiEvent::Error {
                conversation_id,
                content,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    self.entries
                        .push(TranscriptEntry::simple(EntryKind::Error, content));
                    self.status = None;
                    self.scroll_to_bottom();
                }
            }
            UiEvent::QueueCleared {
                conversation_id,
                ids,
            } => {
                if self.active_id.as_deref() == Some(conversation_id.as_str()) {
                    self.entries.retain(|entry| {
                        entry
                            .id
                            .as_ref()
                            .map(|id| !ids.contains(id))
                            .unwrap_or(true)
                    });
                }
            }
            UiEvent::MemoriesChanged => {
                self.memories = self.runtime.db.list_memories().unwrap_or_default();
            }
            UiEvent::TasksChanged => {
                self.reload_tasks();
            }
            UiEvent::ModelChanged { model } => {
                self.settings_model = model;
            }
            UiEvent::Debug { message } => {
                eprintln!("[debug] {message}");
            }
        }
    }

    fn reload_conversations(&mut self) {
        self.conversations = self.runtime.db.list_web_conversations().unwrap_or_default();
        if let Some(active) = &self.active_id {
            if !self.conversations.iter().any(|c| &c.id == active) {
                self.active_id = None;
            }
        }
        if self.active_id.is_none() {
            if let Some(first) = self.conversations.first().cloned() {
                self.open_conversation(&first.id);
            }
        }
    }

    fn reload_tasks(&mut self) {
        let mut tasks = Vec::new();
        for t in self.runtime.local_scheduler.list(None) {
            tasks.push((false, t));
        }
        for t in self.runtime.telegram_scheduler.list(None) {
            tasks.push((true, t));
        }
        self.tasks = tasks;
    }

    fn open_conversation(&mut self, id: &str) {
        self.active_id = Some(id.to_string());
        self.entries = self.runtime.load_transcript(id);
        let (running, queue_depth) = self.runtime.state(id);
        self.running = running;
        self.queue_depth = queue_depth;
        self.status = None;
        self.copied_entry = None;
        self.transcript_scroll.scroll_to_bottom();
    }

    fn scroll_to_bottom(&self) {
        self.transcript_scroll.scroll_to_bottom();
    }

    fn target_mut(&mut self) -> &mut String {
        match self.input_target {
            InputTarget::Chat => &mut self.input,
            InputTarget::Model => &mut self.settings_model,
            InputTarget::BaseUrl => &mut self.settings_base_url,
            InputTarget::ApiKey => &mut self.settings_api_key,
            InputTarget::Rename => &mut self.rename_input,
        }
    }

    fn on_key_down(&mut self, event: &KeyDownEvent, _window: &mut Window, cx: &mut Context<Self>) {
        let ks = &event.keystroke;
        let mods = ks.modifiers;
        let command = mods.control || mods.platform;

        if command && ks.key.eq_ignore_ascii_case("v") {
            if let Some(text) = cx.read_from_clipboard().and_then(|item| item.text()) {
                let normalized = text.replace("\r\n", "\n");
                self.target_mut().push_str(&normalized);
                self.caret_on = true;
            }
            cx.notify();
            return;
        }
        if command && ks.key.eq_ignore_ascii_case("u") {
            self.target_mut().clear();
            self.caret_on = true;
            cx.notify();
            return;
        }
        if command || mods.alt {
            return;
        }

        match ks.key.as_str() {
            "enter" => {
                if self.input_target == InputTarget::Chat {
                    if mods.shift {
                        self.input.push('\n');
                        self.caret_on = true;
                    } else {
                        self.submit(cx);
                    }
                    cx.notify();
                } else if self.input_target == InputTarget::Rename {
                    self.commit_rename(cx);
                }
                return;
            }
            "backspace" => {
                self.target_mut().pop();
                self.caret_on = true;
                cx.notify();
                return;
            }
            "escape" => {
                if self.input_target == InputTarget::Rename {
                    self.cancel_rename(cx);
                } else if self.panel != Panel::None {
                    self.panel = Panel::None;
                    cx.notify();
                }
                return;
            }
            "tab" => {
                if self.input_target == InputTarget::Chat {
                    self.input.push_str("  ");
                    self.caret_on = true;
                    cx.notify();
                }
                return;
            }
            _ => {}
        }

        if let Some(key_char) = &ks.key_char {
            if !key_char.is_empty() && !key_char.chars().any(|c| c.is_control()) {
                self.target_mut().push_str(key_char);
                self.caret_on = true;
                cx.notify();
            }
        }
    }

    fn submit(&mut self, cx: &mut Context<Self>) {
        let Some(active_id) = self.active_id.clone() else {
            self.error_banner = Some("Create a chat first.".into());
            return;
        };
        let text = self.input.trim().to_string();
        if text.is_empty() {
            return;
        }
        match self.runtime.enqueue(&active_id, &text) {
            Ok(_) => {
                self.input.clear();
                self.caret_on = true;
                self.error_banner = None;
                self.input_target = InputTarget::Chat;
            }
            Err(err) => {
                self.error_banner = Some(err);
            }
        }
        cx.notify();
    }

    fn new_chat(&mut self, cx: &mut Context<Self>) {
        let runtime = Arc::clone(&self.runtime);
        match self.runtime.block_on(runtime.create_conversation("")) {
            Ok(conv) => {
                self.reload_conversations();
                self.open_conversation(&conv.id);
                self.panel = Panel::None;
                self.error_banner = None;
            }
            Err(err) => {
                self.error_banner = Some(format!("Failed to create chat: {err}"));
            }
        }
        cx.notify();
    }

    fn delete_chat(&mut self, id: String) {
        let runtime = Arc::clone(&self.runtime);
        let task_runtime = Arc::clone(&runtime);
        runtime.spawn(async move {
            if let Err(err) = task_runtime.delete_conversation(&id).await {
                eprintln!("[ui] delete chat failed: {err}");
            }
        });
    }

    fn clear_chat(&mut self, cx: &mut Context<Self>) {
        let Some(id) = self.active_id.clone() else {
            return;
        };
        let runtime = Arc::clone(&self.runtime);
        match self.runtime.block_on(runtime.clear_conversation(&id)) {
            Ok(()) => {
                self.entries.clear();
                self.status = None;
                self.error_banner = None;
            }
            Err(err) => {
                self.error_banner = Some(err.to_string());
            }
        }
        cx.notify();
    }

    fn stop_chat(&mut self, cx: &mut Context<Self>) {
        if let Some(id) = &self.active_id {
            self.runtime.cancel_conversation(id);
        }
        cx.notify();
    }

    fn save_settings(&mut self, cx: &mut Context<Self>) {
        let model = self.settings_model.trim().to_string();
        if model.is_empty() {
            self.error_banner = Some("Model cannot be empty.".into());
            cx.notify();
            return;
        }
        let base_url = self.settings_base_url.trim().to_string();
        let base_url = if base_url.is_empty() {
            "https://openrouter.ai/api/v1".to_string()
        } else {
            base_url
        };
        let cfg = Config {
            base_url: base_url.clone(),
            model,
            api_key: self.settings_api_key.trim().to_string(),
        };
        self.runtime.set_config(cfg);
        self.settings_base_url = base_url;
        self.error_banner = None;
        self.input_target = InputTarget::Chat;
        cx.notify();
    }

    fn start_rename(&mut self, cx: &mut Context<Self>) {
        let Some(id) = self.active_id.clone() else {
            return;
        };
        let Some(conv) = self.conversations.iter().find(|c| c.id == id) else {
            return;
        };
        self.rename_input = conv.title.clone();
        self.renaming_id = Some(id);
        self.input_target = InputTarget::Rename;
        self.error_banner = None;
        cx.notify();
    }

    fn commit_rename(&mut self, cx: &mut Context<Self>) {
        let Some(id) = self.renaming_id.clone() else {
            self.input_target = InputTarget::Chat;
            return;
        };
        let title = self.rename_input.trim().to_string();
        if title.is_empty() {
            self.error_banner = Some("Title cannot be empty.".into());
            cx.notify();
            return;
        }
        match self.runtime.rename_conversation(&id, &title) {
            Ok(()) => {
                self.renaming_id = None;
                self.input_target = InputTarget::Chat;
                self.error_banner = None;
            }
            Err(err) => {
                self.error_banner = Some(format!("Failed to rename chat: {err}"));
            }
        }
        cx.notify();
    }

    fn cancel_rename(&mut self, cx: &mut Context<Self>) {
        self.renaming_id = None;
        self.rename_input.clear();
        self.input_target = InputTarget::Chat;
        self.error_banner = None;
        cx.notify();
    }

    fn toggle_panel(&mut self, panel: Panel, cx: &mut Context<Self>) {
        self.panel = if self.panel == panel {
            Panel::None
        } else {
            panel
        };
        self.input_target = InputTarget::Chat;
        if self.panel == Panel::Memories {
            self.memories = self.runtime.db.list_memories().unwrap_or_default();
        } else if self.panel == Panel::Tasks {
            self.reload_tasks();
        }
        cx.notify();
    }

    fn delete_memory(&mut self, id: String, cx: &mut Context<Self>) {
        match self.runtime.db.delete_memory(&id) {
            Ok(()) => {
                self.memories = self.runtime.db.list_memories().unwrap_or_default();
                self.runtime.emit(UiEvent::MemoriesChanged);
            }
            Err(err) => {
                self.error_banner = Some(err.to_string());
            }
        }
        cx.notify();
    }

    fn cancel_task(&mut self, is_telegram: bool, id: String, cx: &mut Context<Self>) {
        let result = if is_telegram {
            self.runtime.telegram_scheduler.cancel(&id)
        } else {
            self.runtime.local_scheduler.cancel(&id)
        };
        if let Err(err) = result {
            self.error_banner = Some(err.to_string());
        }
        self.reload_tasks();
        self.runtime.emit(UiEvent::TasksChanged);
        cx.notify();
    }

    fn copy_entry(&mut self, idx: usize, text: String, cx: &mut Context<Self>) {
        cx.write_to_clipboard(ClipboardItem::new_string(text));
        self.copied_entry = Some(idx);
        cx.notify();
        cx.spawn(async move |this, cx| {
            cx.background_executor()
                .timer(Duration::from_millis(1400))
                .await;
            let _ = this.update(cx, |view, cx| {
                if view.copied_entry == Some(idx) {
                    view.copied_entry = None;
                    cx.notify();
                }
            });
        })
        .detach();
    }

    fn render_sidebar(&self, cx: &mut Context<Self>) -> AnyElement {
        let chat_items = self.conversations.iter().enumerate().map(|(idx, conv)| {
            let id = conv.id.clone();
            let delete_id = conv.id.clone();
            let is_active = self.active_id.as_deref() == Some(conv.id.as_str());
            div()
                .id(("conv-row", idx))
                .flex()
                .flex_row()
                .items_center()
                .gap(px(6.))
                .w_full()
                .h(px(30.))
                .px(px(7.))
                .rounded(px(7.))
                .bg(if is_active { rgb(BG_ACTIVE) } else { rgb(BG_SIDEBAR) })
                .hover(|s| s.bg(rgb(if is_active { BG_ACTIVE } else { BG_CARD })))
                .cursor_pointer()
                .on_click(cx.listener(move |this, _, _window, cx| {
                    this.open_conversation(&id);
                    this.input_target = InputTarget::Chat;
                    cx.notify();
                }))
                .child(
                    div()
                        .w(px(2.))
                        .h(px(13.))
                        .flex_shrink_0()
                        .rounded_full()
                        .bg(if is_active { rgb(ACCENT) } else { rgb(BG_SIDEBAR) }),
                )
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .truncate()
                        .text_size(px(12.))
                        .line_height(px(17.))
                        .font_weight(if is_active {
                            FontWeight::MEDIUM
                        } else {
                            FontWeight::NORMAL
                        })
                        .text_color(rgb(if is_active { TEXT } else { TEXT_SOFT }))
                        .child(conv.title.clone()),
                )
                .child(
                    div()
                        .id(("conv-del", idx))
                        .flex_shrink_0()
                        .size(px(18.))
                        .flex()
                        .items_center()
                        .justify_center()
                        .rounded(px(5.))
                        .text_size(px(11.))
                        .line_height(px(14.))
                        .text_color(rgb(TEXT_DIM))
                        .hover(|s| s.bg(rgb(RED_BG)).text_color(rgb(RED)))
                        .cursor_pointer()
                        .on_click(cx.listener(move |this, _, _window, cx| {
                            cx.stop_propagation();
                            this.delete_chat(delete_id.clone());
                            cx.notify();
                        }))
                        .child("×"),
                )
                .into_any_element()
        });

        let chat_list = if self.conversations.is_empty() {
            div()
                .px(px(8.))
                .py(px(6.))
                .text_size(px(11.))
                .text_color(rgb(TEXT_DIM))
                .child("No chats yet")
                .into_any_element()
        } else {
            div()
                .flex()
                .flex_col()
                .gap(px(2.))
                .children(chat_items)
                .into_any_element()
        };

        let nav_button =
            |glyph: &'static str, label: &'static str, target: Panel, active: bool, cx: &mut Context<Self>| {
                div()
                    .id(format!("nav-{label}"))
                    .flex()
                    .flex_row()
                    .items_center()
                    .gap(px(8.))
                    .w_full()
                    .h(px(30.))
                    .px(px(8.))
                    .rounded(px(7.))
                    .bg(if active { rgb(BG_CARD) } else { rgb(BG_SIDEBAR) })
                    .hover(|s| s.bg(rgb(BG_CARD)).text_color(rgb(TEXT)))
                    .cursor_pointer()
                    .on_click(cx.listener(move |this, _, _window, cx| {
                        this.toggle_panel(target, cx);
                    }))
                    .child(
                        div()
                            .w(px(14.))
                            .text_center()
                            .text_size(px(11.))
                            .line_height(px(16.))
                            .text_color(rgb(if active { ACCENT } else { TEXT_DIM }))
                            .child(glyph),
                    )
                    .child(
                        div()
                            .text_size(px(12.))
                            .line_height(px(17.))
                            .text_color(rgb(if active { TEXT } else { TEXT_MUTED }))
                            .child(label),
                    )
                    .into_any_element()
            };

        div()
            .flex()
            .flex_col()
            .w(px(232.))
            .h_full()
            .flex_shrink_0()
            .bg(rgb(BG_SIDEBAR))
            .border_r_1()
            .border_color(rgb(BORDER_SOFT))
            .child(
                div()
                    .flex()
                    .flex_col()
                    .gap(px(11.))
                    .px(px(12.))
                    .pt(px(14.))
                    .pb(px(11.))
                    .child(
                        div()
                            .flex()
                            .flex_row()
                            .items_center()
                            .gap(px(9.))
                            .child(
                                div()
                                    .size(px(24.))
                                    .flex()
                                    .items_center()
                                    .justify_center()
                                    .rounded(px(7.))
                                    .bg(rgb(ACCENT))
                                    .text_size(px(13.))
                                    .line_height(px(16.))
                                    .font_weight(FontWeight::BOLD)
                                    .text_color(rgb(ACCENT_INK))
                                    .child("I"),
                            )
                            .child(
                                div()
                                    .flex()
                                    .flex_col()
                                    .gap(px(1.))
                                    .child(
                                        div()
                                            .text_size(px(13.5))
                                            .line_height(px(17.))
                                            .font_weight(FontWeight::SEMIBOLD)
                                            .text_color(rgb(TEXT))
                                            .child("Immortal"),
                                    )
                                    .child(
                                        div()
                                            .text_size(px(10.))
                                            .line_height(px(13.))
                                            .text_color(rgb(TEXT_DIM))
                                            .child("local agent workspace"),
                                    ),
                            ),
                    )
                    .child(
                        div()
                            .id("new-chat")
                            .flex()
                            .flex_row()
                            .items_center()
                            .justify_center()
                            .gap(px(6.))
                            .w_full()
                            .h(px(30.))
                            .rounded(px(7.))
                            .bg(rgb(ACCENT))
                            .hover(|s| s.bg(rgb(ACCENT_STRONG)))
                            .cursor_pointer()
                            .on_click(cx.listener(|this, _, _window, cx| {
                                this.new_chat(cx);
                            }))
                            .child(
                                div()
                                    .text_size(px(14.))
                                    .line_height(px(14.))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(rgb(ACCENT_INK))
                                    .child("+"),
                            )
                            .child(
                                div()
                                    .text_size(px(12.))
                                    .line_height(px(16.))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(rgb(ACCENT_INK))
                                    .child("New chat"),
                            ),
                    ),
            )
            .child(
                div()
                    .flex()
                    .flex_row()
                    .items_center()
                    .justify_between()
                    .px(px(14.))
                    .pt(px(4.))
                    .pb(px(5.))
                    .child(
                        div()
                            .text_size(px(9.5))
                            .line_height(px(13.))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(rgb(TEXT_DIM))
                            .child("CHATS"),
                    )
                    .child(
                        div()
                            .text_size(px(9.5))
                            .line_height(px(13.))
                            .font_family("monospace")
                            .text_color(rgb(TEXT_DIM))
                            .child(self.conversations.len().to_string()),
                    ),
            )
            .child(
                div()
                    .id("conv-scroll")
                    .flex_1()
                    .min_h_0()
                    .w_full()
                    .overflow_y_scroll()
                    .track_scroll(&self.sidebar_scroll)
                    .px(px(8.))
                    .pb(px(8.))
                    .child(chat_list),
            )
            .child(
                div()
                    .flex()
                    .flex_col()
                    .gap(px(2.))
                    .p(px(8.))
                    .border_t_1()
                    .border_color(rgb(BORDER_SOFT))
                    .child(nav_button(
                        "✦",
                        "Memories",
                        Panel::Memories,
                        self.panel == Panel::Memories,
                        cx,
                    ))
                    .child(nav_button(
                        "◷",
                        "Scheduled tasks",
                        Panel::Tasks,
                        self.panel == Panel::Tasks,
                        cx,
                    ))
                    .child(nav_button(
                        "⚙",
                        "Settings",
                        Panel::Settings,
                        self.panel == Panel::Settings,
                        cx,
                    )),
            )
            .into_any_element()
    }

    fn render_header(&self, cx: &mut Context<Self>) -> AnyElement {
        let title = self
            .active_id
            .as_ref()
            .and_then(|id| self.conversations.iter().find(|c| &c.id == id))
            .map(|c| c.title.clone())
            .unwrap_or_else(|| "No chat".to_string());
        let model = self.runtime.config_snapshot().model;
        let has_key = !self.runtime.config_snapshot().api_key.trim().is_empty();

        let (status_color, status_label) = if self.running {
            (
                AMBER,
                if self.queue_depth > 0 {
                    format!("Working · {} queued", self.queue_depth)
                } else {
                    "Working".to_string()
                },
            )
        } else {
            (GREEN, "Idle".to_string())
        };

        let ghost = |label: &'static str| {
            div()
                .h(px(24.))
                .px(px(8.))
                .flex()
                .items_center()
                .rounded(px(6.))
                .border_1()
                .border_color(rgb(BORDER_SOFT))
                .bg(rgb(BG))
                .text_size(px(11.))
                .line_height(px(15.))
                .text_color(rgb(TEXT_MUTED))
                .hover(|s| s.bg(rgb(BG_CARD)).border_color(rgb(BORDER)).text_color(rgb(TEXT)))
                .cursor_pointer()
                .child(label)
        };

        div()
            .flex()
            .flex_row()
            .items_center()
            .justify_between()
            .gap(px(12.))
            .h(px(46.))
            .flex_shrink_0()
            .px(px(18.))
            .border_b_1()
            .border_color(rgb(BORDER_SOFT))
            .bg(rgb(BG))
            .child(
                div()
                    .flex()
                    .flex_row()
                    .items_center()
                    .gap(px(8.))
                    .flex_1()
                    .min_w_0()
                    .child(if self.renaming_id.is_some() {
                        div()
                            .flex()
                            .flex_row()
                            .items_center()
                            .gap(px(6.))
                            .min_w_0()
                            .child(
                                div()
                                    .id("rename-input")
                                    .flex_1()
                                    .min_w_0()
                                    .max_w(px(340.))
                                    .h(px(27.))
                                    .px(px(8.))
                                    .flex()
                                    .items_center()
                                    .rounded(px(6.))
                                    .bg(rgb(BG_INPUT))
                                    .border_1()
                                    .border_color(rgb(ACCENT))
                                    .text_size(px(12.))
                                    .line_height(px(17.))
                                    .text_color(rgb(TEXT))
                                    .truncate()
                                    .child(format!(
                                        "{}{}",
                                        self.rename_input,
                                        if self.caret_on { "▌" } else { "" }
                                    )),
                            )
                            .child(
                                div()
                                    .id("rename-save")
                                    .h(px(27.))
                                    .px(px(10.))
                                    .flex()
                                    .items_center()
                                    .rounded(px(6.))
                                    .bg(rgb(ACCENT))
                                    .text_size(px(11.))
                                    .line_height(px(15.))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(rgb(ACCENT_INK))
                                    .hover(|s| s.bg(rgb(ACCENT_STRONG)))
                                    .cursor_pointer()
                                    .on_click(cx.listener(|this, _, _window, cx| {
                                        this.commit_rename(cx);
                                    }))
                                    .child("Save"),
                            )
                            .child(
                                div()
                                    .id("rename-cancel")
                                    .h(px(27.))
                                    .px(px(10.))
                                    .flex()
                                    .items_center()
                                    .rounded(px(6.))
                                    .bg(rgb(BG_CARD))
                                    .border_1()
                                    .border_color(rgb(BORDER_SOFT))
                                    .text_size(px(11.))
                                    .line_height(px(15.))
                                    .text_color(rgb(TEXT_MUTED))
                                    .hover(|s| s.text_color(rgb(TEXT)))
                                    .cursor_pointer()
                                    .on_click(cx.listener(|this, _, _window, cx| {
                                        this.cancel_rename(cx);
                                    }))
                                    .child("Cancel"),
                            )
                            .into_any_element()
                    } else {
                        div()
                            .flex_1()
                            .min_w_0()
                            .truncate()
                            .text_size(px(13.))
                            .line_height(px(18.))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(rgb(TEXT))
                            .child(title)
                            .into_any_element()
                    }),
            )
            .child(
                div()
                    .flex()
                    .flex_row()
                    .items_center()
                    .gap(px(7.))
                    .flex_shrink_0()
                    .child(
                        div()
                            .h(px(24.))
                            .px(px(8.))
                            .flex()
                            .items_center()
                            .gap(px(5.))
                            .rounded(px(6.))
                            .bg(rgb(BG_TOOL))
                            .border_1()
                            .border_color(rgb(BORDER_SOFT))
                            .max_w(px(170.))
                            .truncate()
                            .font_family("monospace")
                            .text_size(px(10.))
                            .line_height(px(14.))
                            .text_color(rgb(TEXT_MUTED))
                            .child(model),
                    )
                    .child(
                        div()
                            .h(px(24.))
                            .px(px(8.))
                            .flex()
                            .items_center()
                            .gap(px(5.))
                            .rounded(px(6.))
                            .text_size(px(10.5))
                            .line_height(px(14.))
                            .text_color(rgb(if self.running { AMBER } else { TEXT_MUTED }))
                            .child(
                                div()
                                    .size(px(6.))
                                    .rounded_full()
                                    .bg(rgb(status_color)),
                            )
                            .child(status_label),
                    )
                    .when(!has_key && !self.running, |el| {
                        el.child(
                            div()
                                .h(px(24.))
                                .px(px(7.))
                                .flex()
                                .items_center()
                                .rounded(px(6.))
                                .bg(rgb(BG_WARN))
                                .text_size(px(10.))
                                .line_height(px(14.))
                                .text_color(rgb(AMBER))
                                .child("No API key"),
                        )
                    })
                    .when(self.running, |el| {
                        el.child(
                            div()
                                .id("stop-btn")
                                .h(px(24.))
                                .px(px(8.))
                                .flex()
                                .items_center()
                                .gap(px(5.))
                                .rounded(px(6.))
                                .bg(rgb(RED_BG))
                                .border_1()
                                .border_color(rgb(0x5a302c))
                                .text_size(px(11.))
                                .line_height(px(15.))
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(rgb(RED))
                                .hover(|s| s.bg(rgb(0x442722)))
                                .cursor_pointer()
                                .on_click(cx.listener(|this, _, _window, cx| {
                                    this.stop_chat(cx);
                                }))
                                .child("■")
                                .child("Stop"),
                        )
                    })
                    .when(self.renaming_id.is_none(), |el| {
                        el.child(ghost("Rename").id("rename-btn").on_click(cx.listener(
                            |this, _, _window, cx| {
                                this.start_rename(cx);
                            },
                        )))
                    })
                    .child(ghost("Clear").id("clear-btn").on_click(cx.listener(
                        |this, _, _window, cx| {
                            this.clear_chat(cx);
                        },
                    ))),
            )
            .into_any_element()
    }

    fn render_transcript(&self, cx: &mut Context<Self>) -> AnyElement {
        if self.entries.is_empty() {
            let suggestions = [
                (
                    "Inspect this machine",
                    "Check system health and summarize anything unusual.",
                ),
                (
                    "Plan my day",
                    "Review my scheduled tasks and suggest priorities for today.",
                ),
                (
                    "Remember a preference",
                    "Remember that I prefer concise, direct answers.",
                ),
            ];
            let cards = suggestions.into_iter().enumerate().map(|(idx, (title, prompt))| {
                div()
                    .id(("suggestion", idx))
                    .flex()
                    .flex_col()
                    .gap(px(4.))
                    .w(px(180.))
                    .flex_shrink_0()
                    .p(px(10.))
                    .rounded(px(9.))
                    .bg(rgb(BG_CARD))
                    .border_1()
                    .border_color(rgb(BORDER_SOFT))
                    .hover(|s| s.border_color(rgb(BORDER_STRONG)).bg(rgb(BG_ELEVATED)))
                    .cursor_pointer()
                    .on_click(cx.listener(move |this, _, _window, cx| {
                        this.input = prompt.to_string();
                        this.input_target = InputTarget::Chat;
                        this.caret_on = true;
                        cx.notify();
                    }))
                    .child(
                        div()
                            .text_size(px(11.5))
                            .line_height(px(16.))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(rgb(TEXT_SOFT))
                            .child(title),
                    )
                    .child(
                        div()
                            .text_size(px(10.5))
                            .line_height(px(15.))
                            .text_color(rgb(TEXT_DIM))
                            .whitespace_normal()
                            .child(prompt),
                    )
                    .into_any_element()
            });

            return div()
                .id("transcript-empty")
                .flex_1()
                .min_h_0()
                .w_full()
                .flex()
                .flex_col()
                .items_center()
                .justify_center()
                .px(px(24.))
                .bg(rgb(BG))
                .child(
                    div()
                        .flex()
                        .flex_col()
                        .items_center()
                        .gap(px(10.))
                        .w_full()
                        .max_w(px(600.))
                        .child(
                            div()
                                .size(px(36.))
                                .flex()
                                .items_center()
                                .justify_center()
                                .rounded(px(10.))
                                .bg(rgb(ACCENT_BG))
                                .border_1()
                                .border_color(rgb(BORDER_STRONG))
                                .text_size(px(16.))
                                .line_height(px(20.))
                                .text_color(rgb(ACCENT))
                                .child("✦"),
                        )
                        .child(
                            div()
                                .text_size(px(18.))
                                .line_height(px(24.))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(rgb(TEXT))
                                .child("What should we get done?"),
                        )
                        .child(
                            div()
                                .text_center()
                                .max_w(px(400.))
                                .text_size(px(12.))
                                .line_height(px(18.))
                                .text_color(rgb(TEXT_MUTED))
                                .whitespace_normal()
                                .child(
                                    "Run shell commands, search the web, keep memories, and schedule recurring work — all stored locally.",
                                ),
                        )
                        .child(
                            div()
                                .flex()
                                .flex_row()
                                .flex_wrap()
                                .justify_center()
                                .gap(px(8.))
                                .w_full()
                                .mt(px(8.))
                                .children(cards),
                        ),
                )
                .into_any_element();
        }

        let items = self
            .entries
            .iter()
            .enumerate()
            .map(|(idx, entry)| entry_view(entry, idx, self.copied_entry == Some(idx), cx));

        div()
            .id("transcript")
            .flex_1()
            .min_h_0()
            .w_full()
            .overflow_y_scroll()
            .track_scroll(&self.transcript_scroll)
            .bg(rgb(BG))
            .child(
                div()
                    .flex()
                    .flex_col()
                    .gap(px(18.))
                    .w_full()
                    .max_w(px(780.))
                    .mx_auto()
                    .px(px(24.))
                    .py(px(20.))
                    .children(items),
            )
            .into_any_element()
    }

    fn render_composer(&self, cx: &mut Context<Self>) -> AnyElement {
        let placeholder = "Message Immortal…";
        let show_caret = self.input_target == InputTarget::Chat;
        let input_text = if self.input.is_empty() {
            div()
                .flex()
                .flex_row()
                .items_center()
                .gap(px(3.))
                .child(
                    div()
                        .w(px(2.))
                        .h(px(16.))
                        .flex_shrink_0()
                        .rounded(px(1.))
                        .bg(rgb(if show_caret && self.caret_on {
                            ACCENT
                        } else {
                            BG_INPUT
                        })),
                )
                .child(
                    div()
                        .text_size(px(12.5))
                        .line_height(px(19.))
                        .text_color(rgb(TEXT_DIM))
                        .child(placeholder.to_string()),
                )
        } else {
            div()
                .text_size(px(12.5))
                .line_height(px(19.))
                .text_color(rgb(TEXT))
                .whitespace_normal()
                .child(format!(
                    "{}{}",
                    self.input,
                    if show_caret && self.caret_on { "▌" } else { "" }
                ))
        };

        let can_send = !self.input.trim().is_empty();

        let (hint, hint_color) = if let Some(status) = &self.status {
            (status.clone(), AMBER)
        } else if self.queue_depth > 0 {
            (
                format!(
                    "{} message(s) queued · Stop cancels the current run and queue",
                    self.queue_depth
                ),
                AMBER,
            )
        } else {
            (
                "Enter to send · Shift+Enter for a new line".to_string(),
                TEXT_DIM,
            )
        };

        let composer = div()
            .flex()
            .flex_col()
            .flex_shrink_0()
            .border_t_1()
            .border_color(rgb(BORDER_SOFT))
            .bg(rgb(BG))
            .child(
                div()
                    .flex()
                    .flex_col()
                    .gap(px(6.))
                    .w_full()
                    .max_w(px(780.))
                    .mx_auto()
                    .px(px(24.))
                    .pt(px(10.))
                    .pb(px(12.))
                    .child(
                        div()
                            .id("chat-input")
                            .w_full()
                            .min_h(px(42.))
                            .px(px(12.))
                            .py(px(9.))
                            .rounded(px(10.))
                            .bg(rgb(BG_INPUT))
                            .border_1()
                            .border_color(rgb(if show_caret { ACCENT } else { BORDER }))
                            .cursor_pointer()
                            .on_click(cx.listener(|this, _, _window, cx| {
                                this.input_target = InputTarget::Chat;
                                this.caret_on = true;
                                cx.notify();
                            }))
                            .child(input_text),
                    )
                    .child(
                        div()
                            .flex()
                            .flex_row()
                            .items_center()
                            .justify_between()
                            .gap(px(10.))
                            .child(
                                div()
                                    .flex()
                                    .flex_row()
                                    .items_center()
                                    .gap(px(5.))
                                    .min_w_0()
                                    .when(self.running, |el| {
                                        el.child(
                                            div()
                                                .size(px(5.))
                                                .flex_shrink_0()
                                                .rounded_full()
                                                .bg(rgb(AMBER)),
                                        )
                                    })
                                    .child(
                                        div()
                                            .min_w_0()
                                            .truncate()
                                            .text_size(px(10.5))
                                            .line_height(px(15.))
                                            .text_color(rgb(hint_color))
                                            .child(hint),
                                    ),
                            )
                            .child(
                                div()
                                    .id("send-btn")
                                    .h(px(28.))
                                    .px(px(12.))
                                    .flex()
                                    .items_center()
                                    .rounded(px(7.))
                                    .bg(rgb(if can_send { ACCENT } else { BG_CARD }))
                                    .border_1()
                                    .border_color(rgb(if can_send { ACCENT } else { BORDER_SOFT }))
                                    .text_size(px(11.5))
                                    .line_height(px(15.))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(rgb(if can_send { ACCENT_INK } else { TEXT_DIM }))
                                    .hover(|s| {
                                        s.bg(rgb(if can_send { ACCENT_STRONG } else { BG_ELEVATED }))
                                    })
                                    .cursor_pointer()
                                    .on_click(cx.listener(|this, _, _window, cx| {
                                        this.submit(cx);
                                    }))
                                    .child("Send"),
                            ),
                    ),
            );

        let mut container = div()
            .flex()
            .flex_col()
            .flex_shrink_0()
            .bg(rgb(BG));
        if let Some(err) = &self.error_banner {
            container = container.child(
                div()
                    .px(px(24.))
                    .py(px(7.))
                    .bg(rgb(RED_BG))
                    .border_t_1()
                    .border_color(rgb(0x5a302c))
                    .text_size(px(11.5))
                    .line_height(px(16.))
                    .text_color(rgb(RED))
                    .whitespace_normal()
                    .child(err.clone()),
            );
        }
        container.child(composer).into_any_element()
    }

    fn render_panel(&self, cx: &mut Context<Self>) -> AnyElement {
        let (title, body): (&str, AnyElement) = match self.panel {
            Panel::None => return div().into_any_element(),
            Panel::Memories => {
                let items = self.memories.iter().enumerate().map(|(idx, mem)| {
                    let id = mem.id.clone();
                    let short_id: String = mem.id.chars().take(8).collect();
                    div()
                        .id(("memory-item", idx))
                        .flex()
                        .flex_col()
                        .gap(px(5.))
                        .p(px(10.))
                        .rounded(px(8.))
                        .bg(rgb(BG_CARD))
                        .border_1()
                        .border_color(rgb(BORDER_SOFT))
                        .child(
                            div()
                                .flex()
                                .flex_row()
                                .items_center()
                                .justify_between()
                                .child(
                                    div()
                                        .font_family("monospace")
                                        .text_size(px(9.5))
                                        .line_height(px(13.))
                                        .text_color(rgb(TEXT_DIM))
                                        .child(format!("#{short_id}")),
                                )
                                .child(
                                    div()
                                        .id(("memory-del", idx))
                                        .px(px(4.))
                                        .rounded(px(4.))
                                        .text_size(px(10.5))
                                        .line_height(px(15.))
                                        .text_color(rgb(TEXT_DIM))
                                        .hover(|s| s.bg(rgb(RED_BG)).text_color(rgb(RED)))
                                        .cursor_pointer()
                                        .on_click(cx.listener(move |this, _, _window, cx| {
                                            this.delete_memory(id.clone(), cx);
                                        }))
                                        .child("Delete"),
                                ),
                        )
                        .child(
                            div()
                                .text_size(px(12.))
                                .line_height(px(18.))
                                .text_color(rgb(TEXT_SOFT))
                                .whitespace_normal()
                                .child(mem.content.clone()),
                        )
                        .into_any_element()
                });
                let body = if self.memories.is_empty() {
                    div()
                        .text_size(px(11.5))
                        .line_height(px(17.))
                        .text_color(rgb(TEXT_DIM))
                        .whitespace_normal()
                        .child("No memories yet. Ask the agent to remember something, or it will store preferences automatically.")
                        .into_any_element()
                } else {
                    div()
                        .flex()
                        .flex_col()
                        .gap(px(7.))
                        .children(items)
                        .into_any_element()
                };
                ("Memories", body)
            }
            Panel::Tasks => {
                let items = self.tasks.iter().enumerate().map(|(idx, (is_tg, task))| {
                    let id = task.id.clone();
                    let is_tg = *is_tg;
                    div()
                        .id(("task-item", idx))
                        .flex()
                        .flex_col()
                        .gap(px(6.))
                        .p(px(10.))
                        .rounded(px(8.))
                        .bg(rgb(BG_CARD))
                        .border_1()
                        .border_color(rgb(BORDER_SOFT))
                        .child(
                            div()
                                .flex()
                                .flex_row()
                                .items_center()
                                .justify_between()
                                .gap(px(6.))
                                .child(
                                    div()
                                        .flex()
                                        .flex_row()
                                        .items_center()
                                        .gap(px(5.))
                                        .child(
                                            div()
                                                .px(px(5.))
                                                .py(px(1.))
                                                .rounded(px(4.))
                                                .bg(rgb(if is_tg { BG_WARN } else { ACCENT_BG }))
                                                .font_family("monospace")
                                                .text_size(px(9.))
                                                .line_height(px(12.))
                                                .text_color(rgb(if is_tg { AMBER } else { ACCENT }))
                                                .child(if is_tg { "telegram" } else { "local" }),
                                        )
                                        .child(
                                            div()
                                                .text_size(px(10.))
                                                .line_height(px(14.))
                                                .text_color(rgb(TEXT_DIM))
                                                .child(format!(
                                                    "{} · {}",
                                                    format_duration(task.interval),
                                                    if task.repeat { "repeating" } else { "one-shot" },
                                                )),
                                        ),
                                )
                                .child(
                                    div()
                                        .id(("task-cancel", idx))
                                        .px(px(4.))
                                        .rounded(px(4.))
                                        .text_size(px(10.5))
                                        .line_height(px(15.))
                                        .text_color(rgb(TEXT_DIM))
                                        .hover(|s| s.bg(rgb(RED_BG)).text_color(rgb(RED)))
                                        .cursor_pointer()
                                        .on_click(cx.listener(move |this, _, _window, cx| {
                                            this.cancel_task(is_tg, id.clone(), cx);
                                        }))
                                        .child("Cancel"),
                                ),
                        )
                        .child(
                            div()
                                .text_size(px(12.))
                                .line_height(px(18.))
                                .text_color(rgb(TEXT_SOFT))
                                .whitespace_normal()
                                .child(task.task.clone()),
                        )
                        .into_any_element()
                });
                let body = if self.tasks.is_empty() {
                    div()
                        .text_size(px(11.5))
                        .line_height(px(17.))
                        .text_color(rgb(TEXT_DIM))
                        .whitespace_normal()
                        .child("No scheduled tasks. Ask the agent to remind you or schedule recurring checks.")
                        .into_any_element()
                } else {
                    div()
                        .flex()
                        .flex_col()
                        .gap(px(7.))
                        .children(items)
                        .into_any_element()
                };
                ("Scheduled tasks", body)
            }
            Panel::Settings => {
                let field = |label: &'static str,
                             value: String,
                             target: InputTarget,
                             masked: bool,
                             cx: &mut Context<Self>| {
                    let focused = self.input_target == target;
                    let shown = if masked && !focused && !value.is_empty() {
                        "•".repeat(value.chars().count().min(40))
                    } else {
                        value
                    };
                    div()
                        .flex()
                        .flex_col()
                        .gap(px(5.))
                        .w_full()
                        .min_w_0()
                        .child(
                            div()
                                .text_size(px(10.5))
                                .line_height(px(14.))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(rgb(TEXT_MUTED))
                                .child(label),
                        )
                        .child(
                            div()
                                .id(format!("settings-field-{label}"))
                                .w_full()
                                .min_w_0()
                                .min_h(px(32.))
                                .px(px(9.))
                                .py(px(6.))
                                .flex()
                                .items_center()
                                .rounded(px(7.))
                                .bg(rgb(BG_INPUT))
                                .border_1()
                                .border_color(rgb(if focused { ACCENT } else { BORDER }))
                                .text_size(px(12.))
                                .line_height(px(18.))
                                .text_color(rgb(TEXT))
                                .truncate()
                                .cursor_pointer()
                                .on_click(cx.listener(move |this, _, _window, cx| {
                                    this.input_target = target;
                                    this.caret_on = true;
                                    cx.notify();
                                }))
                                .child(format!(
                                    "{}{}",
                                    shown,
                                    if focused && self.caret_on { "▌" } else { "" }
                                )),
                        )
                        .into_any_element()
                };
                let body = div()
                    .flex()
                    .flex_col()
                    .gap(px(12.))
                    .w_full()
                    .min_w_0()
                    .child(field(
                        "Model",
                        self.settings_model.clone(),
                        InputTarget::Model,
                        false,
                        cx,
                    ))
                    .child(field(
                        "API base URL",
                        self.settings_base_url.clone(),
                        InputTarget::BaseUrl,
                        false,
                        cx,
                    ))
                    .child(field(
                        "API key (IMMORTAL_API_KEY)",
                        self.settings_api_key.clone(),
                        InputTarget::ApiKey,
                        true,
                        cx,
                    ))
                    .child(
                        div()
                            .text_size(px(10.5))
                            .line_height(px(16.))
                            .text_color(rgb(TEXT_DIM))
                            .whitespace_normal()
                            .child("OpenAI-compatible /chat/completions endpoint. Click a field to edit it, then Save. The key is kept in memory for this session."),
                    )
                    .child(
                        div()
                            .id("settings-save")
                            .h(px(29.))
                            .px(px(12.))
                            .flex()
                            .items_center()
                            .justify_center()
                            .rounded(px(7.))
                            .bg(rgb(ACCENT))
                            .text_size(px(11.5))
                            .line_height(px(15.))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(rgb(ACCENT_INK))
                            .hover(|s| s.bg(rgb(ACCENT_STRONG)))
                            .cursor_pointer()
                            .on_click(cx.listener(|this, _, _window, cx| {
                                this.save_settings(cx);
                            }))
                            .child("Save settings"),
                    )
                    .into_any_element();
                ("Settings", body)
            }
        };

        let count = match self.panel {
            Panel::Memories => Some(self.memories.len()),
            Panel::Tasks => Some(self.tasks.len()),
            _ => None,
        };

        div()
            .flex()
            .flex_col()
            .w(px(296.))
            .h_full()
            .flex_shrink_0()
            .bg(rgb(BG_PANEL))
            .border_l_1()
            .border_color(rgb(BORDER_SOFT))
            .child(
                div()
                    .flex()
                    .flex_row()
                    .items_center()
                    .justify_between()
                    .h(px(46.))
                    .flex_shrink_0()
                    .px(px(14.))
                    .border_b_1()
                    .border_color(rgb(BORDER_SOFT))
                    .child(
                        div()
                            .flex()
                            .flex_row()
                            .items_center()
                            .gap(px(7.))
                            .child(
                                div()
                                    .text_size(px(12.5))
                                    .line_height(px(17.))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(rgb(TEXT))
                                    .child(title),
                            )
                            .when(count.is_some(), |el| {
                                el.child(
                                    div()
                                        .px(px(5.))
                                        .py(px(1.))
                                        .rounded(px(4.))
                                        .bg(rgb(BG_CARD))
                                        .font_family("monospace")
                                        .text_size(px(9.5))
                                        .line_height(px(12.))
                                        .text_color(rgb(TEXT_DIM))
                                        .child(count.unwrap_or(0).to_string()),
                                )
                            }),
                    )
                    .child(
                        div()
                            .id("panel-close")
                            .size(px(22.))
                            .flex()
                            .items_center()
                            .justify_center()
                            .rounded(px(5.))
                            .text_size(px(13.))
                            .line_height(px(16.))
                            .text_color(rgb(TEXT_DIM))
                            .hover(|s| s.bg(rgb(BG_CARD)).text_color(rgb(TEXT)))
                            .cursor_pointer()
                            .on_click(cx.listener(|this, _, _window, cx| {
                                this.panel = Panel::None;
                                cx.notify();
                            }))
                            .child("×"),
                    ),
            )
            .child(
                div()
                    .id("panel-scroll")
                    .flex_1()
                    .min_h_0()
                    .w_full()
                    .overflow_y_scroll()
                    .track_scroll(&self.panel_scroll)
                    .p(px(12.))
                    .child(body),
            )
            .into_any_element()
    }
}

impl Render for AppView {
    fn render(&mut self, _window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        div()
            .id("app-root")
            .flex()
            .flex_row()
            .size_full()
            .bg(rgb(BG))
            .text_color(rgb(TEXT))
            .track_focus(&self.focus_handle)
            .on_key_down(cx.listener(Self::on_key_down))
            .on_mouse_down(
                MouseButton::Left,
                cx.listener(|this, _, window, cx| {
                    window.focus(&this.focus_handle, cx);
                }),
            )
            .child(self.render_sidebar(cx))
            .child(
                div()
                    .flex()
                    .flex_col()
                    .flex_1()
                    .min_w_0()
                    .h_full()
                    .child(self.render_header(cx))
                    .child(self.render_transcript(cx))
                    .child(self.render_composer(cx)),
            )
            .when(self.panel != Panel::None, |el| {
                el.child(self.render_panel(cx))
            })
    }
}

fn entry_view(
    entry: &TranscriptEntry,
    idx: usize,
    copied: bool,
    cx: &mut Context<AppView>,
) -> AnyElement {
    match entry.kind {
        EntryKind::User => div()
            .flex()
            .flex_col()
            .items_end()
            .w_full()
            .child(
                div()
                    .max_w(px(560.))
                    .px(px(11.))
                    .py(px(8.))
                    .rounded(px(10.))
                    .bg(rgb(BG_USER))
                    .border_1()
                    .border_color(rgb(BORDER))
                    .text_size(px(12.5))
                    .line_height(px(19.5))
                    .text_color(rgb(TEXT))
                    .whitespace_normal()
                    .child(entry.text.clone()),
            )
            .into_any_element(),
        EntryKind::Assistant => {
            let copy_text = entry.text.clone();
            let copy_handler: CopyHandler = Arc::new(|text, _window, cx| {
                cx.write_to_clipboard(ClipboardItem::new_string(text.to_string()));
            });
            div()
                .flex()
                .flex_col()
                .gap(px(8.))
                .w_full()
                .min_w_0()
                .child(
                    div()
                        .flex()
                        .flex_row()
                        .items_center()
                        .justify_between()
                        .w_full()
                        .child(
                            div()
                                .flex()
                                .flex_row()
                                .items_center()
                                .gap(px(6.))
                                .child(
                                    div()
                                        .size(px(17.))
                                        .flex()
                                        .items_center()
                                        .justify_center()
                                        .rounded(px(5.))
                                        .bg(rgb(ACCENT_BG))
                                        .border_1()
                                        .border_color(rgb(BORDER))
                                        .text_size(px(9.))
                                        .line_height(px(11.))
                                        .text_color(rgb(ACCENT))
                                        .child("✦"),
                                )
                                .child(
                                    div()
                                        .text_size(px(11.))
                                        .line_height(px(15.))
                                        .font_weight(FontWeight::SEMIBOLD)
                                        .text_color(rgb(ACCENT))
                                        .child("Immortal"),
                                ),
                        )
                        .child(
                            div()
                                .id(("copy-msg", idx))
                                .h(px(20.))
                                .px(px(6.))
                                .flex()
                                .items_center()
                                .rounded(px(5.))
                                .text_size(px(10.))
                                .line_height(px(14.))
                                .text_color(rgb(if copied { ACCENT } else { TEXT_DIM }))
                                .hover(|s| s.bg(rgb(BG_CARD)).text_color(rgb(TEXT_SOFT)))
                                .cursor_pointer()
                                .on_click(cx.listener(move |this, _, _window, cx| {
                                    this.copy_entry(idx, copy_text.clone(), cx);
                                }))
                                .child(if copied { "✓ Copied" } else { "Copy" }),
                        ),
                )
                .child(
                    div()
                        .w_full()
                        .min_w_0()
                        .child(markdown_view(&entry.text, Some(copy_handler))),
                )
                .into_any_element()
        }
        EntryKind::Intermediate => div()
            .w_full()
            .pl(px(10.))
            .border_l_2()
            .border_color(rgb(BORDER))
            .text_size(px(11.5))
            .line_height(px(18.))
            .italic()
            .text_color(rgb(TEXT_DIM))
            .whitespace_normal()
            .child(entry.text.clone())
            .into_any_element(),
        EntryKind::ToolCall => {
            let collapsed = entry.collapsed;
            let summary = entry.summary.clone().unwrap_or_default();
            let tool = entry.tool.clone().unwrap_or_else(|| "tool".into());
            let details = entry.details.clone().unwrap_or_default();
            let mut card = div()
                .id(("tool-call", idx))
                .flex()
                .flex_col()
                .w_full()
                .rounded(px(8.))
                .bg(rgb(BG_TOOL))
                .border_1()
                .border_color(rgb(BORDER_SOFT))
                .overflow_hidden()
                .cursor_pointer()
                .hover(|s| s.border_color(rgb(BORDER)))
                .on_click(cx.listener(move |this, _, _window, cx| {
                    if let Some(item) = this.entries.get_mut(idx) {
                        item.collapsed = !item.collapsed;
                        cx.notify();
                    }
                }))
                .child(
                    div()
                        .flex()
                        .flex_row()
                        .items_center()
                        .gap(px(8.))
                        .w_full()
                        .px(px(10.))
                        .py(px(7.))
                        .child(
                            div()
                                .w(px(8.))
                                .text_size(px(9.))
                                .line_height(px(13.))
                                .text_color(rgb(TEXT_DIM))
                                .child(if collapsed { "▸" } else { "▾" }),
                        )
                        .child(
                            div()
                                .flex_shrink_0()
                                .px(px(5.))
                                .py(px(1.))
                                .rounded(px(4.))
                                .bg(rgb(BG_WARN))
                                .font_family("monospace")
                                .text_size(px(9.5))
                                .line_height(px(13.))
                                .text_color(rgb(AMBER))
                                .child(tool),
                        )
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .truncate()
                                .text_size(px(11.5))
                                .line_height(px(16.))
                                .text_color(rgb(TEXT_MUTED))
                                .child(summary),
                        ),
                );
            if !collapsed && !details.is_empty() {
                card = card.child(
                    div()
                        .w_full()
                        .px(px(11.))
                        .py(px(9.))
                        .bg(rgb(BG_CODE))
                        .border_t_1()
                        .border_color(rgb(BORDER_SOFT))
                        .font_family("monospace")
                        .text_size(px(11.))
                        .line_height(px(17.))
                        .text_color(rgb(CODE_TEXT))
                        .whitespace_normal()
                        .child(details),
                );
            }
            card.into_any_element()
        }
        EntryKind::ToolResult => {
            let collapsed = entry.collapsed;
            let tool = entry.tool.clone().unwrap_or_else(|| "tool".into());
            let len = entry.text.chars().count();
            let preview: String = entry.text.chars().take(120).collect();
            let has_more = len > 120 || entry.text.contains('\n');
            let mut card = div()
                .id(("tool-result", idx))
                .flex()
                .flex_col()
                .w_full()
                .rounded(px(8.))
                .bg(rgb(BG_TOOL))
                .border_1()
                .border_color(rgb(BORDER_SOFT))
                .overflow_hidden()
                .cursor_pointer()
                .hover(|s| s.border_color(rgb(BORDER)))
                .on_click(cx.listener(move |this, _, _window, cx| {
                    if let Some(item) = this.entries.get_mut(idx) {
                        item.collapsed = !item.collapsed;
                        cx.notify();
                    }
                }))
                .child(
                    div()
                        .flex()
                        .flex_row()
                        .items_center()
                        .gap(px(7.))
                        .w_full()
                        .px(px(10.))
                        .py(px(6.))
                        .child(
                            div()
                                .font_family("monospace")
                                .text_size(px(10.5))
                                .line_height(px(15.))
                                .text_color(rgb(GREEN))
                                .child("↳"),
                        )
                        .child(
                            div()
                                .font_family("monospace")
                                .text_size(px(10.))
                                .line_height(px(15.))
                                .text_color(rgb(GREEN))
                                .child(tool),
                        )
                        .child(
                            div()
                                .text_size(px(10.5))
                                .line_height(px(15.))
                                .text_color(rgb(TEXT_MUTED))
                                .child("result"),
                        )
                        .child(div().flex_1())
                        .child(
                            div()
                                .font_family("monospace")
                                .text_size(px(9.5))
                                .line_height(px(14.))
                                .text_color(rgb(TEXT_DIM))
                                .child(format!("{len} chars")),
                        )
                        .child(
                            div()
                                .text_size(px(10.))
                                .line_height(px(14.))
                                .text_color(rgb(TEXT_DIM))
                                .child(if collapsed { "expand" } else { "collapse" }),
                        ),
                );
            if collapsed {
                if has_more || !preview.is_empty() {
                    card = card.child(
                        div()
                            .w_full()
                            .px(px(10.))
                            .pb(px(7.))
                            .font_family("monospace")
                            .text_size(px(10.5))
                            .line_height(px(17.))
                            .text_color(rgb(TEXT_DIM))
                            .truncate()
                            .child(preview.replace('\n', " ⏎ ")),
                    );
                }
            } else {
                card = card.child(
                    div()
                        .w_full()
                        .px(px(11.))
                        .py(px(9.))
                        .bg(rgb(BG_CODE))
                        .border_t_1()
                        .border_color(rgb(BORDER_SOFT))
                        .font_family("monospace")
                        .text_size(px(11.))
                        .line_height(px(17.))
                        .text_color(rgb(CODE_TEXT))
                        .whitespace_normal()
                        .child(entry.text.clone()),
                );
            }
            card.into_any_element()
        }
        EntryKind::Error => div()
            .w_full()
            .px(px(11.))
            .py(px(8.))
            .rounded(px(8.))
            .bg(rgb(RED_BG))
            .border_1()
            .border_color(rgb(0x5a302c))
            .text_size(px(12.))
            .line_height(px(18.))
            .text_color(rgb(RED))
            .whitespace_normal()
            .child(entry.text.clone())
            .into_any_element(),
        EntryKind::Notice => div()
            .w_full()
            .text_size(px(11.))
            .line_height(px(16.))
            .text_color(rgb(TEXT_DIM))
            .whitespace_normal()
            .child(entry.text.clone())
            .into_any_element(),
    }
}

fn platform_application() -> gpui::Application {
    #[cfg(target_os = "linux")]
    {
        use gpui::WindowingModes;
        let has_x11 = std::env::var_os("DISPLAY").is_some_and(|v| !v.is_empty());
        let has_wayland = std::env::var_os("WAYLAND_DISPLAY").is_some_and(|v| !v.is_empty());
        let prefer_wayland =
            std::env::var_os("IMMORTAL_WAYLAND").is_some_and(|v| !v.is_empty() && v != "0");
        // GPUI's Wayland backend can panic when a compositor sends keyboard
        // modifiers before the keymap event. Prefer X11 (including XWayland)
        // when both are available; set IMMORTAL_WAYLAND=1 to force Wayland.
        if has_x11 && !prefer_wayland {
            return gpui_platform::linux(WindowingModes::X11);
        }
        if has_wayland {
            return gpui_platform::linux(WindowingModes::WAYLAND);
        }
        return gpui_platform::linux(WindowingModes::HEADLESS);
    }
    #[cfg(not(target_os = "linux"))]
    {
        gpui_platform::application()
    }
}

pub fn run(runtime: Arc<AgentRuntime>, event_rx: async_channel::Receiver<UiEvent>) {
    let runtime_for_window = Arc::clone(&runtime);
    platform_application().run(move |cx: &mut App| {
        let runtime = Arc::clone(&runtime_for_window);
        let event_rx = event_rx.clone();
        let bounds = Bounds::centered(None, size(px(1180.), px(760.)), cx);
        let options = WindowOptions {
            window_bounds: Some(WindowBounds::Windowed(bounds)),
            titlebar: Some(gpui::TitlebarOptions {
                title: Some(SharedString::from("Immortal Agent")),
                ..Default::default()
            }),
            ..Default::default()
        };
        cx.open_window(options, move |window, cx| {
            let view = cx.new(|cx| AppView::new(Arc::clone(&runtime), event_rx, cx));
            let focus = view.read(cx).focus_handle.clone();
            window.focus(&focus, cx);
            view
        })
        .detach_and_log_err(cx);
        cx.activate(true);
    });
}
