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

	left := lipgloss.JoinHorizontal(lipgloss.Center, logo, " ", model, " ", status)
	right := SubtleStyle.Render("Alt+Enter: Newline │ Esc: Abort │ /help: Commands │ Ctrl+C: Exit")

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
		switch msg.String() {
		case "ctrl+c":
			m.cancel()
			return m, tea.Quit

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
			if m.thinking {
				m.aborted = true
				m.pending = 0
				m.thinking = false
				m.resize(m.width, m.height)
				m.statusText = ""
				select {
				case utils.AbortCh <- struct{}{}:
				default:
				}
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

			if input == "/exit" || input == "/quit" {
				m.cancel()
				return m, tea.Quit
			}

			if strings.HasPrefix(input, "/model") {
				newModel := strings.TrimSpace(strings.TrimPrefix(input, "/model"))
				if newModel == "" {
					m.addEntry(entryError, "Usage: /model <model-name>")
					m.viewport.SetContent(m.renderContent())
					m.viewport.GotoBottom()
					m.resize(m.width, m.height)
					return m, nil
				}
				utils.SetModel(newModel)
				*m.model = newModel
				m.addEntry(entryNotice, "\n"+StatusStyle.Render("Model changed to: "+newModel)+"\n")
				m.viewport.SetContent(m.renderContent())
				m.viewport.GotoBottom()
				m.resize(m.width, m.height)
				return m, nil
			} else if strings.HasPrefix(input, "/") {
				switch input {
				// fmt.Fprintf(&sb, "\n%s\n", AssistantHeaderStyle.Render("✦ STORED MEMORIES"))
				case "/help":
					m.addEntry(entryNotice, formatHelpMenu())
					m.viewport.SetContent(m.renderContent())
					m.viewport.GotoBottom()
					m.resize(m.width, m.height)
					return m, nil
				case "/clear":
					utils.ClearConversations(m.db)
					m.entries = nil
					m.viewport.SetContent("")
					m.viewport.GotoBottom()
					m.statusText = "Conversation cleared"
					m.resize(m.width, m.height)
					return m, nil
				case "/memories":
					records, err := utils.ListMemories(m.ctx, m.db)
					var content string
					if err != nil {
						content = ErrorMsgStyle.Render("Failed to load memories: " + err.Error())
					} else if len(records) == 0 {
						content = SubtleStyle.Render("No stored memories found.")
					} else {
						var sb strings.Builder
						fmt.Fprintf(&sb, "\n%s\n", AssistantHeaderStyle.Render("✦ STORED MEMORIES"))
						// sb.WriteString("\n" + AssistantHeaderStyle.Render("✦ STORED MEMORIES") + "\n")
						// sb.WriteString(SubtleStyle.Render("  Use full ID with memory_delete tool\n") + "\n")
						fmt.Fprintf(&sb, "\n%s\n", SubtleStyle.Render("  Use full ID with memory_delete tool\n"))
						for _, r := range records {
							// sb.WriteString("  " + KeyBadgeStyle.Render(r.ID) + " " + r.Content + "\n")
							fmt.Fprintf(&sb, "  %s %s\n", KeyBadgeStyle.Render(r.ID), r.Content)
						}
						content = sb.String()
					}
					m.addEntry(entryNotice, content+"\n")
					m.viewport.SetContent(m.renderContent())
					m.viewport.GotoBottom()
					m.resize(m.width, m.height)
					return m, nil
				case "/tasks":
					tasks := utils.ListLocalTasks()
					var content string
					if len(tasks) == 0 {
						content = SubtleStyle.Render("No active scheduled tasks.")
					} else {
						var sb strings.Builder
						sb.WriteString("\n" + AssistantHeaderStyle.Render("✦ SCHEDULED TASKS") + "\n\n")
						for _, t := range tasks {
							repeatStr := "one-shot"
							if t.Repeat {
								repeatStr = "repeating"
							}
							fmt.Fprintf(&sb, "  %s %s (every %s, %s)\n",
								KeyBadgeStyle.Render(t.ID),
								t.Task,
								t.Interval.String(),
								repeatStr)
						}
						content = sb.String()
					}
					m.addEntry(entryNotice, content+"\n")
					m.viewport.SetContent(m.renderContent())
					m.viewport.GotoBottom()
					m.resize(m.width, m.height)
					return m, nil
				case "/status":
					var sb strings.Builder
					sb.WriteString("\n" + AssistantHeaderStyle.Render("✦ SYSTEM STATUS") + "\n\n")
					sb.WriteString("  " + KeyBadgeStyle.Render("Model") + "        " + *m.model + "\n")
					sb.WriteString("  " + KeyBadgeStyle.Render("Base URL") + "     https://openrouter.ai/api/v1\n")
					fmt.Fprintf(&sb, "  %s     %d messages in current session\n", KeyBadgeStyle.Render("Messages"), len(m.entries))
					tasks := utils.ListLocalTasks()
					fmt.Fprintf(&sb, "  %s        %d active background tasks\n", KeyBadgeStyle.Render("Tasks"), len(tasks))
					m.addEntry(entryNotice, sb.String()+"\n")
					m.viewport.SetContent(m.renderContent())
					m.viewport.GotoBottom()
					m.resize(m.width, m.height)
					return m, nil
				default:
					m.addEntry(entryError, "Unknown command: "+input)
					m.viewport.SetContent(m.renderContent())
					m.viewport.GotoBottom()
					m.resize(m.width, m.height)
					return m, nil
				}
			}

			m.addEntry(entryUser, input)
			m.viewport.SetContent(m.renderContent())
			m.viewport.GotoBottom()

			m.thinking = true
			m.resize(m.width, m.height)
			m.pending++
			m.statusText = pendingStatus(m.pending)
			return m, tea.Batch(m.spinner.Tick, sendUserMessage(m.ctx, m.eventsCh, input))

		default:
			if !isTextInputKey(msg) {
				return m, nil
			}
			m.textarea, cmd = m.textarea.Update(msg)
			m.adjustInputHeight()
			m.resize(m.width, m.height)
			cmds = append(cmds, cmd)
		}

	case intermediateMsg:
		intermediateText := string(msg)
		if intermediateText != "" {
			m.addEntry(entryAssistant, intermediateText)
			m.viewport.SetContent(m.renderContent())
			m.viewport.GotoBottom()
		}
		return m, nil

	case responseMsg:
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

func RunTUI(ctx context.Context, cancel context.CancelFunc, db *sql.DB, eventsCh chan<- utils.Event, responseCh <-chan string, model *string) {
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
		textarea:   ta,
		spinner:    s,
		viewport:   vp,
		model:      model,
	}

	params := utils.LoadConversation(db, "default")
	if params != nil {
		for _, param := range params {
			role, content := extractRoleContent(param)
			if role == "" || content == "" {
				continue
			}
			switch role {
			case "user":
				m.addEntry(entryUser, content)
				m.addHistory(content)
			case "assistant":
				m.addEntry(entryAssistant, content)
			}
		}
	}

	m.viewport.SetContent(m.renderContent())
	m.viewport.GotoBottom()

	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())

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
	sb.WriteString("  " + KeyBadgeStyle.Render("/help") + "        " + SubtleStyle.Render("Show this help menu") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/clear") + "       " + SubtleStyle.Render("Clear conversation history & context") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/memories") + "    " + SubtleStyle.Render("List long-term user memories stored in DB") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/tasks") + "       " + SubtleStyle.Render("List active background scheduled tasks") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/status") + "      " + SubtleStyle.Render("Show system status & session stats") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("/exit") + "        " + SubtleStyle.Render("Exit the application") + "\n\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("Alt+Enter") + "   " + SubtleStyle.Render("Insert line break in input box") + "\n")
	sb.WriteString("  " + KeyBadgeStyle.Render("Esc") + "          " + SubtleStyle.Render("Abort active task or tool execution") + "\n")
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
