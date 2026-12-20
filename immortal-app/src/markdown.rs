use std::sync::Arc;

use gpui::{
    AnyElement, App, FontStyle, FontWeight, HighlightStyle, SharedString, StrikethroughStyle,
    StyledText, UnderlineStyle, Window, div, prelude::*, px, rgb,
};
use pulldown_cmark::{CodeBlockKind, Event, Options, Parser, Tag, TagEnd};

use crate::theme::*;

/// Callback invoked with the raw contents of a copied code block.
pub type CopyHandler = Arc<dyn Fn(&str, &mut Window, &mut App) + 'static>;

#[derive(Debug, Clone, PartialEq, Eq)]
struct InlineStyle {
    bold: bool,
    italic: bool,
    strike: bool,
    code: bool,
    link: bool,
}

impl Default for InlineStyle {
    fn default() -> Self {
        Self {
            bold: false,
            italic: false,
            strike: false,
            code: false,
            link: false,
        }
    }
}

#[derive(Debug, Clone)]
struct InlineSpan {
    text: String,
    style: InlineStyle,
}

type Inlines = Vec<InlineSpan>;

#[derive(Debug)]
enum Block {
    Heading(u8, Inlines),
    Paragraph(Inlines),
    CodeBlock {
        lang: Option<String>,
        code: String,
    },
    List {
        ordered: bool,
        start: u64,
        items: Vec<Vec<Block>>,
    },
    Quote(Vec<Block>),
    Rule,
    Table {
        headers: Vec<Inlines>,
        rows: Vec<Vec<Inlines>>,
    },
}

enum InlineTarget {
    Paragraph,
    Heading(u8),
    TableCell,
}

struct InlineBuffer {
    target: InlineTarget,
    spans: Inlines,
}

struct TableState {
    headers: Vec<Inlines>,
    rows: Vec<Vec<Inlines>>,
    current_row: Vec<Inlines>,
}

enum FrameKind {
    Root,
    Quote,
    Item,
    List {
        ordered: bool,
        start: u64,
        items: Vec<Vec<Block>>,
    },
    Table(TableState),
}

struct Frame {
    kind: FrameKind,
    blocks: Vec<Block>,
}

struct AstBuilder {
    stack: Vec<Frame>,
    style: InlineStyle,
    inline: Option<InlineBuffer>,
    code: Option<(Option<String>, String)>,
}

impl AstBuilder {
    fn new() -> Self {
        Self {
            stack: vec![Frame {
                kind: FrameKind::Root,
                blocks: Vec::new(),
            }],
            style: InlineStyle::default(),
            inline: None,
            code: None,
        }
    }

    fn push_block(&mut self, block: Block) {
        if let Some(frame) = self.stack.last_mut() {
            match frame.kind {
                FrameKind::Root | FrameKind::Quote | FrameKind::Item => {
                    frame.blocks.push(block);
                }
                FrameKind::List { .. } | FrameKind::Table(_) => {}
            }
        }
    }

    fn start_inline(&mut self, target: InlineTarget) {
        if self.inline.is_none() {
            self.inline = Some(InlineBuffer {
                target,
                spans: Vec::new(),
            });
        }
    }

    fn ensure_inline(&mut self) {
        if self.inline.is_none() {
            self.start_inline(InlineTarget::Paragraph);
        }
    }

    fn push_span(&mut self, text: &str) {
        if text.is_empty() {
            return;
        }
        self.ensure_inline();
        let Some(buffer) = self.inline.as_mut() else {
            return;
        };
        let text = text.replace('\r', "");
        let style = self.style.clone();
        if let Some(last) = buffer.spans.last_mut() {
            if last.style == style {
                last.text.push_str(&text);
                return;
            }
        }
        buffer.spans.push(InlineSpan { text, style });
    }

    fn push_code_span(&mut self, text: &str) {
        let mut style = self.style.clone();
        style.code = true;
        self.ensure_inline();
        let Some(buffer) = self.inline.as_mut() else {
            return;
        };
        if let Some(last) = buffer.spans.last_mut() {
            if last.style == style {
                last.text.push_str(text);
                return;
            }
        }
        buffer.spans.push(InlineSpan {
            text: text.to_string(),
            style,
        });
    }

    fn flush_inline(&mut self) {
        let Some(buffer) = self.inline.take() else {
            return;
        };
        if buffer.spans.is_empty() {
            return;
        }
        match buffer.target {
            InlineTarget::Paragraph => self.push_block(Block::Paragraph(buffer.spans)),
            InlineTarget::Heading(level) => {
                self.push_block(Block::Heading(level, buffer.spans))
            }
            InlineTarget::TableCell => {
                if let Some(frame) = self.stack.last_mut() {
                    if let FrameKind::Table(table) = &mut frame.kind {
                        table.current_row.push(buffer.spans);
                    }
                }
            }
        }
    }

    fn end_block_scope(&mut self) {
        self.flush_inline();
    }

    fn handle_start(&mut self, tag: Tag<'_>) {
        if self.code.is_some() {
            return;
        }
        match tag {
            Tag::Paragraph => {
                self.end_block_scope();
                self.start_inline(InlineTarget::Paragraph);
            }
            Tag::Heading { level, .. } => {
                self.end_block_scope();
                self.start_inline(InlineTarget::Heading(level as u8));
            }
            Tag::BlockQuote(_) => {
                self.end_block_scope();
                self.stack.push(Frame {
                    kind: FrameKind::Quote,
                    blocks: Vec::new(),
                });
            }
            Tag::CodeBlock(kind) => {
                self.end_block_scope();
                let lang = match kind {
                    CodeBlockKind::Fenced(lang) if !lang.trim().is_empty() => {
                        Some(lang.trim().to_string())
                    }
                    _ => None,
                };
                self.code = Some((lang, String::new()));
            }
            Tag::List(start) => {
                self.end_block_scope();
                self.stack.push(Frame {
                    kind: FrameKind::List {
                        ordered: start.is_some(),
                        start: start.unwrap_or(1),
                        items: Vec::new(),
                    },
                    blocks: Vec::new(),
                });
            }
            Tag::Item => {
                self.end_block_scope();
                self.stack.push(Frame {
                    kind: FrameKind::Item,
                    blocks: Vec::new(),
                });
            }
            Tag::Table(_) => {
                self.end_block_scope();
                self.stack.push(Frame {
                    kind: FrameKind::Table(TableState {
                        headers: Vec::new(),
                        rows: Vec::new(),
                        current_row: Vec::new(),
                    }),
                    blocks: Vec::new(),
                });
            }
            Tag::TableHead => {
                self.end_block_scope();
                if let Some(frame) = self.stack.last_mut() {
                    if let FrameKind::Table(table) = &mut frame.kind {
                        table.current_row.clear();
                    }
                }
            }
            Tag::TableRow => {
                self.end_block_scope();
                if let Some(frame) = self.stack.last_mut() {
                    if let FrameKind::Table(table) = &mut frame.kind {
                        table.current_row.clear();
                    }
                }
            }
            Tag::TableCell => {
                self.end_block_scope();
                self.start_inline(InlineTarget::TableCell);
            }
            Tag::Strong => self.style.bold = true,
            Tag::Emphasis => self.style.italic = true,
            Tag::Strikethrough => self.style.strike = true,
            Tag::Link { .. } | Tag::Image { .. } => self.style.link = true,
            Tag::HtmlBlock => {}
            Tag::FootnoteDefinition(_)
            | Tag::DefinitionList
            | Tag::DefinitionListTitle
            | Tag::DefinitionListDefinition
            | Tag::MetadataBlock(_) => {}
            Tag::Superscript | Tag::Subscript => {}
        }
    }

    fn handle_end(&mut self, tag: TagEnd) {
        if self.code.is_some() {
            return;
        }
        match tag {
            TagEnd::Paragraph => {
                self.flush_inline();
            }
            TagEnd::Heading(_) => {
                self.flush_inline();
            }
            TagEnd::BlockQuote(_) => {
                self.end_block_scope();
                if let Some(frame) = self.stack.pop() {
                    self.push_block(Block::Quote(frame.blocks));
                }
            }
            TagEnd::List(_) => {
                self.end_block_scope();
                if let Some(frame) = self.stack.pop() {
                    if let FrameKind::List {
                        ordered,
                        start,
                        items,
                    } = frame.kind
                    {
                        self.push_block(Block::List {
                            ordered,
                            start,
                            items,
                        });
                    }
                }
            }
            TagEnd::Item => {
                self.end_block_scope();
                if let Some(frame) = self.stack.pop() {
                    if let Some(parent) = self.stack.last_mut() {
                        if let FrameKind::List { items, .. } = &mut parent.kind {
                            items.push(frame.blocks);
                        }
                    }
                }
            }
            TagEnd::Table => {
                self.end_block_scope();
                if let Some(frame) = self.stack.pop() {
                    if let FrameKind::Table(table) = frame.kind {
                        self.push_block(Block::Table {
                            headers: table.headers,
                            rows: table.rows,
                        });
                    }
                }
            }
            TagEnd::TableHead => {
                self.end_block_scope();
                if let Some(frame) = self.stack.last_mut() {
                    if let FrameKind::Table(table) = &mut frame.kind {
                        table.headers = std::mem::take(&mut table.current_row);
                    }
                }
            }
            TagEnd::TableRow => {
                self.end_block_scope();
                if let Some(frame) = self.stack.last_mut() {
                    if let FrameKind::Table(table) = &mut frame.kind {
                        let row = std::mem::take(&mut table.current_row);
                        table.rows.push(row);
                    }
                }
            }
            TagEnd::TableCell => {
                self.flush_inline();
            }
            TagEnd::Strong => self.style.bold = false,
            TagEnd::Emphasis => self.style.italic = false,
            TagEnd::Strikethrough => self.style.strike = false,
            TagEnd::Link | TagEnd::Image => self.style.link = false,
            TagEnd::HtmlBlock
            | TagEnd::FootnoteDefinition
            | TagEnd::DefinitionList
            | TagEnd::DefinitionListTitle
            | TagEnd::DefinitionListDefinition
            | TagEnd::Superscript
            | TagEnd::Subscript
            | TagEnd::MetadataBlock(_) => {}
            TagEnd::CodeBlock => {}
        }
    }

    fn handle_event(&mut self, event: Event<'_>) {
        if let Some((_, code)) = self.code.as_mut() {
            match event {
                Event::Text(text) => code.push_str(&text),
                Event::End(TagEnd::CodeBlock) => {
                    if let Some((lang, code)) = self.code.take() {
                        let code = code.strip_suffix('\n').unwrap_or(&code).to_string();
                        self.push_block(Block::CodeBlock { lang, code });
                    }
                }
                _ => {}
            }
            return;
        }
        match event {
            Event::Start(tag) => self.handle_start(tag),
            Event::End(tag) => self.handle_end(tag),
            Event::Text(text) => self.push_span(&text),
            Event::Code(text) => self.push_code_span(&text),
            Event::InlineMath(text) | Event::DisplayMath(text) => self.push_code_span(&text),
            Event::InlineHtml(_) | Event::Html(_) => {}
            Event::FootnoteReference(label) => self.push_span(&format!("[{label}]")),
            Event::SoftBreak => self.push_span(" "),
            Event::HardBreak => self.push_span("\n"),
            Event::Rule => {
                self.end_block_scope();
                self.push_block(Block::Rule);
            }
            Event::TaskListMarker(checked) => {
                self.push_span(if checked { "☑ " } else { "☐ " });
            }
        }
    }

    fn finish(mut self) -> Vec<Block> {
        self.end_block_scope();
        self.stack
            .into_iter()
            .next()
            .map(|frame| frame.blocks)
            .unwrap_or_default()
    }
}

fn parse_markdown(text: &str) -> Vec<Block> {
    let mut options = Options::empty();
    options.insert(Options::ENABLE_TABLES);
    options.insert(Options::ENABLE_STRIKETHROUGH);
    options.insert(Options::ENABLE_TASKLISTS);
    let parser = Parser::new_ext(text, options);
    let mut builder = AstBuilder::new();
    for event in parser {
        builder.handle_event(event);
    }
    builder.finish()
}

fn render_inlines(
    spans: &[InlineSpan],
    size: f32,
    line_height: f32,
    color: u32,
    weight: Option<FontWeight>,
) -> AnyElement {
    let mut text = String::new();
    let mut highlights = Vec::new();
    let mut mono = Vec::new();
    for span in spans {
        let start = text.len();
        text.push_str(&span.text);
        let end = text.len();
        if start == end {
            continue;
        }
        let style = &span.style;
        let mut highlight = HighlightStyle::default();
        let mut styled = false;

        if style.bold {
            highlight.font_weight = Some(FontWeight::SEMIBOLD);
            styled = true;
        }
        if style.italic {
            highlight.font_style = Some(FontStyle::Italic);
            styled = true;
        }
        if style.strike {
            highlight.strikethrough = Some(StrikethroughStyle {
                thickness: px(1.),
                color: Some(rgb(TEXT_MUTED).into()),
            });
            styled = true;
        }
        if style.code {
            highlight.color = Some(rgb(CODE_TEXT).into());
            highlight.background_color = Some(rgb(CODE_BG).into());
            mono.push((start..end, SharedString::from("monospace")));
            styled = true;
        } else if style.link {
            highlight.color = Some(rgb(ACCENT).into());
            highlight.underline = Some(UnderlineStyle {
                thickness: px(1.),
                color: Some(rgb(ACCENT_DIM).into()),
                wavy: false,
            });
            styled = true;
        }
        if styled {
            highlights.push((start..end, highlight));
        }
    }

    if text.is_empty() {
        return div().into_any_element();
    }

    let mut styled_text = StyledText::new(text);
    if !highlights.is_empty() {
        styled_text = styled_text.with_highlights(highlights);
    }
    if !mono.is_empty() {
        styled_text = styled_text.with_font_family_overrides(mono);
    }

    let mut wrapper = div()
        .w_full()
        .min_w_0()
        .text_size(px(size))
        .line_height(px(line_height))
        .text_color(rgb(color))
        .whitespace_normal();
    if let Some(weight) = weight {
        wrapper = wrapper.font_weight(weight);
    }
    wrapper.child(styled_text).into_any_element()
}

fn render_blocks(
    blocks: &[Block],
    gap: f32,
    on_copy: Option<&CopyHandler>,
    next_id: &mut usize,
) -> AnyElement {
    let children: Vec<AnyElement> = blocks
        .iter()
        .map(|block| render_block(block, on_copy, next_id))
        .collect();
    div()
        .flex()
        .flex_col()
        .gap(px(gap))
        .w_full()
        .min_w_0()
        .children(children)
        .into_any_element()
}

fn render_list(
    ordered: bool,
    start: u64,
    items: &[Vec<Block>],
    on_copy: Option<&CopyHandler>,
    next_id: &mut usize,
) -> AnyElement {
    let mut rows = Vec::new();
    for (index, blocks) in items.iter().enumerate() {
        let marker = if ordered {
            format!("{}.", start + index as u64)
        } else {
            "•".to_string()
        };
        rows.push(
            div()
                .flex()
                .flex_row()
                .items_start()
                .gap(px(8.))
                .w_full()
                .child(
                    div()
                        .w(px(16.))
                        .flex_shrink_0()
                        .text_right()
                        .text_size(px(12.))
                        .line_height(px(20.))
                        .text_color(rgb(if ordered { TEXT_DIM } else { ACCENT_DIM }))
                        .child(marker),
                )
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .child(render_blocks(blocks, 5., on_copy, next_id)),
                )
                .into_any_element(),
        );
    }

    div()
        .flex()
        .flex_col()
        .gap(px(4.))
        .w_full()
        .min_w_0()
        .children(rows)
        .into_any_element()
}

fn render_block(block: &Block, on_copy: Option<&CopyHandler>, next_id: &mut usize) -> AnyElement {
    match block {
        Block::Paragraph(spans) => render_inlines(spans, 13., 21., TEXT_SOFT, None),
        Block::Heading(level, spans) => {
            let (size, line_height, weight) = match level {
                1 => (18., 25., FontWeight::BOLD),
                2 => (15.5, 22., FontWeight::SEMIBOLD),
                3 => (14., 20., FontWeight::SEMIBOLD),
                _ => (13., 19.5, FontWeight::SEMIBOLD),
            };
            render_inlines(spans, size, line_height, TEXT, Some(weight))
        }
        Block::CodeBlock { lang, code } => {
            let mut container = div()
                .flex()
                .flex_col()
                .w_full()
                .min_w_0()
                .rounded_md()
                .bg(rgb(BG_CODE))
                .border_1()
                .border_color(rgb(BORDER_SOFT))
                .overflow_hidden();
            if lang.is_some() || on_copy.is_some() {
                let copy_button = on_copy.map(|handler| {
                    let handler = Arc::clone(handler);
                    let code_for_copy = code.clone();
                    let id = *next_id;
                    *next_id += 1;
                    div()
                        .id(("code-copy", id))
                        .px(px(5.))
                        .py(px(1.))
                        .rounded(px(4.))
                        .text_size(px(9.5))
                        .line_height(px(13.))
                        .text_color(rgb(TEXT_DIM))
                        .hover(|s| s.bg(rgb(BG_TOOL)).text_color(rgb(TEXT_SOFT)))
                        .cursor_pointer()
                        .on_click(move |_, window, cx| {
                            handler(&code_for_copy, window, cx);
                        })
                        .child("Copy")
                        .into_any_element()
                });
                container = container.child(
                    div()
                        .flex()
                        .flex_row()
                        .items_center()
                        .justify_between()
                        .w_full()
                        .px(px(10.))
                        .py(px(4.))
                        .bg(rgb(0x141713))
                        .border_b_1()
                        .border_color(rgb(BORDER_SOFT))
                        .text_size(px(10.5))
                        .line_height(px(15.))
                        .text_color(rgb(TEXT_DIM))
                        .child(lang.clone().unwrap_or_else(|| "code".to_string()))
                        .when(copy_button.is_some(), |el| {
                            el.child(copy_button.unwrap())
                        }),
                );
            }
            container
                .child(
                    div()
                        .w_full()
                        .min_w_0()
                        .px(px(12.))
                        .py(px(9.))
                        .font_family("monospace")
                        .text_size(px(11.5))
                        .line_height(px(18.))
                        .text_color(rgb(TEXT_SOFT))
                        .whitespace_normal()
                        .child(if code.is_empty() {
                            " ".to_string()
                        } else {
                            code.clone()
                        }),
                )
                .into_any_element()
        }
        Block::List {
            ordered,
            start,
            items,
        } => render_list(*ordered, *start, items, on_copy, next_id),
        Block::Quote(blocks) => div()
            .flex()
            .flex_row()
            .gap_2()
            .w_full()
            .min_w_0()
            .child(
                div()
                    .w(px(2.))
                    .flex_shrink_0()
                    .rounded_full()
                    .bg(rgb(0x3d4a32)),
            )
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .pl(px(4.))
                    .child(render_blocks(blocks, 6., on_copy, next_id)),
            )
            .into_any_element(),
        Block::Rule => div()
            .w_full()
            .h(px(1.))
            .bg(rgb(BORDER_SOFT))
            .into_any_element(),
        Block::Table { headers, rows } => {
            let header_row = div()
                .flex()
                .flex_row()
                .w_full()
                .bg(rgb(BG_ELEVATED))
                .border_b_1()
                .border_color(rgb(BORDER_SOFT))
                .children(headers.iter().map(|cell| {
                    div()
                        .flex_1()
                        .min_w_0()
                        .px(px(9.))
                        .py(px(6.))
                        .child(render_inlines(
                            cell,
                            11.8,
                            18.,
                            TEXT,
                            Some(FontWeight::SEMIBOLD),
                        ))
                        .into_any_element()
                }));
            let body_rows = rows.iter().map(|row| {
                div()
                    .flex()
                    .flex_row()
                    .w_full()
                    .border_b_1()
                    .border_color(rgb(BORDER_SOFT))
                    .children(row.iter().map(|cell| {
                        div()
                            .flex_1()
                            .min_w_0()
                            .px(px(9.))
                            .py(px(6.))
                            .child(render_inlines(cell, 12., 18., TEXT_SOFT, None))
                            .into_any_element()
                    }))
                    .into_any_element()
            });
            div()
                .flex()
                .flex_col()
                .w_full()
                .min_w_0()
                .rounded_md()
                .border_1()
                .border_color(rgb(BORDER_SOFT))
                .bg(rgb(BG_TOOL))
                .overflow_hidden()
                .child(header_row)
                .children(body_rows)
                .into_any_element()
        }
    }
}

/// Render CommonMark/GFM content into native GPUI elements.
pub fn markdown_view(text: &str, on_copy: Option<CopyHandler>) -> AnyElement {
    let blocks = parse_markdown(text);
    if blocks.is_empty() {
        return div()
            .w_full()
            .text_size(px(13.))
            .line_height(px(20.))
            .text_color(rgb(TEXT_SOFT))
            .whitespace_normal()
            .child(text.to_string())
            .into_any_element();
    }
    let mut next_id = 0;
    render_blocks(&blocks, 9., on_copy.as_ref(), &mut next_id)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_common_markdown_blocks() {
        let md = "# Title\n\nHello **bold** and `code` with [link](https://example.com).\n\n- one\n- two\n\n1. first\n2. second\n\n```rust\nfn main() {}\n```\n\n| A | B |\n|---|---|\n| 1 | 2 |\n";
        let blocks = parse_markdown(md);
        assert!(matches!(blocks[0], Block::Heading(1, _)));
        match &blocks[1] {
            Block::Paragraph(spans) => {
                assert!(spans.iter().any(|s| s.text.contains("bold") && s.style.bold));
                assert!(spans.iter().any(|s| s.text.contains("code") && s.style.code));
                assert!(spans.iter().any(|s| s.text.contains("link") && s.style.link));
            }
            other => panic!("expected paragraph, got {other:?}"),
        }
        assert!(matches!(
            &blocks[2],
            Block::List {
                ordered: false,
                items,
                ..
            } if items.len() == 2
        ));
        assert!(matches!(
            &blocks[3],
            Block::List {
                ordered: true,
                items,
                ..
            } if items.len() == 2
        ));
        assert!(matches!(
            &blocks[4],
            Block::CodeBlock { lang: Some(lang), code } if lang == "rust" && code == "fn main() {}"
        ));
        assert!(matches!(
            &blocks[5],
            Block::Table { headers, rows } if headers.len() == 2 && rows.len() == 1
        ));
    }

    #[test]
    fn handles_nested_lists_and_quotes() {
        let md = "> Quote\n\n- parent\n  - child\n\n- [x] done\n- [ ] todo\n";
        let blocks = parse_markdown(md);
        assert!(matches!(blocks[0], Block::Quote(_)));
        match &blocks[1] {
            Block::List { items, .. } => {
                // CommonMark keeps the nested item and the task items in one loose list.
                assert_eq!(items.len(), 3);
                assert!(items[0].iter().any(|b| matches!(b, Block::List { .. })));
            }
            other => panic!("expected list, got {other:?}"),
        }
    }
}
