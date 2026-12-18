package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func modelAtWidth(width, height int) *tuiModel {
	ctx, cancel := context.WithCancel(context.Background())
	_ = cancel
	modelName := "test-model"
	ta := textarea.New()
	ta.SetWidth(max(1, width-6))
	return &tuiModel{
		ctx:      ctx,
		textarea: ta,
		viewport: viewport.New(width, height),
		width:    width,
		height:   height,
		model:    &modelName,
	}
}

func assertLinesWithin(t *testing.T, label, content string, width int) {
	t.Helper()
	for _, line := range strings.Split(content, "\n") {
		if w := lipgloss.Width(line); w > width {
			t.Fatalf("%s: line width %d exceeds %d: %q", label, w, width, line)
		}
	}
}

func TestRenderContentWrapsAllEntryKinds(t *testing.T) {
	const width = 32
	m := modelAtWidth(width, 20)

	long := "supercalifragilisticexpialidocious-supercalifragilisticexpialidocious"
	m.addEntry(entryUser, long)
	m.addEntry(entryAssistant, "Here is a code block:\n\n```\n"+long+"\n```\n\n"+long)
	m.addEntry(entryToolLog, "TOOL:bash_tool|||bash: "+long+"|||Command: "+long+"\nReason: "+long)
	m.addEntry(entryToolLog, "[ERROR] "+long)
	m.addEntry(entryError, long)
	m.addEntry(entryNotice, formatHelpMenu())
	m.addEntry(entryNotice, "\n"+lipgloss.NewStyle().Render(long)+"\n")

	assertLinesWithin(t, "renderContent", m.renderContent(), width)
}

func TestResizeRewrapsExistingContent(t *testing.T) {
	m := modelAtWidth(80, 24)
	long := strings.Repeat("wrapped text with some longer words ", 10)
	m.addEntry(entryUser, long)
	m.addEntry(entryAssistant, long)
	m.addEntry(entryToolLog, "TOOL:bash_tool|||summary|||Command: "+long)
	m.viewport.SetContent(m.renderContent())

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 30, Height: 20})
	got := updated.(*tuiModel)
	assertLinesWithin(t, "resized content", got.renderContent(), 30)
}

func TestViewNeverExceedsTerminalWidthOrHeight(t *testing.T) {
	m := modelAtWidth(30, 12)
	long := strings.Repeat("very long content that must be wrapped safely ", 6)
	m.addEntry(entryUser, long)
	m.addEntry(entryAssistant, long)
	m.addEntry(entryToolLog, "TOOL:bash_tool|||summary|||Command: "+long)
	m.addEntry(entryNotice, formatHelpMenu())

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 30, Height: 12})
	got := updated.(*tuiModel)
	view := got.View()
	lines := strings.Split(view, "\n")
	if len(lines) > 12 {
		t.Fatalf("view height %d exceeds terminal height 12", len(lines))
	}
	assertLinesWithin(t, "view", view, 30)
}
