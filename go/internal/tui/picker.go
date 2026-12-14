package tui

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"encoding/json"
	"github.com/charmbracelet/x/ansi"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"sort"
	"strings"
	"unicode/utf8"
)

type choice struct {
	label, profile, model string
	stamp                 int64
}
type picker struct {
	title, query, status string
	rows                 []choice
	pos                  int
	id                   int
}
type picked struct {
	id  int
	row choice
}
type loaded struct {
	id     int
	rows   []choice
	status string
}

func (m Model) openPicker(title string) (tea.Model, tea.Cmd) {
	m.pick = picker{title: title, status: "Loading…", id: m.pick.id + 1}
	m.clipboardPasteID++
	return m, func() tea.Msg {
		out := loaded{id: m.pick.id}
		if title == "Models" {
			msg := listModelsCmd(m.backend, m.workspaceRoot)().(ModelsListedMsg)
			if msg.Err != nil || msg.Result == nil {
				out.status = "Could not load models"
				return out
			}
			seen := map[string]bool{}
			add := func(p, id, kind string) {
				if id == "" || seen[p+"/"+id] {
					return
				}
				seen[p+"/"+id] = true
				out.rows = append(out.rows, choice{label: kind + " · " + p + " / " + id, profile: p, model: id})
			}
			for _, e := range msg.Result.LocalEngines {
				if e.Reachable {
					for _, id := range e.Models {
						add(e.Name, id, "local · reachable")
					}
				}
			}
			for _, v := range msg.Result.OllamaModels {
				add("ollama", v.Name, "local · reachable")
			}
			for _, p := range msg.Result.Profiles {
				kind := "cloud"
				if p.LocalOnly || llm.IsLoopbackBaseURL(p.BaseURL) {
					kind = "local"
				}
				add(p.Name, p.Model, kind)
			}
			return out
		}
		b, ok := m.backend.(interface {
			SessionExport(context.Context, ipc.SessionExportParams) (*ipc.SessionExportResult, error)
		})
		if !ok {
			return out
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := m.backend.SessionList(ctx, ipc.SessionListParams{Limit: 100})
		if err != nil {
			out.status = "History unavailable"
			return out
		}
		for _, s := range res.Sessions {
			if s.WorkspaceRoot != m.workspaceRoot {
				continue
			}
			log, err := b.SessionExport(ctx, ipc.SessionExportParams{SessionID: s.SessionID})
			if err != nil {
				out.status = "Partial history"
				if ctx.Err() != nil {
					break
				}
				continue
			}
			for i := len(log.Events) - 1; i >= 0; i-- {
				ev := log.Events[i]
				if ev.Type != "op.accepted" {
					continue
				}
				var data struct{ Prompt string }
				if json.Unmarshal(ev.Payload, &data) == nil && data.Prompt != "" {
					out.rows = append(out.rows, choice{label: data.Prompt, stamp: ev.TsUnixMs})
				}
			}
		}
		sort.SliceStable(out.rows, func(i, j int) bool { return out.rows[i].stamp > out.rows[j].stamp })
		return out
	}
}
func (p picker) matches() []choice {
	var rows []choice
	q := strings.ToLower(p.query)
	for _, r := range p.rows {
		if strings.Contains(strings.ToLower(r.label), q) {
			rows = append(rows, r)
		}
	}
	return rows
}
func (m Model) pickKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := &m.pick
	k := msg.String()
	rows := p.matches()
	switch {
	case k == "esc":
		p.title = ""
	case k == "up" || k == "k" && p.title == "Models" && p.query == "":
		p.pos--
	case k == "down" || k == "j" && p.title == "Models" && p.query == "" || k == m.terminal.Key("history") && p.title == "History":
		p.pos++
	case k == "enter" || k == "tab":
		if len(rows) > 0 {
			row := rows[p.pos]
			if p.title == "History" {
				m.ta.SetValue(row.label)
				m.resizeLayout()
				p.title = ""
			} else {
				id := p.id
				return m, func() tea.Msg { return picked{id, row} }
			}
		}
	case k == "backspace":
		_, size := utf8.DecodeLastRuneInString(p.query)
		p.query = p.query[:len(p.query)-size]
		p.pos = 0
	case msg.Text != "":
		p.query += msg.Text
		p.pos = 0
	}
	if len(rows) > 0 {
		p.pos = (p.pos + len(rows)) % len(rows)
	} else {
		p.pos = 0
	}
	return m, nil
}
func (m Model) pickerView() string {
	p := m.pick
	rows := p.matches()
	w := m.modalWidth(90)
	lines := []string{m.theme.SectionTitle.Render(p.title) + "  › " + terminalText(p.query), p.status}
	n := min(6, max(1, m.modalHeight()-6))
	start := max(0, p.pos-n+1)
	for i := start; i < min(len(rows), start+n); i++ {
		label := strings.ReplaceAll(terminalText(rows[i].label), "\n", " ↵ ")
		if q := p.query; q != "" {
			if at := strings.Index(strings.ToLower(label), strings.ToLower(q)); at >= 0 {
				a := utf8.RuneCountInString(strings.ToLower(label)[:at])
				r := []rune(label)
				b := a + utf8.RuneCountInString(q)
				if b <= len(r) {
					prefix := ansi.TruncateLeft(string(r[:a]), max(0, ansi.StringWidth(string(r[:a]))-w/3), "…")
					label = prefix + m.theme.SectionTitle.Underline(true).Render(string(r[a:b])) + string(r[b:])
				}
			}
		}
		marker := "  "
		if i == p.pos {
			marker = "› "
		}
		lines = append(lines, marker+label)
	}
	if len(rows) == 0 && p.status == "" {
		lines = append(lines, "No matches")
	}
	hint := "↑ ↓  Move   Enter  Select   Esc  Close"
	if p.title == "History" {
		hint = m.terminal.Key("history") + "  Next   Enter/Tab  Use   Esc  Back"
	}
	return renderPanel(m.theme.HelpModal, w, strings.Join(append(lines, m.theme.FooterHint.Render(hint)), "\n"))
}
