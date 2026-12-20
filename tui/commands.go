package tui

import (
	"fmt"
	"strings"

	"immortal/utils"

	tea "github.com/charmbracelet/bubbletea"
)

func splitCommand(input string) (string, string) {
	if i := strings.IndexAny(input, " \t\r\n"); i >= 0 {
		return input[:i], strings.TrimSpace(input[i+1:])
	}
	return input, ""
}

func (m *tuiModel) submitInput(input string) tea.Cmd {
	cmd, rest := splitCommand(input)
	switch cmd {
	case "/exit", "/quit":
		m.cancel()
		return tea.Quit
	case "/menu":
		m.openMenuMain()
		return nil
	case "/chats":
		m.openMenuChats()
		return nil
	case "/new":
		conv, err := m.createChat(rest)
		if err != nil {
			m.reportChatError(err)
			return nil
		}
		m.addEntry(entryNotice, SubtleStyle.Render("\n✦ New chat: "+conv.Title+"\n"))
		m.refreshViewport(true)
		return nil
	case "/rename":
		if m.activeChatID == "" {
			m.addEntry(entryError, "No active chat to rename.")
			m.refreshViewport(true)
			return nil
		}
		if rest == "" {
			m.openRename(m.activeChatID, m.activeChatTitle(), false)
			return nil
		}
		if err := m.renameChat(m.activeChatID, rest); err != nil {
			m.addEntry(entryError, "Rename failed: "+err.Error())
			m.refreshViewport(true)
			return nil
		}
		m.addEntry(entryNotice, SubtleStyle.Render("\nChat renamed to: "+rest+"\n"))
		m.refreshViewport(true)
		return nil
	case "/delete":
		if m.activeChatID == "" {
			m.addEntry(entryError, "No active chat to delete.")
			m.refreshViewport(true)
			return nil
		}
		m.openConfirmDelete(m.activeChatID, m.activeChatTitle(), false)
		return nil
	case "/clear":
		switch rest {
		case "":
			if err := m.clearChat(m.activeChatID); err != nil {
				m.addEntry(entryError, err.Error())
				m.refreshViewport(true)
			}
		case "all":
			if err := m.clearAllChats(); err != nil {
				m.addEntry(entryError, "Clear failed: "+err.Error())
				m.refreshViewport(true)
				return nil
			}
			m.addEntry(entryNotice, SubtleStyle.Render("\nAll chats cleared.\n"))
			m.refreshViewport(true)
		default:
			m.addEntry(entryError, "Usage: /clear [all]")
			m.refreshViewport(true)
		}
		return nil
	case "/model":
		if rest == "" {
			m.addEntry(entryError, "Usage: /model <model-name>")
			m.refreshViewport(true)
			return nil
		}
		utils.SetModel(rest)
		if m.model != nil {
			*m.model = rest
		}
		m.addEntry(entryNotice, "\n"+StatusStyle.Render("Model changed to: "+rest)+"\n")
		m.refreshViewport(true)
		return nil
	case "/help":
		m.addEntry(entryNotice, formatHelpMenu())
		m.refreshViewport(true)
		return nil
	case "/memories":
		m.showMemories()
		return nil
	case "/tasks":
		m.showTasks()
		return nil
	case "/status":
		m.showStatus()
		return nil
	}

	if strings.HasPrefix(cmd, "/") {
		m.addEntry(entryError, "Unknown command: "+input)
		m.refreshViewport(true)
		return nil
	}
	return m.submitPrompt(input)
}

func (m *tuiModel) submitPrompt(input string) tea.Cmd {
	if m.manager != nil && m.activeChatID != "" {
		msgID := utils.NewWebID()
		if err := m.manager.Enqueue(m.baseContext(), m.activeChatID, msgID, input); err != nil {
			m.addEntry(entryError, err.Error())
			m.refreshViewport(true)
			return nil
		}
		return nil
	}

	// Legacy fallback used by unit tests or non-manager callers.
	m.addEntry(entryUser, input)
	m.refreshViewport(true)
	m.thinking = true
	m.pending++
	m.statusText = pendingStatus(m.pending)
	return tea.Batch(m.spinner.Tick, sendUserMessage(m.ctx, m.eventsCh, input))
}

func (m *tuiModel) showMemories() {
	records, err := utils.ListMemories(m.ctx, m.db)
	var content string
	if err != nil {
		content = ErrorMsgStyle.Render("Failed to load memories: " + err.Error())
	} else if len(records) == 0 {
		content = SubtleStyle.Render("No stored memories found.")
	} else {
		var sb strings.Builder
		fmt.Fprintf(&sb, "\n%s\n", AssistantHeaderStyle.Render("✦ STORED MEMORIES"))
		fmt.Fprintf(&sb, "\n%s\n", SubtleStyle.Render("  Use full ID with memory_delete tool\n"))
		for _, r := range records {
			fmt.Fprintf(&sb, "  %s %s\n", KeyBadgeStyle.Render(r.ID), r.Content)
		}
		content = sb.String()
	}
	m.addEntry(entryNotice, content+"\n")
	m.refreshViewport(true)
}

func (m *tuiModel) showTasks() {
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
	m.refreshViewport(true)
}

func (m *tuiModel) showStatus() {
	var sb strings.Builder
	sb.WriteString("\n" + AssistantHeaderStyle.Render("✦ SYSTEM STATUS") + "\n\n")
	modelName := ""
	if m.model != nil {
		modelName = *m.model
	}
	sb.WriteString("  " + KeyBadgeStyle.Render("Model") + "        " + modelName + "\n")
	if m.activeChatID != "" {
		sb.WriteString("  " + KeyBadgeStyle.Render("Chat") + "         " + m.activeChatTitle() + "\n")
	}
	sb.WriteString("  " + KeyBadgeStyle.Render("Base URL") + "     https://openrouter.ai/api/v1\n")
	fmt.Fprintf(&sb, "  %s     %d messages in current session\n", KeyBadgeStyle.Render("Messages"), len(m.entries))
	tasks := utils.ListLocalTasks()
	fmt.Fprintf(&sb, "  %s        %d active background tasks\n", KeyBadgeStyle.Render("Tasks"), len(tasks))
	m.addEntry(entryNotice, sb.String()+"\n")
	m.refreshViewport(true)
}
