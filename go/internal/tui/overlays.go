package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/vask-ai/vask/internal/ipc"
)

type sessionSwitchedMsg struct {
	SessionID string
	Err       error
}

func switchSessionCmd(backend DaemonBackend, sessionID string) tea.Cmd {
	return func() tea.Msg {
		if backend == nil {
			return sessionSwitchedMsg{SessionID: sessionID}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := backend.SessionAttach(ctx, ipc.SessionAttachParams{SessionID: sessionID})
		return sessionSwitchedMsg{SessionID: sessionID, Err: err}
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
			target := filtered[m.sessionsSelected].SessionID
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
	b.WriteString("Sessions Switcher (Up/Down or j/k, type to filter, Enter switch, c copy, Esc close)\n")
	b.WriteString(fmt.Sprintf("Filter: %s_\n\n", m.sessionsFilter))

	filtered := m.filteredSessions()
	if len(filtered) == 0 {
		b.WriteString("  (no matching sessions)\n")
	} else {
		limit := len(filtered)
		if limit > 12 {
			limit = 12
		}
		for i := 0; i < limit; i++ {
			s := filtered[i]
			cursor := "  "
			if i == m.sessionsSelected {
				cursor = m.theme.CompletionMatch.Render("▎") + " "
			}
			title := s.Title
			if title == "" {
				title = "(untitled)"
			}
			b.WriteString(fmt.Sprintf("%s%s  [%s]  %s\n", cursor, shortID(s.SessionID), s.WorkspaceRoot, title))
		}
	}
	return m.theme.HelpModal.Width(max(40, m.width-2)).Render(strings.TrimRight(b.String(), "\n"))
}

var builtinSlashAutocomplete = []autocompleteItem{
	{Text: "/help", Desc: "Show keybindings & slash commands"},
	{Text: "/sessions", Desc: "Interactive session switcher"},
	{Text: "/models", Desc: "List available models & profiles"},
	{Text: "/mode", Desc: "Switch mode (code|plan|architect|ask)"},
	{Text: "/approval", Desc: "Switch approval policy (ask|auto)"},
	{Text: "/mcp", Desc: "Inspect or reload MCP servers"},
	{Text: "/pack", Desc: "List or install curated packs"},
	{Text: "/commands", Desc: "List custom slash commands"},
	{Text: "/diff", Desc: "Show workspace diff"},
	{Text: "/copy", Desc: "Copy the latest assistant response"},
	{Text: "/rewind", Desc: "Rewind last turn"},
	{Text: "/clear", Desc: "Clear transcript"},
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
		{Text: "/mcp tools", Desc: "List MCP tools"},
		{Text: "/mcp reload", Desc: "Reload MCP servers"},
	},
	"/pack": {
		{Text: "/pack list", Desc: "List curated packs"},
		{Text: "/pack info", Desc: "Inspect a pack"},
		{Text: "/pack install", Desc: "Install a pack"},
	},
}

var flagAutocomplete = []autocompleteItem{
	{Text: "--provider", Desc: "Provider or profile"},
	{Text: "--model", Desc: "Model name override"},
	{Text: "--mode", Desc: "Execution mode"},
	{Text: "--approval", Desc: "Approval policy"},
	{Text: "--tool-scope", Desc: "Tool schema scope"},
	{Text: "--output-format", Desc: "Headless output format"},
	{Text: "--with-mcp", Desc: "Attach MCP schemas"},
	{Text: "--fix", Desc: "Safe remediation"},
}

func (m *Model) refreshAutocomplete() {
	val := m.ta.Value()
	m.acItems = nil
	m.acIndex = 0
	if val == "" {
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

	// Flags: --...
	fields := strings.Fields(val)
	if len(fields) > 0 {
		last := fields[len(fields)-1]
		if strings.HasPrefix(last, "--") && !strings.HasSuffix(val, " ") {
			for _, it := range flagAutocomplete {
				if strings.HasPrefix(it.Text, last) {
					m.acItems = append(m.acItems, it)
				}
			}
			return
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
		idx := strings.LastIndex(val, "--")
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
	limit := len(m.acItems)
	if limit > 6 {
		limit = 6
	}
	for i := 0; i < limit; i++ {
		it := m.acItems[i]
		cursor := "  "
		if i == m.acIndex {
			cursor = m.theme.CompletionMatch.Render("▎") + " "
		}
		b.WriteString(fmt.Sprintf("%s%-18s %s\n", cursor, it.Text, it.Desc))
	}
	b.WriteString("  [Tab/Right: accept  Up/Down: cycle  Esc: dismiss]")
	return m.theme.HelpModal.Padding(0, 1).Width(max(18, min(68, m.width-2))).Render(b.String())
}
