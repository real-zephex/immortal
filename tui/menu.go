package tui

import (
	"fmt"
	"strings"

	"immortal/utils"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type menuMode int

const (
	menuClosed menuMode = iota
	menuMain
	menuChats
	menuRename
	menuModel
	menuConfirmDelete
)

type menuItem struct {
	id    string
	label string
	desc  string
}

type menuSection struct {
	title string
	items []menuItem
}

type menuState struct {
	mode          menuMode
	cursor        int
	offset        int
	input         string
	err           string
	targetID      string
	targetTitle   string
	confirmCursor int
	returnToChats bool
}

func mainMenuSections() []menuSection {
	return []menuSection{
		{
			title: "CHAT",
			items: []menuItem{
				{id: "new_chat", label: "New chat", desc: "create and switch"},
				{id: "chats", label: "Switch chat", desc: "browse and manage"},
				{id: "rename_chat", label: "Rename current chat", desc: ""},
				{id: "clear_chat", label: "Clear current chat", desc: ""},
				{id: "delete_chat", label: "Delete current chat", desc: ""},
			},
		},
		{
			title: "AGENT",
			items: []menuItem{
				{id: "model", label: "Change model", desc: ""},
				{id: "memories", label: "Memories", desc: ""},
				{id: "tasks", label: "Scheduled tasks", desc: ""},
				{id: "status", label: "Status", desc: ""},
			},
		},
		{
			title: "APP",
			items: []menuItem{
				{id: "help", label: "Help", desc: ""},
				{id: "exit", label: "Exit", desc: ""},
			},
		},
	}
}

func mainMenuItems() []menuItem {
	var out []menuItem
	for _, sec := range mainMenuSections() {
		out = append(out, sec.items...)
	}
	return out
}

func (m *tuiModel) openMenuMain() {
	m.menu = menuState{mode: menuMain}
	if m.db != nil {
		m.refreshChatList()
	}
	if m.width > 0 && m.height > 0 {
		m.resize(m.width, m.height)
	}
}

func (m *tuiModel) closeMenu() {
	m.menu = menuState{}
	if m.width > 0 && m.height > 0 {
		m.resize(m.width, m.height)
	}
}

func (m *tuiModel) openMenuChats() {
	if m.db != nil {
		m.refreshChatList()
	}
	m.menu = menuState{mode: menuChats}
	for i, c := range m.chats {
		if c.ID == m.activeChatID {
			m.menu.cursor = i
			break
		}
	}
	m.syncChatMenuWindow()
	if m.width > 0 && m.height > 0 {
		m.resize(m.width, m.height)
	}
}

func (m *tuiModel) focusChatCursor(id string) {
	for i, c := range m.chats {
		if c.ID == id {
			m.menu.cursor = i
			return
		}
	}
	if m.menu.cursor >= len(m.chats) {
		m.menu.cursor = max(0, len(m.chats)-1)
	}
}

func (m *tuiModel) openRename(id, title string, returnToChats bool) {
	m.menu = menuState{
		mode:          menuRename,
		input:         title,
		targetID:      id,
		targetTitle:   title,
		returnToChats: returnToChats,
	}
	if m.width > 0 && m.height > 0 {
		m.resize(m.width, m.height)
	}
}

func (m *tuiModel) openModelInput() {
	current := ""
	if m.model != nil {
		current = *m.model
	}
	m.menu = menuState{mode: menuModel, input: current}
	if m.width > 0 && m.height > 0 {
		m.resize(m.width, m.height)
	}
}

func (m *tuiModel) openConfirmDelete(id, title string, returnToChats bool) {
	m.menu = menuState{
		mode:          menuConfirmDelete,
		targetID:      id,
		targetTitle:   title,
		returnToChats: returnToChats,
	}
	if m.width > 0 && m.height > 0 {
		m.resize(m.width, m.height)
	}
}

func (m *tuiModel) chatMenuVisibleRows() int {
	h := m.height
	if h <= 0 {
		h = 24
	}
	return min(8, max(3, h-11))
}

func (m *tuiModel) syncChatMenuWindow() {
	visible := m.chatMenuVisibleRows()
	total := len(m.chats)
	if total == 0 {
		m.menu.cursor = 0
		m.menu.offset = 0
		return
	}
	if m.menu.cursor < 0 {
		m.menu.cursor = total - 1
	}
	if m.menu.cursor >= total {
		m.menu.cursor = 0
	}
	if m.menu.cursor < m.menu.offset {
		m.menu.offset = m.menu.cursor
	}
	if m.menu.cursor >= m.menu.offset+visible {
		m.menu.offset = m.menu.cursor - visible + 1
	}
	if maxOffset := max(0, total-visible); m.menu.offset > maxOffset {
		m.menu.offset = maxOffset
	}
	if m.menu.offset < 0 {
		m.menu.offset = 0
	}
}

func (m *tuiModel) handleMenuKey(msg tea.KeyMsg) tea.Cmd {
	switch m.menu.mode {
	case menuMain:
		return m.handleMainMenuKey(msg)
	case menuChats:
		return m.handleChatsMenuKey(msg)
	case menuRename:
		return m.handleRenameMenuKey(msg)
	case menuModel:
		return m.handleModelMenuKey(msg)
	case menuConfirmDelete:
		return m.handleDeleteMenuKey(msg)
	}
	return nil
}

func (m *tuiModel) handleMainMenuKey(msg tea.KeyMsg) tea.Cmd {
	items := mainMenuItems()
	switch msg.String() {
	case "up", "k":
		if len(items) > 0 {
			m.menu.cursor = (m.menu.cursor - 1 + len(items)) % len(items)
		}
	case "down", "j":
		if len(items) > 0 {
			m.menu.cursor = (m.menu.cursor + 1) % len(items)
		}
	case "enter", " ":
		if m.menu.cursor >= 0 && m.menu.cursor < len(items) {
			return m.executeMenuItem(items[m.menu.cursor].id)
		}
	case "esc":
		m.closeMenu()
	}
	return nil
}

func (m *tuiModel) handleChatsMenuKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "up", "k":
		if len(m.chats) > 0 {
			m.menu.cursor = (m.menu.cursor - 1 + len(m.chats)) % len(m.chats)
			m.syncChatMenuWindow()
		}
	case "down", "j":
		if len(m.chats) > 0 {
			m.menu.cursor = (m.menu.cursor + 1) % len(m.chats)
			m.syncChatMenuWindow()
		}
	case "enter":
		if m.menu.cursor >= 0 && m.menu.cursor < len(m.chats) {
			id := m.chats[m.menu.cursor].ID
			m.closeMenu()
			m.selectChat(id)
			if m.thinking {
				return m.spinner.Tick
			}
		}
	case "n":
		m.closeMenu()
		if _, err := m.createChat(""); err != nil {
			m.reportChatError(err)
		}
	case "r":
		if m.menu.cursor >= 0 && m.menu.cursor < len(m.chats) {
			sel := m.chats[m.menu.cursor]
			m.openRename(sel.ID, sel.Title, true)
		}
	case "d":
		if m.menu.cursor >= 0 && m.menu.cursor < len(m.chats) {
			sel := m.chats[m.menu.cursor]
			m.openConfirmDelete(sel.ID, sel.Title, true)
		}
	case "esc":
		m.openMenuMain()
	}
	return nil
}

func (m *tuiModel) editMenuInput(msg tea.KeyMsg) {
	switch msg.Type {
	case tea.KeyBackspace:
		runes := []rune(m.menu.input)
		if len(runes) > 0 {
			m.menu.input = string(runes[:len(runes)-1])
		}
	case tea.KeySpace:
		m.menu.input += " "
	case tea.KeyCtrlU:
		m.menu.input = ""
	case tea.KeyRunes:
		m.menu.input += string(msg.Runes)
	}
	m.menu.err = ""
}

func (m *tuiModel) handleRenameMenuKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.Type {
	case tea.KeyEsc:
		m.returnFromSubMenu()
	case tea.KeyEnter:
		title := strings.TrimSpace(m.menu.input)
		if title == "" {
			m.menu.err = "Title cannot be empty"
			return nil
		}
		target := m.menu.targetID
		returnToChats := m.menu.returnToChats
		if err := m.renameChat(target, title); err != nil {
			m.menu.err = err.Error()
			return nil
		}
		if returnToChats {
			m.openMenuChats()
			m.focusChatCursor(target)
			m.syncChatMenuWindow()
		} else {
			m.closeMenu()
		}
	default:
		m.editMenuInput(msg)
	}
	return nil
}

func (m *tuiModel) handleModelMenuKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.Type {
	case tea.KeyEsc:
		m.openMenuMain()
	case tea.KeyEnter:
		newModel := strings.TrimSpace(m.menu.input)
		if newModel == "" {
			m.menu.err = "Model name cannot be empty"
			return nil
		}
		utils.SetModel(newModel)
		if m.model != nil {
			*m.model = newModel
		}
		m.closeMenu()
		m.addEntry(entryNotice, "\n"+StatusStyle.Render("Model changed to: "+newModel)+"\n")
		m.refreshViewport(true)
	default:
		m.editMenuInput(msg)
	}
	return nil
}

func (m *tuiModel) handleDeleteMenuKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "up", "down", "left", "right", "tab", "k", "j":
		m.menu.confirmCursor = 1 - m.menu.confirmCursor
	case "y", "Y":
		return m.confirmDeleteChat()
	case "n", "N", "esc":
		m.returnFromSubMenu()
	case "enter":
		if m.menu.confirmCursor == 1 {
			return m.confirmDeleteChat()
		}
		m.returnFromSubMenu()
	}
	return nil
}

func (m *tuiModel) returnFromSubMenu() {
	target := m.menu.targetID
	returnToChats := m.menu.returnToChats
	if returnToChats {
		m.openMenuChats()
		m.focusChatCursor(target)
		m.syncChatMenuWindow()
	} else {
		m.openMenuMain()
	}
}

func (m *tuiModel) confirmDeleteChat() tea.Cmd {
	target := m.menu.targetID
	m.closeMenu()
	if err := m.deleteChat(target); err != nil {
		m.reportChatError(err)
	}
	if m.thinking {
		return m.spinner.Tick
	}
	return nil
}

func (m *tuiModel) reportChatError(err error) {
	if err == nil {
		return
	}
	m.addEntry(entryError, err.Error())
	m.refreshViewport(true)
}

func (m *tuiModel) executeMenuItem(id string) tea.Cmd {
	switch id {
	case "new_chat":
		m.closeMenu()
		if _, err := m.createChat(""); err != nil {
			m.reportChatError(err)
		}
		return nil
	case "chats":
		m.openMenuChats()
		return nil
	case "rename_chat":
		if m.activeChatID != "" {
			m.openRename(m.activeChatID, m.activeChatTitle(), false)
		}
		return nil
	case "clear_chat":
		m.closeMenu()
		if err := m.clearChat(m.activeChatID); err != nil {
			m.reportChatError(err)
		}
		return nil
	case "delete_chat":
		if m.activeChatID != "" {
			m.openConfirmDelete(m.activeChatID, m.activeChatTitle(), false)
		}
		return nil
	case "model":
		m.openModelInput()
		return nil
	case "memories":
		m.closeMenu()
		return m.submitInput("/memories")
	case "tasks":
		m.closeMenu()
		return m.submitInput("/tasks")
	case "status":
		m.closeMenu()
		return m.submitInput("/status")
	case "help":
		m.closeMenu()
		return m.submitInput("/help")
	case "exit":
		m.closeMenu()
		return m.submitInput("/exit")
	}
	return nil
}

func padMenuLine(text string, width int) string {
	if width <= 0 {
		return text
	}
	text = ansi.Truncate(text, width, "")
	if w := lipgloss.Width(text); w < width {
		text += strings.Repeat(" ", width-w)
	}
	return text
}

func (m *tuiModel) menuContentWidth() (int, int) {
	outer := 64
	if m.width > 0 {
		outer = min(outer, max(22, m.width-4))
		outer = min(outer, m.width)
	}
	// MenuBoxStyle has a rounded border (2 columns) and horizontal padding (4).
	content := max(12, outer-6)
	return outer, content
}

func (m *tuiModel) renderMainMenu(contentWidth int) []string {
	type menuRow struct {
		text     string
		selected bool
		section  bool
	}
	var rows []menuRow
	selectedRow := 0
	idx := 0
	for _, sec := range mainMenuSections() {
		rows = append(rows, menuRow{text: sec.title, section: true})
		for _, item := range sec.items {
			selected := idx == m.menu.cursor
			prefix := "  "
			if selected {
				prefix = "› "
			}
			text := prefix + item.label
			if item.desc != "" {
				desc := "  " + item.desc
				if lipgloss.Width(text)+lipgloss.Width(desc) <= contentWidth {
					text += desc
				}
			}
			if selected {
				selectedRow = len(rows)
			}
			rows = append(rows, menuRow{text: text, selected: selected})
			idx++
		}
	}

	// Keep the selected action visible on short terminals by scrolling the
	// row window (title + hint + border consume the rest of the height).
	visibleRows := len(rows)
	if m.height > 0 {
		maxContent := max(4, m.height-3)
		if budget := max(1, maxContent-2); visibleRows > budget {
			visibleRows = budget
		}
	}
	start := 0
	if visibleRows < len(rows) {
		if selectedRow >= visibleRows {
			start = selectedRow - visibleRows + 1
		}
		if start > len(rows)-visibleRows {
			start = len(rows) - visibleRows
		}
		if start > 0 {
			// Prefer starting on a section heading when one sits just above
			// without scrolling the selected action out of view.
			for i := start; i >= 0; i-- {
				if rows[i].section && i+visibleRows > selectedRow {
					start = i
					break
				}
			}
			if start+visibleRows > len(rows) {
				start = len(rows) - visibleRows
			}
			if selectedRow < start {
				start = selectedRow
			}
		}
	}
	end := min(len(rows), start+visibleRows)

	lines := []string{MenuTitleStyle.Render(padMenuLine("✦ COMMAND MENU", contentWidth))}
	for _, row := range rows[start:end] {
		text := padMenuLine(row.text, contentWidth)
		switch {
		case row.section:
			lines = append(lines, MenuSectionStyle.Render(text))
		case row.selected:
			lines = append(lines, MenuSelectedStyle.Render(text))
		default:
			lines = append(lines, MenuItemStyle.Render(text))
		}
	}
	lines = append(lines, MenuHintStyle.Render(padMenuLine("↑↓ move   Enter select   Esc close", contentWidth)))
	return lines
}

func (m *tuiModel) renderChatsMenu(contentWidth int) []string {
	total := len(m.chats)
	title := "✦ CHATS"
	if total > 0 {
		title = fmt.Sprintf("✦ CHATS  (%d/%d)", m.menu.cursor+1, total)
	}
	lines := []string{MenuTitleStyle.Render(padMenuLine(title, contentWidth))}
	visible := m.chatMenuVisibleRows()
	start := m.menu.offset
	if start < 0 {
		start = 0
	}
	if maxStart := max(0, total-visible); start > maxStart {
		start = maxStart
	}
	if m.menu.cursor < start {
		start = m.menu.cursor
	}
	if m.menu.cursor >= start+visible {
		start = m.menu.cursor - visible + 1
	}
	end := min(total, start+visible)
	if total == 0 {
		lines = append(lines, MenuHintStyle.Render(padMenuLine("  No chats yet", contentWidth)))
	}
	for i := start; i < end; i++ {
		c := m.chats[i]
		run := m.chatRun[c.ID]
		prefix := "  "
		if i == m.menu.cursor {
			prefix = "› "
		}
		marker := "○"
		if run.running {
			marker = "◐"
		} else if m.chatUnread[c.ID] {
			marker = "•"
		} else if c.ID == m.activeChatID {
			marker = "●"
		}
		suffix := ""
		if c.ID == m.activeChatID {
			suffix += "  [current]"
		}
		if run.running {
			if run.queueDepth > 0 {
				suffix += fmt.Sprintf("  [running +%d]", run.queueDepth)
			} else {
				suffix += "  [running]"
			}
		}
		text := padMenuLine(prefix+marker+" "+c.Title+suffix, contentWidth)
		if i == m.menu.cursor {
			lines = append(lines, MenuSelectedStyle.Render(text))
		} else {
			lines = append(lines, MenuItemStyle.Render(text))
		}
	}
	lines = append(lines, MenuHintStyle.Render(padMenuLine("↑↓ move  Enter switch  n new  r rename  d delete  Esc", contentWidth)))
	return lines
}

func (m *tuiModel) renderInputMenu(title, label string, contentWidth int) []string {
	lines := []string{MenuTitleStyle.Render(padMenuLine(title, contentWidth))}
	if label != "" {
		lines = append(lines, MenuHintStyle.Render(padMenuLine(label, contentWidth)))
	}
	input := "› " + m.menu.input + "█"
	lines = append(lines, MenuInputStyle.Render(padMenuLine(input, contentWidth)))
	if m.menu.err != "" {
		lines = append(lines, MenuErrorStyle.Render(padMenuLine(m.menu.err, contentWidth)))
	}
	lines = append(lines, MenuHintStyle.Render(padMenuLine("Enter save   Esc cancel   Ctrl+U clear", contentWidth)))
	return lines
}

func (m *tuiModel) renderDeleteMenu(contentWidth int) []string {
	lines := []string{MenuTitleStyle.Render(padMenuLine("✦ DELETE CHAT", contentWidth))}
	lines = append(lines, MenuItemStyle.Render(padMenuLine("Delete \""+m.menu.targetTitle+"\"?", contentWidth)))
	lines = append(lines, MenuHintStyle.Render(padMenuLine("This stops any active run and removes its history.", contentWidth)))
	for i, label := range []string{"Cancel", "Delete"} {
		prefix := "  "
		if i == m.menu.confirmCursor {
			prefix = "› "
		}
		text := padMenuLine(prefix+label, contentWidth)
		if i == m.menu.confirmCursor {
			lines = append(lines, MenuSelectedStyle.Render(text))
		} else {
			lines = append(lines, MenuItemStyle.Render(text))
		}
	}
	lines = append(lines, MenuHintStyle.Render(padMenuLine("↑↓ choose   Enter select   y/n quick answer   Esc", contentWidth)))
	return lines
}

func (m *tuiModel) renderMenu() string {
	_, contentWidth := m.menuContentWidth()
	var lines []string
	switch m.menu.mode {
	case menuMain:
		lines = m.renderMainMenu(contentWidth)
	case menuChats:
		lines = m.renderChatsMenu(contentWidth)
	case menuRename:
		lines = m.renderInputMenu("✦ RENAME CHAT", "Current title: "+m.menu.targetTitle, contentWidth)
	case menuModel:
		lines = m.renderInputMenu("✦ CHANGE MODEL", "Enter the model name", contentWidth)
	case menuConfirmDelete:
		lines = m.renderDeleteMenu(contentWidth)
	default:
		return ""
	}
	return MenuBoxStyle.Render(strings.Join(lines, "\n"))
}

func overlayModal(base, modal string, width int) string {
	if modal == "" {
		return base
	}
	baseLines := strings.Split(base, "\n")
	modalLines := strings.Split(modal, "\n")
	if len(modalLines) > len(baseLines) {
		modalLines = modalLines[:len(baseLines)]
	}
	start := max(0, (len(baseLines)-len(modalLines))/2)
	for i, line := range modalLines {
		mw := lipgloss.Width(line)
		if width > 0 && mw > width {
			line = ansi.Truncate(line, width, "")
			mw = lipgloss.Width(line)
		}
		left := max(0, (width-mw)/2)
		right := max(0, width-left-mw)
		baseLines[start+i] = strings.Repeat(" ", left) + line + strings.Repeat(" ", right)
	}
	return strings.Join(baseLines, "\n")
}
