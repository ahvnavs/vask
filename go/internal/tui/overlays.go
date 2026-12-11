package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/vask-ai/vask/internal/ipc"
)

type sessionSwitchedMsg struct {
	Target ipc.SessionSummary
	Result *ipc.SessionAttachResult
	Err    error
}

type sessionSwitch struct {
	targetID string
	first    *EventMsg
}

func switchSessionCmd(backend DaemonBackend, target ipc.SessionSummary) tea.Cmd {
	return func() tea.Msg {
		if backend == nil {
			return sessionSwitchedMsg{Target: target, Err: fmt.Errorf("daemon is disconnected")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result, err := backend.SessionAttach(ctx, ipc.SessionAttachParams{SessionID: target.SessionID})
		if err == nil && result == nil {
			err = fmt.Errorf("daemon returned no session")
		}
		return sessionSwitchedMsg{Target: target, Result: result, Err: err}
	}
}

func (m Model) filteredSessions() []ipc.SessionSummary {
	q := strings.ToLower(strings.TrimSpace(m.sessionsFilter))
	if q == "" {
		return m.sessionsList
	}
	var out []ipc.SessionSummary
	for _, s := range m.sessionsList {
		if strings.Contains(strings.ToLower(s.SessionID), q) ||
			strings.Contains(strings.ToLower(s.WorkspaceRoot), q) ||
			strings.Contains(strings.ToLower(s.Title), q) {
			out = append(out, s)
		}
	}
	return out
}

func (m Model) handleSessionsOverlayKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	filtered := m.filteredSessions()
	switch k {
	case "esc":
		m.sessionsOverlayOpen = false
		return m, nil
	case "up", "k":
		if len(filtered) > 0 {
			m.sessionsSelected = (m.sessionsSelected - 1 + len(filtered)) % len(filtered)
		}
		return m, nil
	case "down", "j":
		if len(filtered) > 0 {
			m.sessionsSelected = (m.sessionsSelected + 1) % len(filtered)
		}
		return m, nil
	case "enter":
		if len(filtered) > 0 && m.sessionsSelected < len(filtered) {
			target := filtered[m.sessionsSelected]
			if target.SessionID == m.sessionID {
				m.sessionsOverlayOpen = false
				return m, nil
			}
			m.sessionSwitch = &sessionSwitch{targetID: target.SessionID}
			m.clipboardPasteID++
			m.setStatusNotice("Attaching to session " + shortID(target.SessionID) + "…")
			return m, switchSessionCmd(m.backend, target)
		}
		return m, nil
	case "c":
		if len(filtered) > 0 && m.sessionsSelected < len(filtered) {
			target := filtered[m.sessionsSelected].SessionID
			return m, copyClipboardCmd("Copied attach command", "vask attach "+target)
		}
		return m, nil
	case "backspace":
		if len(m.sessionsFilter) > 0 {
			runes := []rune(m.sessionsFilter)
			m.sessionsFilter = string(runes[:len(runes)-1])
			m.sessionsSelected = 0
		}
		return m, nil
	default:
		if len([]rune(k)) == 1 {
			m.sessionsFilter += k
			m.sessionsSelected = 0
		}
		return m, nil
	}
}

func (m Model) renderSessionsOverlay() string {
	var b strings.Builder
	b.WriteString(m.theme.SectionTitle.Render("Sessions Switcher") + "\n")
	b.WriteString(m.theme.HeaderMeta.Render("↑/↓ select · Enter switch · c copy · Esc close") + "\n")
	b.WriteString(fmt.Sprintf("Filter: %s_\n\n", m.sessionsFilter))

	filtered := m.filteredSessions()
	if len(filtered) == 0 {
		b.WriteString("  (no matching sessions)\n")
	} else {
		limit := min(len(filtered), max(1, m.modalHeight()-m.theme.HelpModal.GetVerticalFrameSize()-4))
		start := max(0, min(m.sessionsSelected-limit+1, len(filtered)-limit))
		for i := start; i < start+limit; i++ {
			s := filtered[i]
			cursor := "  "
			if i == m.sessionsSelected {
				cursor = m.theme.CompletionMatch.Render("▎") + " "
			}
			title := s.Title
			if title == "" {
				title = "(untitled)"
			}
			row := fmt.Sprintf("%s%s  [%s]  %s", cursor, shortID(s.SessionID), terminalText(s.WorkspaceRoot), terminalText(title))
			b.WriteString(ansi.Truncate(row, max(10, m.width-6), "…") + "\n")
		}
	}
	return renderPanel(m.theme.HelpModal, m.modalWidth(96), strings.TrimRight(b.String(), "\n"))
}

var builtinSlashAutocomplete = []autocompleteItem{
	{Text: "/help", Desc: "Show keybindings & slash commands"},
	{Text: "/sessions", Desc: "Interactive session switcher"},
	{Text: "/models", Desc: "List available models & profiles"},
	{Text: "/mode", Desc: "Switch mode (code|plan|architect|ask)"},
	{Text: "/approval", Desc: "Switch approval policy (ask|auto)"},
	{Text: "/mcp", Desc: "Inspect or reload MCP servers"},
	{Text: "/commands", Desc: "List custom slash commands"},
	{Text: "/diff", Desc: "Show workspace diff"},
	{Text: "/copy", Desc: "Copy the latest assistant response"},
	{Text: "/rewind", Desc: "Rewind last turn"},
	{Text: "/quit", Desc: "Detach and exit TUI"},
}

var subcommandAutocomplete = map[string][]autocompleteItem{
	"/copy": {{Text: "/copy code", Desc: "Copy the last fenced block"}},
	"/mode": {
		{Text: "/mode code", Desc: "Full coding & tool execution"},
		{Text: "/mode plan", Desc: "Read-only planning"},
		{Text: "/mode architect", Desc: "System design"},
		{Text: "/mode ask", Desc: "Q&A"},
	},
	"/approval": {
		{Text: "/approval ask", Desc: "Prompt before Tier 1/2 actions"},
		{Text: "/approval auto", Desc: "Auto-approve within sandbox"},
	},
	"/mcp": {
		{Text: "/mcp list", Desc: "List configured MCP servers"},
		{Text: "/mcp reload", Desc: "Reload MCP servers"},
		{Text: "/mcp on", Desc: "Expose MCP tool schemas"},
		{Text: "/mcp off", Desc: "Restore lazy tool selection"},
	},
}

func (m *Model) refreshAutocomplete() {
	val := m.ta.Value()
	m.acItems = nil
	m.acIndex = 0
	if val == "" || m.ta.Line() != 0 || m.ta.Column() != len([]rune(val)) {
		return
	}

	// Subcommand arguments: /mode , /approval , /mcp , /pack
	for prefix, items := range subcommandAutocomplete {
		if strings.HasPrefix(val, prefix+" ") {
			for _, it := range items {
				if strings.HasPrefix(it.Text, val) {
					m.acItems = append(m.acItems, it)
				}
			}
			return
		}
	}

	// Slash commands (built-in + custom)
	if strings.HasPrefix(val, "/") && !strings.Contains(val, " ") {
		for _, it := range builtinSlashAutocomplete {
			if strings.HasPrefix(it.Text, val) {
				m.acItems = append(m.acItems, it)
			}
		}
		for _, cmd := range m.customCommands {
			name := "/" + cmd.Name
			if strings.HasPrefix(name, val) {
				m.acItems = append(m.acItems, autocompleteItem{Text: name, Desc: cmd.Description})
			}
		}
		return
	}

	// Only slash commands with flags should suggest flags in the composer.
	fields := strings.Fields(val)
	if len(fields) > 1 && fields[0] == "/rewind" {
		last := fields[len(fields)-1]
		if strings.HasSuffix(val, last) && strings.HasPrefix(last, "-") && strings.HasPrefix("--force", last) {
			m.acItems = append(m.acItems, autocompleteItem{Text: "--force", Desc: "Confirm overwriting conflicting changes"})
		}
	}
}

func (m *Model) acceptAutocomplete() {
	if len(m.acItems) == 0 || m.acIndex >= len(m.acItems) {
		return
	}
	chosen := m.acItems[m.acIndex].Text
	val := m.ta.Value()
	if strings.HasPrefix(chosen, "--") {
		idx := strings.LastIndexAny(val, " \t") + 1
		if idx >= 0 {
			m.ta.SetValue(val[:idx] + chosen + " ")
		}
	} else {
		m.ta.SetValue(chosen + " ")
	}
	m.ta.CursorEnd()
	m.acItems = nil
	m.acIndex = 0
}

func (m Model) renderAutocompletePopup() string {
	var b strings.Builder
	b.WriteString(m.theme.SectionTitle.Render("Completions") + "\n")
	style := m.theme.HelpModal.Padding(0, 1)
	limit := min(len(m.acItems), max(1, min(6, m.modalHeight()-style.GetVerticalFrameSize()-2)))
	start := max(0, min(m.acIndex-limit+1, len(m.acItems)-limit))
	for i := start; i < start+limit; i++ {
		it := m.acItems[i]
		cursor := "  "
		if i == m.acIndex {
			cursor = m.theme.CompletionMatch.Render("▎") + " "
		}
		row := fmt.Sprintf("%s%-18s %s", cursor, terminalText(it.Text), terminalText(it.Desc))
		b.WriteString(ansi.Truncate(row, max(16, min(66, m.width-4)), "…") + "\n")
	}
	b.WriteString("  [Tab/Right: accept  Up/Down: cycle  Esc: dismiss]")
	return renderPanel(style, m.modalWidth(68), b.String())
}
