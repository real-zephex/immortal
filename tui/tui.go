package tui

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"immortal/utils"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

type responseMsg string
type intermediateMsg string
type statusMsg string
type logMsg string
type sendErrorMsg string
type managerEventMsg struct{ env utils.Envelope }

type entryKind int

const (
	entryUser entryKind = iota
	entryAssistant
	entryToolLog
	entryError
	entryNotice
)

type chatEntry struct {
	kind entryKind
	text string
	id   string
}

type chatRunState struct {
	running    bool
	queueDepth int
}

const (
	defaultViewportHeight = 20
	minMessageWidth       = 20
	maxHistoryEntries     = 200
	maxInputLines         = 5
)

type tuiModel struct {
	db         *sql.DB
	ctx        context.Context
	cancel     context.CancelFunc
	eventsCh   chan<- utils.Event
	responseCh <-chan string
	manager    *utils.WebManager

	viewport viewport.Model
	textarea textarea.Model
	spinner  spinner.Model
	entries  []chatEntry
	width    int
	height   int

	thinking   bool
	pending    int
	statusText string
	history    []string
	historyIdx int
	aborted    bool

	chats        []utils.WebConversation
	activeChatID string
	chatDrafts   map[string]string
	chatRun      map[string]chatRunState
	chatUnread   map[string]bool
	menu         menuState

	model *string
}

// Init implements tea.Model.
func (m *tuiModel) Init() tea.Cmd {
	return tea.Batch(textarea.Blink, m.spinner.Tick, waitForResponse(m.ctx, m.responseCh))
}

func (m *tuiModel) headerView() string {
	width := max(m.width, 1)
	logo := LogoBadgeStyle.Render(" 🤖 IMMORTAL AGENT ")
	model := ModelBadgeStyle.Render(*m.model)

	var status string
	if m.thinking {
		status = StatusActiveStyle.Render(" ◐ THINKING ")
	} else if m.aborted {
		status = StatusErrorStyle.Render(" ⏹ ABORTED ")
	} else {
		status = StatusIdleStyle.Render(" ● READY ")
	}

	leftParts := []string{logo, " ", model, " ", status}
	if title := m.activeChatTitle(); title != "" {
		label := " 💬 " + title + " "
		if maxTitle := 22; len([]rune(label)) > maxTitle {
			label = " 💬 " + string([]rune(title)[:min(18, len([]rune(title)))]) + "… "
		}
		leftParts = append(leftParts, " ", ChatBadgeStyle.Render(label))
	}
	left := lipgloss.JoinHorizontal(lipgloss.Center, leftParts...)
	right := SubtleStyle.Render("Ctrl+P: Menu │ Esc: Stop │ /help: Commands")

	// Drop the keyboard hint on narrow terminals so the header never wraps.
	if lipgloss.Width(left)+lipgloss.Width(right)+1 > width {
		right = ""
	}
	gapWidth := max(width-lipgloss.Width(left)-lipgloss.Width(right), 1)
	spacer := strings.Repeat(" ", gapWidth)

	topBar := lipgloss.JoinHorizontal(lipgloss.Center, left, spacer, right)
	topBar = ansi.Truncate(topBar, width, "")
	return HeaderStyle.Width(width).Render(topBar)
}

func (m *tuiModel) renderContent() string {
	width := m.contentWidth()
	var sb strings.Builder
	for _, entry := range m.entries {
		switch entry.kind {
		case entryUser:
			sb.WriteString(formatUserMessage(entry.text, width))
		case entryAssistant:
			sb.WriteString(formatAssistantMessage(entry.text, width))
		case entryToolLog:
			sb.WriteString(formatToolLog(entry.text, width))
		case entryError:
			sb.WriteString(formatErrorMessage(entry.text, width))
		default:
			sb.WriteString(clampBlock(entry.text, width))
		}
	}
	return sb.String()
}

func (m *tuiModel) contentWidth() int {
	width := m.viewport.Width
	if width <= 0 {
		width = m.width
	}
	if width <= 0 {
		width = 80
	}
	return width
}

func (m *tuiModel) addEntry(kind entryKind, text string) {
	m.entries = append(m.entries, chatEntry{kind: kind, text: text})
}

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			m.cancel()
			return m, tea.Quit
		}
		if m.menu.mode != menuClosed {
			if msg.String() == "ctrl+p" {
				m.closeMenu()
				return m, nil
			}
			return m, m.handleMenuKey(msg)
		}
		switch msg.String() {
		case "ctrl+p":
			m.openMenuMain()
			return m, nil

		case "up":
			if m.textarea.Line() == 0 || m.textarea.LineCount() <= 1 {
				if len(m.history) > 0 && m.historyIdx > 0 {
					m.historyIdx--
					m.textarea.SetValue(m.history[m.historyIdx])
					m.adjustInputHeight()
					m.resize(m.width, m.height)
				}
				return m, nil
			}
			m.textarea, cmd = m.textarea.Update(msg)
			return m, cmd

		case "down":
			if m.textarea.Line() == m.textarea.LineCount()-1 || m.textarea.LineCount() <= 1 {
				if len(m.history) > 0 && m.historyIdx < len(m.history)-1 {
					m.historyIdx++
					m.textarea.SetValue(m.history[m.historyIdx])
					m.adjustInputHeight()
					m.resize(m.width, m.height)
				} else {
					m.historyIdx = len(m.history)
					m.textarea.Reset()
					m.adjustInputHeight()
					m.resize(m.width, m.height)
				}
				return m, nil
			}
			m.textarea, cmd = m.textarea.Update(msg)
			return m, cmd

		case "pgup", "pgdown":
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd

		case "esc":
			if m.manager != nil && m.activeChatID != "" {
				// Esc cancels only the active chat's run (and drops its queued
				// messages); other chats keep running in the background.
				running := m.manager.IsRunning(m.activeChatID)
				if running || m.thinking {
					m.aborted = true
					m.pending = 0
					m.thinking = false
					m.statusText = ""
					m.manager.CancelConversation(m.activeChatID)
					m.resize(m.width, m.height)
				}
				return m, nil
			}
			if m.thinking {
				m.aborted = true
				m.pending = 0
				m.thinking = false
				m.statusText = ""
				select {
				case utils.AbortCh <- struct{}{}:
				default:
				}
				m.resize(m.width, m.height)
			}
			return m, nil

		case "alt+enter", "ctrl+j", "shift+enter":
			m.textarea.InsertString("\n")
			m.adjustInputHeight()
			m.resize(m.width, m.height)
			return m, nil

		case "enter":
			if msg.Alt {
				m.textarea.InsertString("\n")
				m.adjustInputHeight()
				m.resize(m.width, m.height)
				return m, nil
			}

			input := strings.TrimSpace(m.textarea.Value())
			if input == "" {
				return m, nil
			}

			m.textarea.Reset()
			m.adjustInputHeight()
			m.addHistory(input)
			return m, m.submitInput(input)

		default:
			if !isTextInputKey(msg) {
				return m, nil
			}
			m.textarea, cmd = m.textarea.Update(msg)
			m.adjustInputHeight()
			m.resize(m.width, m.height)
			cmds = append(cmds, cmd)
		}

	case managerEventMsg:
		wasThinking := m.thinking
		m.handleManagerEvent(msg.env)
		if !wasThinking && m.thinking {
			cmds = append(cmds, m.spinner.Tick)
		}
		return m, tea.Batch(cmds...)

	case intermediateMsg:
		intermediateText := string(msg)
		if intermediateText != "" {
			m.addEntry(entryAssistant, intermediateText)
			m.viewport.SetContent(m.renderContent())
			m.viewport.GotoBottom()
		}
		return m, nil

	case responseMsg:
		if m.manager != nil {
			// Background tasks (local scheduler / messages.txt) still arrive
			// through the legacy response channel while chat runs use the
			// shared conversation manager and its own event stream.
			responseText := string(msg)
			if responseText != "" {
				m.addEntry(entryAssistant, responseText)
				m.refreshViewport(true)
			}
			return m, waitForResponse(m.ctx, m.responseCh)
		}
		if m.aborted {
			m.aborted = false
			m.addEntry(entryNotice, SubtleStyle.Render("\n⏹ Task aborted.\n"))
			m.viewport.SetContent(m.renderContent())
			m.viewport.GotoBottom()
			return m, waitForResponse(m.ctx, m.responseCh)
		}
		if m.pending > 0 {
			m.pending--
		}
		m.thinking = m.pending > 0
		m.resize(m.width, m.height)
		m.statusText = pendingStatus(m.pending)
		responseText := string(msg)
		if responseText != "" {
			m.addEntry(entryAssistant, responseText)
		} else {
			m.addEntry(entryNotice, SubtleStyle.Render("\nNo response returned.\n"))
		}
		m.viewport.SetContent(m.renderContent())
		m.viewport.GotoBottom()
		return m, waitForResponse(m.ctx, m.responseCh)

	case statusMsg:
		if m.thinking {
			m.statusText = string(msg)
		}
		return m, nil

	case logMsg:
		m.addEntry(entryToolLog, string(msg))
		m.viewport.SetContent(m.renderContent())
		m.viewport.GotoBottom()
		return m, nil

	case sendErrorMsg:
		if m.pending > 0 {
			m.pending--
		}
		m.thinking = m.pending > 0
		m.resize(m.width, m.height)
		m.statusText = pendingStatus(m.pending)
		m.addEntry(entryError, string(msg))
		m.viewport.SetContent(m.renderContent())
		m.viewport.GotoBottom()
		return m, nil

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.resize(msg.Width, msg.Height)
		m.viewport.SetContent(m.renderContent())
		m.viewport.GotoBottom()
		return m, nil

	case spinner.TickMsg:
		if m.thinking {
			m.spinner, cmd = m.spinner.Update(msg)
			cmds = append(cmds, cmd)
		}
		return m, tea.Batch(cmds...)
	}

	m.viewport, cmd = m.viewport.Update(msg)
	cmds = append(cmds, cmd)

	return m, tea.Batch(cmds...)
}

func (m *tuiModel) addHistory(input string) {
	if input == "" {
		return
	}
	if len(m.history) == 0 || m.history[len(m.history)-1] != input {
		m.history = append(m.history, input)
	}
	if len(m.history) > maxHistoryEntries {
		m.history = append([]string(nil), m.history[len(m.history)-maxHistoryEntries:]...)
	}
	m.historyIdx = len(m.history)
}

func (m *tuiModel) adjustInputHeight() {
	lines := strings.Split(m.textarea.Value(), "\n")
	numLines := min(max(len(lines), 1), maxInputLines)
	// if numLines < 1 {
	// 	numLines = 1
	// }
	// if numLines > maxInputLines {
	// 	numLines = maxInputLines
	// }
	if m.textarea.Height() != numLines {
		m.textarea.SetHeight(numLines)
	}
}

func (m *tuiModel) resize(width, height int) {
	headerHeight := lipgloss.Height(m.headerView())
	statusLines := 0
	if m.thinking {
		statusLines = 1
	}

	promptPrefix := PromptStyle.Render("❯") + " "
	promptWidth := lipgloss.Width(promptPrefix)

	inputWidth := max(1, width-promptWidth-6)
	m.textarea.SetWidth(inputWidth)

	m.adjustInputHeight()
	inputBoxHeight := m.textarea.Height() + 2

	m.viewport.Width = max(1, width)
	m.viewport.Height = max(1, height-headerHeight-statusLines-inputBoxHeight-1)
}

func (m *tuiModel) View() string {
	if m.width == 0 || m.height == 0 {
		return "Initializing..."
	}
	width := max(m.width, 1)

	header := m.headerView()
	vpView := ViewportStyle.Render(m.viewport.View())
	statusLine := ""
	if m.thinking {
		statusLine = " " + m.spinner.View() + " " + StatusStyle.Render(m.statusText)
		statusLine = ansi.Truncate(statusLine, width, "")
	}

	promptPrefix := PromptStyle.Render("❯") + " "
	inputView := promptPrefix + m.textarea.View()

	boxStyle := InputBoxStyle
	if m.thinking {
		boxStyle = InputBoxActiveStyle
	}
	box := boxStyle.Width(max(10, width-4)).Render(inputView)

	parts := []string{header, vpView}
	if statusLine != "" {
		parts = append(parts, statusLine)
	}
	parts = append(parts, box)
	out := strings.Join(parts, "\n")

	// Never let the view grow taller than the terminal: trim from the top of
	// the scrollable viewport if needed (bottom-anchored content is kept).
	lines := strings.Split(out, "\n")
	if len(lines) > m.height {
		excess := len(lines) - m.height
		vpLines := strings.Split(vpView, "\n")
		if keep := len(vpLines) - excess; keep >= 1 {
			parts[1] = strings.Join(vpLines[len(vpLines)-keep:], "\n")
			out = strings.Join(parts, "\n")
			lines = strings.Split(out, "\n")
		}
		if len(lines) > m.height {
			lines = lines[len(lines)-m.height:]
			out = strings.Join(lines, "\n")
		}
	}

	if m.menu.mode != menuClosed {
		out = overlayModal(out, m.renderMenu(), width)
	}

	// Truncate (never wrap) any remaining over-wide lines so the terminal
	// cannot reflow them and corrupt the alt-screen layout.
	return truncateLines(out, width)
}

func waitForResponse(ctx context.Context, responseCh <-chan string) tea.Cmd {
	if responseCh == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case <-ctx.Done():
			return responseMsg("")
		case resp, ok := <-responseCh:
			if !ok {
				return responseMsg("")
			}
			return responseMsg(resp)
		}
	}
}

func sendUserMessage(ctx context.Context, eventsCh chan<- utils.Event, input string) tea.Cmd {
	return func() tea.Msg {
		if eventsCh == nil {
			return sendErrorMsg("Unable to send message: event channel is not available.")
		}
		select {
		case eventsCh <- utils.Event{Type: utils.EventTypeUserMessage, Payload: input}:
			return nil
		case <-ctx.Done():
			err := ctx.Err()
			if err == nil {
				err = errors.New("context cancelled")
			}
			return sendErrorMsg("Unable to send message: " + err.Error())
		}
	}
}

func pendingStatus(pending int) string {
	switch {
	case pending <= 0:
		return ""
	case pending == 1:
		return "Processing..."
	default:
		return fmt.Sprintf("Processing %d messages...", pending)
	}
}

func isTextInputKey(msg tea.KeyMsg) bool {
	switch msg.Type {
	case tea.KeyRunes:
		if msg.Paste {
			return areSafePasteRunes(msg.Runes)
		}
		return !msg.Alt && arePrintableRunes(msg.Runes) && !looksLikeTerminalControlFragment(msg.Runes)
	case tea.KeySpace, tea.KeyBackspace, tea.KeyDelete, tea.KeyLeft, tea.KeyRight,
		tea.KeyHome, tea.KeyEnd, tea.KeyCtrlA, tea.KeyCtrlB, tea.KeyCtrlD,
		tea.KeyCtrlE, tea.KeyCtrlF, tea.KeyCtrlH, tea.KeyCtrlK, tea.KeyCtrlU,
		tea.KeyCtrlV, tea.KeyCtrlW, tea.KeyEnter:
		return true
	default:
		return false
	}
}

func arePrintableRunes(runes []rune) bool {
	if len(runes) == 0 {
		return false
	}
	for _, r := range runes {
		if r < ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

func areSafePasteRunes(runes []rune) bool {
	if len(runes) == 0 {
		return false
	}
	for _, r := range runes {
		switch r {
		case '\t', '\n', '\r':
			continue
		case 0x1b, 0x7f:
			return false
		default:
			if r < ' ' {
				return false
			}
		}
	}
	return true
}

func looksLikeTerminalControlFragment(runes []rune) bool {
	fragment := string(runes)
	if strings.HasPrefix(fragment, "[<") && strings.Contains(fragment, ";") {
		return true
	}
	return strings.HasPrefix(fragment, "[M")
}

func RunTUI(ctx context.Context, cancel context.CancelFunc, db *sql.DB, manager *utils.WebManager, eventsCh chan<- utils.Event, responseCh <-chan string, model *string) {
	defer cancel()

	ta := textarea.New()
	ta.Placeholder = "Ask immortal agent something... (Alt+Enter for new line)"
	ta.Prompt = ""
	ta.ShowLineNumbers = false
	ta.CharLimit = 4096
	ta.SetHeight(1)
	ta.Focus()
	ta.FocusedStyle.Base = lipgloss.NewStyle()
	ta.BlurredStyle.Base = lipgloss.NewStyle()
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Placeholder = lipgloss.NewStyle().Foreground(ColorOverlay)
	ta.FocusedStyle.Text = lipgloss.NewStyle().Foreground(ColorText)

	s := spinner.New()
	s.Spinner = spinner.Dot
	s.Style = lipgloss.NewStyle().Foreground(ColorMauve)

	termWidth, _, err := getTermSize()
	if err != nil || termWidth < 40 {
		termWidth = 80
	}
	promptPrefix := PromptStyle.Render("❯") + " "
	ta.SetWidth(max(1, termWidth-lipgloss.Width(promptPrefix)-6))

	vp := viewport.New(max(1, termWidth-4), defaultViewportHeight)
	vp.KeyMap.Up = key.NewBinding()
	vp.KeyMap.Down = key.NewBinding()
	vp.KeyMap.HalfPageUp = key.NewBinding()
	vp.KeyMap.HalfPageDown = key.NewBinding()
	vp.KeyMap.PageUp = key.NewBinding(key.WithKeys("pgup"))
	vp.KeyMap.PageDown = key.NewBinding(key.WithKeys("pgdown"))

	m := &tuiModel{
		db:         db,
		ctx:        ctx,
		cancel:     cancel,
		eventsCh:   eventsCh,
		responseCh: responseCh,
		manager:    manager,
		textarea:   ta,
		spinner:    s,
		viewport:   vp,
		model:      model,
	}
	m.initializeChats()

	var envCh <-chan utils.Envelope
	var unsubscribeManager func()
	if manager != nil {
		envCh, unsubscribeManager = manager.Subscribe(1024)
	}
	if unsubscribeManager != nil {
		defer unsubscribeManager()
	}

	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())

	if envCh != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case env, ok := <-envCh:
					if !ok {
						return
					}
					p.Send(managerEventMsg{env: env})
				}
			}
		}()
	}

	prevPrintHook := utils.PrintHook
	prevStatusHook := utils.StatusHook
	prevDebugHook := utils.DebugHook
	prevIntermediateHook := utils.IntermediateHook

	utils.PrintHook = func(text string) { p.Send(logMsg(text)) }
	utils.StatusHook = func(status string) { p.Send(statusMsg(status)) }
	utils.DebugHook = func(string) {}
	utils.IntermediateHook = func(text string) { p.Send(intermediateMsg(text)) }

	defer func() {
		utils.PrintHook = prevPrintHook
		utils.StatusHook = prevStatusHook
		utils.DebugHook = prevDebugHook
		utils.IntermediateHook = prevIntermediateHook
	}()

	if _, err := p.Run(); err != nil {
		fmt.Printf("TUI error: %v\n", err)
	}
}

func formatHelpMenu() string {
	var sb strings.Builder
	sb.WriteString("\n" + AssistantHeaderStyle.Render("✦ IMMORTAL AGENT COMMANDS") + "\n\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/menu") + "        " + SubtleStyle.Render("Open the on-screen command menu") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/new [title]") + " " + SubtleStyle.Render("Create and switch to a new chat") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/chats") + "        " + SubtleStyle.Render("Browse, switch, rename, or delete chats") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/rename") + "      " + SubtleStyle.Render("Rename the current chat") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/delete") + "      " + SubtleStyle.Render("Delete the current chat") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/clear") + "       " + SubtleStyle.Render("Clear current chat (/clear all for all chats)") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/help") + "        " + SubtleStyle.Render("Show this help menu") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/memories") + "    " + SubtleStyle.Render("List long-term user memories stored in DB") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/tasks") + "       " + SubtleStyle.Render("List active background scheduled tasks") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/status") + "      " + SubtleStyle.Render("Show system status & session stats") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/model <name>") + " " + SubtleStyle.Render("Change the active model") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/exit") + "        " + SubtleStyle.Render("Exit the application") + "\n\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("Ctrl+P") + "      " + SubtleStyle.Render("Open the command / chat menu") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("Alt+Enter") + "   " + SubtleStyle.Render("Insert line break in input box") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("Esc") + "          " + SubtleStyle.Render("Stop the active chat run / drop its queued messages") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("↑ / ↓") + "        " + SubtleStyle.Render("Navigate prompt history / multiline cursor") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("PgUp/Dn") + "      " + SubtleStyle.Render("Scroll conversation window") + "\n\n")
	return sb.String()
}

func formatUserMessage(text string, width int) string {
	header := UserHeaderStyle.Render("❯ YOU")
	wrapLimit := max(width-4, 1)
	wrappedInput := wrapText(text, wrapLimit)
	lines := strings.Split(wrappedInput, "\n")
	var formatted strings.Builder
	formatted.WriteString("\n" + header + "\n")
	for _, line := range lines {
		formatted.WriteString(UserMsgStyle.Render(line) + "\n")
	}
	return formatted.String()
}

func formatAssistantMessage(text string, width int) string {
	header := AssistantHeaderStyle.Render("✦ ASSISTANT")
	innerWidth := max(width-2, 1) // AssistantMsgStyle adds a left border + padding
	rendered := renderToStringWithWidth(text, innerWidth)
	rendered = clampBlock(rendered, innerWidth)
	lines := strings.Split(rendered, "\n")
	var formatted strings.Builder
	formatted.WriteString("\n" + header + "\n")
	for _, line := range lines {
		formatted.WriteString(AssistantMsgStyle.Render(line) + "\n")
	}
	return formatted.String()
}

func formatErrorMessage(text string, width int) string {
	return "\n" + ErrorMsgStyle.Render(clampBlock(text, max(width, 1))) + "\n"
}

func formatToolLog(text string, width int) string {
	width = max(width, 1)
	cleanText := text
	cleanText = strings.TrimPrefix(cleanText, "🔧 ")
	cleanText = strings.TrimPrefix(cleanText, "✦ ")
	cleanText = strings.TrimSpace(cleanText)

	// ToolBoxStyle adds a left border + left padding (2 columns).
	boxWidth := max(width-2, 1)

	if strings.HasPrefix(cleanText, "[ERROR]") {
		inner := ToolTagStyle.Foreground(ColorRed).Render("✕ ERROR") + " " + ErrorMsgStyle.Render(cleanText)
		inner = ansi.Wrap(inner, boxWidth, "")
		return "\n" + ToolBoxStyle.BorderForeground(ColorRed).Render(inner) + "\n"
	}

	if strings.HasPrefix(cleanText, "TOOL:") {
		parts := strings.SplitN(cleanText, "|||", 3)
		if len(parts) == 3 {
			toolName := strings.TrimPrefix(parts[0], "TOOL:")
			summary := parts[1]
			details := parts[2]
			return formatStructuredToolLog(toolName, summary, details, width)
		}
	}

	inner := ToolTagStyle.Render("⚡ TOOL") + " " + ToolCallStyle.Render(cleanText)
	inner = ansi.Wrap(inner, boxWidth, "")
	return "\n" + ToolBoxStyle.Render(inner) + "\n"
}

func formatStructuredToolLog(toolName, summary, details string, width int) string {
	width = max(width, 1)
	icon := "⚡"
	toolColor := ColorTeal

	switch toolName {
	case "bash_tool":
		icon = "⟩"
		toolColor = ColorBlue
	case "web_search":
		icon = "🔍"
		toolColor = ColorCyan
	case "url_fetch":
		icon = "📄"
		toolColor = ColorCyan
	case "mail":
		icon = "✉"
		toolColor = ColorPeach
	case "memory_add", "memory_view", "memory_update", "memory_delete":
		icon = "🧠"
		toolColor = ColorLavender
	case "spawn_agents":
		icon = "⧉"
		toolColor = ColorGreen
	case "schedule_task", "local_schedule_task", "cancel_task", "local_cancel_task":
		icon = "⏰"
		toolColor = ColorYellow
	case "send_document_over_telegram", "send_image_over_telegram":
		icon = "📎"
		toolColor = ColorMauve
	case "list_scheduled_tasks", "local_list_scheduled_tasks":
		icon = "📋"
		toolColor = ColorYellow
	}

	nameStyle := lipgloss.NewStyle().Foreground(toolColor).Bold(true)
	summaryStyle := lipgloss.NewStyle().Foreground(ColorSubtext)

	var sb strings.Builder
	sb.WriteString("\n")
	header := ToolTagStyle.Render(icon) + " " + nameStyle.Render(toolName) + " " + summaryStyle.Render(summary)
	header = ansi.Wrap(header, width, "")
	sb.WriteString(header + "\n")

	if details != "" {
		innerWidth := max(width-2, 1) // details are prefixed with two spaces
		for line := range strings.SplitSeq(details, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			wrapped := ansi.Wrap(line, innerWidth, "")
			for _, detailLine := range strings.Split(wrapped, "\n") {
				sb.WriteString("  " + SubtleStyle.Render(detailLine) + "\n")
			}
		}
	}

	return sb.String() + "\n"
}

func renderToStringWithWidth(text string, width int) string {
	if width < 1 {
		width = 1
	}
	r, err := glamour.NewTermRenderer(
		glamour.WithAutoStyle(),
		glamour.WithWordWrap(width),
	)
	if err != nil {
		return text
	}
	out, err := r.Render(text)
	if err != nil {
		return text
	}
	return strings.Trim(out, " \n\t")
}

// clampBlock wraps every line of text (including ANSI-styled text) to width.
func clampBlock(text string, width int) string {
	if width <= 0 || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	changed := false
	for i, line := range lines {
		if ansi.StringWidth(line) > width {
			lines[i] = ansi.Wrap(line, width, "")
			changed = true
		}
	}
	if !changed {
		return text
	}
	return strings.Join(lines, "\n")
}

// truncateLines cuts any line wider than width without adding new lines.
func truncateLines(text string, width int) string {
	if width <= 0 || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if ansi.StringWidth(line) > width {
			lines[i] = ansi.Truncate(line, width, "")
		}
	}
	return strings.Join(lines, "\n")
}

func wrapText(text string, limit int) string {
	if limit <= 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	var wrappedLines []string

	for _, line := range lines {
		if lipgloss.Width(line) <= limit {
			wrappedLines = append(wrappedLines, line)
			continue
		}
		words := strings.Fields(line)
		if len(words) == 0 {
			wrappedLines = append(wrappedLines, "")
			continue
		}
		var currentLine string
		for _, word := range words {
			nextWidth := lipgloss.Width(word)
			if currentLine != "" {
				nextWidth += lipgloss.Width(currentLine) + 1
			}
			if nextWidth > limit {
				if currentLine != "" {
					wrappedLines = append(wrappedLines, currentLine)
				}
				for lipgloss.Width(word) > limit {
					part, rest := splitByDisplayWidth(word, limit)
					wrappedLines = append(wrappedLines, part)
					word = rest
				}
				currentLine = word
			} else {
				if currentLine == "" {
					currentLine = word
				} else {
					currentLine += " " + word
				}
			}
		}
		if currentLine != "" {
			wrappedLines = append(wrappedLines, currentLine)
		}
	}
	return strings.Join(wrappedLines, "\n")
}

func splitByDisplayWidth(text string, limit int) (string, string) {
	if limit <= 0 {
		return "", text
	}
	width := 0
	for idx, r := range text {
		rw := lipgloss.Width(string(r))
		if width+rw > limit {
			if idx == 0 {
				return text[:idx+len(string(r))], text[idx+len(string(r)):]
			}
			return text[:idx], text[idx:]
		}
		width += rw
	}
	return text, ""
}

func extractRoleContent(param any) (string, string) {
	data, err := json.Marshal(param)
	if err != nil {
		return "", ""
	}
	var msg map[string]any
	if err := json.Unmarshal(data, &msg); err != nil {
		return "", ""
	}
	role, _ := msg["role"].(string)
	content := ""
	if c, ok := msg["content"].(string); ok {
		content = c
	}
	return role, content
}

func getTermSize() (int, int, error) {
	return term.GetSize(int(os.Stdin.Fd()))
}
