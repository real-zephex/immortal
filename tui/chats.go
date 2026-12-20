package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"immortal/utils"
)

func (m *tuiModel) ensureChatMaps() {
	if m.chatDrafts == nil {
		m.chatDrafts = make(map[string]string)
	}
	if m.chatRun == nil {
		m.chatRun = make(map[string]chatRunState)
	}
	if m.chatUnread == nil {
		m.chatUnread = make(map[string]bool)
	}
}

func (m *tuiModel) baseContext() context.Context {
	if m.ctx != nil {
		return m.ctx
	}
	return context.Background()
}

func (m *tuiModel) refreshViewport(gotoBottom bool) {
	if m.width > 0 && m.height > 0 {
		m.resize(m.width, m.height)
	}
	m.viewport.SetContent(m.renderContent())
	if gotoBottom {
		m.viewport.GotoBottom()
	}
}

func (m *tuiModel) activeChatTitle() string {
	for _, c := range m.chats {
		if c.ID == m.activeChatID {
			return c.Title
		}
	}
	return ""
}

func (m *tuiModel) chatTitle(id string) string {
	for _, c := range m.chats {
		if c.ID == id {
			return c.Title
		}
	}
	return id
}

func (m *tuiModel) listChats() ([]utils.WebConversation, error) {
	if m.db == nil {
		return nil, errors.New("database unavailable")
	}
	return utils.ListWebConversations(m.db)
}

// refreshChatList reloads chats from SQLite and keeps the active selection
// valid. If the active chat disappeared (for example after deletion from the
// web UI), it switches to the most recent remaining chat.
func (m *tuiModel) refreshChatList() {
	if m.db == nil {
		return
	}
	convs, err := m.listChats()
	if err != nil {
		return
	}
	m.chats = convs
	m.ensureChatMaps()
	if m.manager != nil {
		for _, c := range convs {
			running, depth := m.manager.State(c.ID)
			m.chatRun[c.ID] = chatRunState{running: running, queueDepth: depth}
		}
	}
	if m.activeChatID != "" {
		found := false
		for _, c := range convs {
			if c.ID == m.activeChatID {
				found = true
				break
			}
		}
		if !found {
			// The active chat disappeared (for example deleted by another
			// surface). Drop its draft and let the newest chat take over.
			delete(m.chatDrafts, m.activeChatID)
			delete(m.chatRun, m.activeChatID)
			delete(m.chatUnread, m.activeChatID)
			m.activeChatID = ""
			m.textarea.Reset()
			m.entries = nil
			m.thinking = false
			m.pending = 0
			m.statusText = ""
			m.aborted = false
		}
	}
	if len(convs) == 0 {
		m.activeChatID = ""
		m.entries = nil
		m.thinking = false
		m.pending = 0
		m.statusText = ""
		m.aborted = false
		return
	}
	if m.activeChatID == "" {
		m.selectChat(convs[0].ID)
	}
}

func (m *tuiModel) initializeChats() {
	if m.db == nil {
		return
	}
	m.ensureChatMaps()
	convs, err := m.listChats()
	if err == nil && len(convs) == 0 {
		_, err = utils.CreateWebConversation(m.db, "New chat")
	}
	if err == nil {
		m.refreshChatList()
	}
}

func (m *tuiModel) chatExists(id string) bool {
	for _, c := range m.chats {
		if c.ID == id {
			return true
		}
	}
	return false
}

func (m *tuiModel) selectChat(id string) {
	if id == "" || m.db == nil {
		return
	}
	m.ensureChatMaps()
	if m.activeChatID != "" && m.activeChatID != id {
		m.chatDrafts[m.activeChatID] = m.textarea.Value()
	}
	m.activeChatID = id
	m.entries = nil
	m.loadActiveHistory(false)
	delete(m.chatUnread, id)
	if draft, ok := m.chatDrafts[id]; ok {
		m.textarea.SetValue(draft)
	} else {
		m.textarea.Reset()
	}
	m.adjustInputHeight()

	st := m.chatRun[id]
	if m.manager != nil {
		running, depth := m.manager.State(id)
		st = chatRunState{running: running, queueDepth: depth}
		m.chatRun[id] = st
	}
	m.aborted = false
	m.thinking = st.running
	if st.running {
		m.pending = 1 + st.queueDepth
		m.statusText = pendingStatus(m.pending)
	} else {
		m.pending = 0
		m.statusText = ""
	}
	m.refreshViewport(true)
}

func (m *tuiModel) loadActiveHistory(addToHistory bool) {
	if m.db == nil || m.activeChatID == "" {
		return
	}
	params := utils.LoadWebMessages(m.db, m.activeChatID)
	for _, param := range params {
		role, content := extractRoleContent(param)
		if role == "" || content == "" {
			continue
		}
		switch role {
		case "user":
			m.addEntry(entryUser, content)
			if addToHistory {
				m.addHistory(content)
			}
		case "assistant":
			m.addEntry(entryAssistant, content)
		}
	}
}

func (m *tuiModel) createChat(title string) (utils.WebConversation, error) {
	if m.db == nil {
		return utils.WebConversation{}, errors.New("database unavailable")
	}
	conv, err := utils.CreateWebConversation(m.db, title)
	if err != nil {
		return utils.WebConversation{}, err
	}
	m.refreshChatList()
	m.selectChat(conv.ID)
	if m.manager != nil {
		m.manager.PublishConversations()
		m.manager.Publish(utils.Envelope{
			Type:           "conversation_created",
			ConversationID: conv.ID,
			Content:        conv.Title,
		})
	}
	return conv, nil
}

func (m *tuiModel) renameChat(id, title string) error {
	title = strings.TrimSpace(title)
	if id == "" || title == "" {
		return errors.New("title cannot be empty")
	}
	if m.db == nil {
		return errors.New("database unavailable")
	}
	if err := utils.RenameWebConversation(m.db, id, title); err != nil {
		return err
	}
	m.refreshChatList()
	if m.manager != nil {
		m.manager.PublishConversations()
		m.manager.Publish(utils.Envelope{
			Type:           "conversation_updated",
			ConversationID: id,
			Content:        title,
		})
	}
	return nil
}

func (m *tuiModel) clearChat(id string) error {
	if m.db == nil || id == "" {
		return errors.New("chat not available")
	}
	if m.manager != nil {
		if m.manager.IsRunning(id) || !m.manager.TryBeginExclusive(id) {
			return errors.New("Stop the current run before clearing this chat.")
		}
	}
	err := utils.SaveWebConversation(m.db, id, nil)
	if m.manager != nil {
		m.manager.EndExclusive(id)
	}
	if err != nil {
		return err
	}
	if id == m.activeChatID {
		m.entries = nil
		m.refreshViewport(true)
	}
	if m.manager != nil {
		m.manager.Publish(utils.Envelope{Type: "conversation_cleared", ConversationID: id})
		m.manager.PublishConversations()
	}
	return nil
}

func (m *tuiModel) deleteChat(id string) error {
	if m.db == nil || id == "" {
		return errors.New("chat not available")
	}
	if m.manager != nil {
		waitCtx, cancel := context.WithTimeout(m.baseContext(), 5*time.Second)
		_, err := m.manager.StopAndWait(waitCtx, id)
		cancel()
		if err != nil {
			return err
		}
	}
	err := utils.DeleteWebConversation(m.db, id)
	if m.manager != nil {
		m.manager.EndExclusive(id)
	}
	if err != nil {
		return err
	}
	delete(m.chatDrafts, id)
	delete(m.chatRun, id)
	delete(m.chatUnread, id)
	wasActive := id == m.activeChatID
	if wasActive {
		m.activeChatID = ""
		m.entries = nil
		m.thinking = false
		m.pending = 0
		m.statusText = ""
		m.aborted = false
		m.textarea.Reset()
		m.adjustInputHeight()
	}
	if m.manager != nil {
		m.manager.Publish(utils.Envelope{Type: "conversation_deleted", ConversationID: id})
	}
	convs, err := utils.ListWebConversations(m.db)
	if err != nil {
		return err
	}
	if len(convs) == 0 {
		if nc, err := utils.CreateWebConversation(m.db, "New chat"); err == nil && m.manager != nil {
			m.manager.Publish(utils.Envelope{
				Type:           "conversation_created",
				ConversationID: nc.ID,
				Content:        nc.Title,
			})
		}
	}
	// If the active chat was deleted, refreshChatList selects the next one.
	m.refreshChatList()
	if m.manager != nil {
		m.manager.PublishConversations()
	}
	return nil
}

func (m *tuiModel) clearAllChats() error {
	if m.db == nil {
		return errors.New("database unavailable")
	}
	convs, err := utils.ListWebConversations(m.db)
	if err != nil {
		return err
	}
	var closing []string
	for _, c := range convs {
		if m.manager == nil {
			continue
		}
		waitCtx, cancel := context.WithTimeout(m.baseContext(), 5*time.Second)
		_, stopErr := m.manager.StopAndWait(waitCtx, c.ID)
		cancel()
		if stopErr != nil {
			for _, id := range closing {
				m.manager.EndExclusive(id)
			}
			return stopErr
		}
		closing = append(closing, c.ID)
	}
	err = utils.ClearWebConversations(m.db)
	if m.manager != nil {
		for _, id := range closing {
			m.manager.EndExclusive(id)
		}
	}
	if err != nil {
		return err
	}
	m.chatDrafts = make(map[string]string)
	m.chatRun = make(map[string]chatRunState)
	m.chatUnread = make(map[string]bool)
	m.activeChatID = ""
	m.entries = nil
	if _, err := utils.CreateWebConversation(m.db, "New chat"); err != nil {
		return err
	}
	m.refreshChatList()
	if len(m.chats) > 0 {
		m.selectChat(m.chats[0].ID)
	}
	if m.manager != nil {
		for _, c := range convs {
			m.manager.Publish(utils.Envelope{Type: "conversation_deleted", ConversationID: c.ID})
		}
		m.manager.PublishConversations()
		if len(m.chats) > 0 {
			m.manager.Publish(utils.Envelope{
				Type:           "conversation_created",
				ConversationID: m.chats[0].ID,
				Content:        m.chats[0].Title,
			})
		}
	}
	return nil
}

func (m *tuiModel) handleChatContent(convID string, kind entryKind, text, id string) {
	if convID == "" {
		convID = m.activeChatID
	}
	if convID == "" || (text == "" && id == "") {
		return
	}
	if len(m.chats) > 0 && !m.chatExists(convID) {
		return
	}
	if convID != m.activeChatID {
		m.ensureChatMaps()
		m.chatUnread[convID] = true
		return
	}
	m.entries = append(m.entries, chatEntry{kind: kind, text: text, id: id})
	m.refreshViewport(true)
}

func (m *tuiModel) handleRunState(env utils.Envelope) {
	convID := env.ConversationID
	if convID == "" {
		return
	}
	if len(m.chats) > 0 && !m.chatExists(convID) {
		return
	}
	m.ensureChatMaps()
	running := env.Content == "running"
	m.chatRun[convID] = chatRunState{running: running, queueDepth: env.QueueDepth}
	if convID != m.activeChatID {
		if !running {
			m.refreshChatList()
		}
		return
	}
	if running {
		m.thinking = true
		m.pending = 1 + env.QueueDepth
		if m.statusText == "" {
			m.statusText = pendingStatus(m.pending)
		}
		m.resize(m.width, m.height)
		return
	}
	wasAborted := m.aborted
	m.thinking = false
	m.pending = 0
	m.statusText = ""
	m.aborted = false
	if wasAborted {
		m.addEntry(entryNotice, SubtleStyle.Render("\n⏹ Task aborted.\n"))
		m.refreshViewport(true)
	} else {
		m.resize(m.width, m.height)
	}
	m.refreshChatList()
}

func (m *tuiModel) handleConversationEvent(env utils.Envelope) {
	convID := env.ConversationID
	switch env.Type {
	case "conversation_deleted":
		delete(m.chatDrafts, convID)
		delete(m.chatRun, convID)
		delete(m.chatUnread, convID)
		m.refreshChatList()
	case "conversation_cleared":
		if convID == m.activeChatID {
			m.entries = nil
			m.addEntry(entryNotice, SubtleStyle.Render("\nChat cleared.\n"))
			m.refreshViewport(true)
		}
		m.refreshChatList()
	default:
		m.refreshChatList()
	}
}

func (m *tuiModel) handleManagerEvent(env utils.Envelope) {
	convID := env.ConversationID
	switch env.Type {
	case "user":
		m.handleChatContent(convID, entryUser, env.Content, env.ID)
	case "intermediate", "assistant":
		m.handleChatContent(convID, entryAssistant, env.Content, "")
	case "error":
		m.handleChatContent(convID, entryError, env.Content, "")
	case "tool_call":
		text := fmt.Sprintf("TOOL:%s|||%s|||%s\n", env.Tool, env.Summary, env.Details)
		m.handleChatContent(convID, entryToolLog, text, "")
	case "status":
		if convID != m.activeChatID {
			return
		}
		if env.Content == "Run cancelled." {
			m.aborted = true
			return
		}
		if m.thinking {
			m.statusText = env.Content
		}
	case "run_state":
		m.handleRunState(env)
	case "queue_cleared":
		if convID != m.activeChatID || len(env.IDs) == 0 {
			return
		}
		drop := make(map[string]bool, len(env.IDs))
		for _, id := range env.IDs {
			if id != "" {
				drop[id] = true
			}
		}
		filtered := make([]chatEntry, 0, len(m.entries))
		changed := false
		for _, e := range m.entries {
			if e.id != "" && drop[e.id] {
				changed = true
				continue
			}
			filtered = append(filtered, e)
		}
		if changed {
			m.entries = filtered
			m.refreshViewport(false)
		}
	case "conversation_updated", "conversation_created", "conversation_deleted", "conversation_cleared", "conversations_changed":
		m.handleConversationEvent(env)
	}
}
