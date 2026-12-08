package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/vask-ai/vask/internal/ipc"
)

const rpcTimeout = 10 * time.Second

// Options configures a Bubble Tea v2 interactive vask session Model.
type Options struct {
	Backend         DaemonBackend
	SessionID       string
	WorkspaceRoot   string
	ProviderProfile string
	Model           string
	ApprovalMode    string // "ask" or "auto"
	WithMCP         bool
	ToolScope       string
	RunnerReady     bool
	LandlockABI     int
	InitialStatus   string
	InitialLastSeq  int64
	InitialPending  []ipc.PendingApprovalSummary
}

// Async tea.Msg types emitted by tea.Cmd workers.
type (
	EventMsg         struct{ Event ipc.EventEmittedParams }
	StreamClosedMsg  struct{}
	TurnSubmittedMsg struct {
		Result *ipc.TurnSubmitResult
		Err    error
	}
	TurnCancelledMsg struct {
		Result *ipc.TurnCancelResult
		Err    error
	}
	ApprovalDecidedMsg struct {
		ApprovalID string
		Decision   string
		Err        error
	}
	SessionsListedMsg struct {
		Result *ipc.SessionListResult
		Err    error
	}
	ModelsListedMsg struct {
		Result *ipc.ModelsListResult
		Err    error
	}
	MCPListedMsg struct {
		Result *ipc.MCPListResult
		Err    error
	}
	MCPReloadedMsg struct {
		Result *ipc.MCPReloadResult
		Err    error
	}
	SessionCompactedMsg struct {
		Result *ipc.SessionCompactResult
		Err    error
	}
	SessionDiffMsg struct {
		Result *ipc.SessionDiffResult
		Err    error
	}
	SessionRewoundMsg struct {
		Result *ipc.SessionRewindResult
		Err    error
	}
	SubagentsListedMsg struct {
		Result *ipc.SubagentListResult
		Err    error
	}
	SubagentCancelledMsg struct {
		Result *ipc.SubagentCancelResult
		Err    error
	}
	SchedulesListedMsg struct {
		Result *ipc.ScheduleListResult
		Err    error
	}
	ScheduleActionMsg struct {
		Notice string
		Err    error
	}
	DetachedMsg struct {
		Err error
	}
)

// Model implements tea.Model for the interactive vask TUI.
type Model struct {
	backend DaemonBackend

	sessionID       string
	workspaceRoot   string
	workspaceBase   string
	providerProfile string
	model           string
	modelOverride   string
	approvalMode    string
	daemonAuto      bool
	withMCP         bool
	toolScope       string
	runnerReady     bool
	landlockABI     int
	sandboxDegraded bool
	degradedCaps    []string

	connStatus    string
	sessionStatus string
	stepStatus    string
	activeTurnID  string
	lastSeq       int64
	replayCutoff  int64

	pendingApprovals []ipc.PendingApprovalSummary
	toolNamesByCall  map[string]string
	finishedTurns    map[string]bool
	transcript       *transcript

	vp            viewport.Model
	ta            textarea.Model
	sp            spinner.Model
	hasDarkBg     bool
	theme         Theme
	width         int
	height        int
	autoScroll    bool
	showReasoning bool
	statusNotice  string
	detaching     bool
}

// NewModel constructs the Bubble Tea v2 Model for an attached session.
func NewModel(opts Options) Model {
	hasDark := true
	theme := newTheme(hasDark)

	vp := viewport.New()
	vp.SoftWrap = true
	vp.MouseWheelEnabled = true
	vp.FillHeight = true

	ta := textarea.New()
	ta.Prompt = "› "
	ta.Placeholder = "Ask vask... (Enter to send, Shift+Enter or Ctrl+J for newline, /help for commands)"
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.SetHeight(3)
	ta.KeyMap.InsertNewline.SetKeys("shift+enter", "ctrl+j")
	ta.SetStyles(textarea.DefaultStyles(hasDark))
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.Dot

	approvalMode := normalizeApprovalMode(opts.ApprovalMode)
	daemonAuto := strings.EqualFold(strings.TrimSpace(opts.ApprovalMode), "auto") ||
		strings.EqualFold(strings.TrimSpace(opts.ApprovalMode), "workspace-write")

	wsBase := filepath.Base(opts.WorkspaceRoot)
	if wsBase == "" || wsBase == "." || wsBase == string(filepath.Separator) {
		wsBase = opts.WorkspaceRoot
	}
	if wsBase == "" {
		wsBase = "workspace"
	}

	landlockABI := opts.LandlockABI
	if landlockABI < 0 {
		landlockABI = 0
	}

	status := opts.InitialStatus
	if status == "" {
		status = "idle"
	}

	m := Model{
		backend:          opts.Backend,
		sessionID:        opts.SessionID,
		workspaceRoot:    opts.WorkspaceRoot,
		workspaceBase:    wsBase,
		providerProfile:  opts.ProviderProfile,
		model:            opts.Model,
		approvalMode:     approvalMode,
		daemonAuto:       daemonAuto,
		withMCP:          opts.WithMCP,
		toolScope:        opts.ToolScope,
		runnerReady:      opts.RunnerReady,
		landlockABI:      landlockABI,
		connStatus:       "connected",
		sessionStatus:    status,
		lastSeq:          opts.InitialLastSeq,
		replayCutoff:     opts.InitialLastSeq,
		pendingApprovals: append([]ipc.PendingApprovalSummary(nil), opts.InitialPending...),
		toolNamesByCall:  make(map[string]string),
		finishedTurns:    make(map[string]bool),
		transcript:       newTranscript(),
		vp:               vp,
		ta:               ta,
		sp:               sp,
		hasDarkBg:        hasDark,
		theme:            theme,
		width:            100,
		height:           32,
		autoScroll:       true,
	}
	m.resizeLayout()
	m.refreshViewport()
	return m
}

// Init requests terminal background color, focuses the composer, starts the spinner,
// and begins pumping incoming daemon events.
func (m Model) Init() tea.Cmd {
	var cmds []tea.Cmd
	cmds = append(cmds, tea.RequestBackgroundColor, m.ta.Focus(), m.sp.Tick)
	if m.backend != nil && m.backend.Events() != nil {
		cmds = append(cmds, waitForEventCmd(m.backend.Events()))
	}
	return tea.Batch(cmds...)
}

// Update handles Bubble Tea v2 messages without performing blocking I/O.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		m.hasDarkBg = msg.IsDark()
		m.theme = newTheme(m.hasDarkBg)
		m.ta.SetStyles(textarea.DefaultStyles(m.hasDarkBg))
		m.refreshViewport()
		return m, nil

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.resizeLayout()
		m.refreshViewport()
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		return m, cmd

	case tea.MouseWheelMsg:
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		m.autoScroll = m.vp.AtBottom()
		return m, cmd

	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)

	case EventMsg:
		cmd := m.handleEvent(msg.Event)
		m.refreshViewport()
		if m.backend != nil && m.backend.Events() != nil {
			return m, tea.Batch(cmd, waitForEventCmd(m.backend.Events()))
		}
		return m, cmd

	case StreamClosedMsg:
		m.connStatus = "disconnected"
		m.activeTurnID = ""
		m.sessionStatus = "idle"
		m.stepStatus = ""
		m.setStatusNotice("Daemon event stream disconnected.")
		m.transcript.appendError(0, "Daemon event stream disconnected.")
		m.refreshViewport()
		return m, nil

	case TurnSubmittedMsg:
		if msg.Err != nil {
			m.stepStatus = ""
			m.setStatusNotice("Submit failed: " + msg.Err.Error())
			m.transcript.appendError(0, "Failed to submit turn: "+msg.Err.Error())
			m.refreshViewport()
		} else if msg.Result != nil {
			if !m.finishedTurns[msg.Result.TurnID] {
				m.activeTurnID = msg.Result.TurnID
			}
			m.setStatusNotice("")
		}
		return m, nil

	case TurnCancelledMsg:
		if msg.Err != nil {
			m.setStatusNotice("Cancel failed: " + msg.Err.Error())
		} else if msg.Result != nil && msg.Result.Interrupting {
			m.setStatusNotice("Cancelling active turn...")
		} else {
			m.setStatusNotice("No active turn to cancel.")
		}
		return m, nil

	case ApprovalDecidedMsg:
		if msg.Err != nil {
			m.setStatusNotice("Approval failed: " + msg.Err.Error())
			m.transcript.appendError(0, "Approval decision failed: "+msg.Err.Error())
			m.refreshViewport()
		} else {
			m.removePendingApproval(msg.ApprovalID)
			m.setStatusNotice(fmt.Sprintf("Sent approval decision: %s", msg.Decision))
			m.resizeLayout()
		}
		return m, nil

	case SessionsListedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to list sessions: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(formatSessionsNotice(msg.Result.Sessions))
		}
		m.refreshViewport()
		return m, nil

	case ModelsListedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to list models: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(formatModelsNotice(msg.Result))
		}
		m.refreshViewport()
		return m, nil

	case MCPListedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to list MCP servers: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(formatMCPNotice(msg.Result.Servers, msg.Result.Warnings, false))
		}
		m.refreshViewport()
		return m, nil

	case MCPReloadedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to reload MCP servers: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(formatMCPNotice(msg.Result.Servers, msg.Result.Warnings, true))
		}
		m.refreshViewport()
		return m, nil

	case SessionCompactedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Compaction failed: "+msg.Err.Error())
			m.refreshViewport()
		} else if msg.Result != nil && !msg.Result.Compacted {
			m.transcript.appendNotice("Nothing old enough to compact yet.")
			m.refreshViewport()
		} else {
			m.setStatusNotice("Context compacted.")
		}
		return m, nil

	case SessionDiffMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to compute diff: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(formatDiffNotice(msg.Result))
		}
		m.refreshViewport()
		return m, nil

	case SessionRewoundMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Rewind failed: "+msg.Err.Error())
			m.refreshViewport()
		} else if msg.Result != nil {
			m.setStatusNotice(fmt.Sprintf("Rewound %d turn(s) to seq %d.", msg.Result.RewoundTurns, msg.Result.RewoundToSeq))
		}
		return m, nil

	case SubagentsListedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to list subagents: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(formatSubagentsNotice(msg.Result.Subagents))
		}
		m.refreshViewport()
		return m, nil

	case SubagentCancelledMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to cancel subagent: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(fmt.Sprintf("Subagent %s -> %s", msg.Result.SubagentID, msg.Result.Status))
		}
		m.refreshViewport()
		return m, nil

	case SchedulesListedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to list schedules: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.transcript.appendNotice(formatSchedulesNotice(msg.Result.Schedules))
		}
		m.refreshViewport()
		return m, nil

	case ScheduleActionMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Schedule command failed: "+msg.Err.Error())
		} else if msg.Notice != "" {
			m.transcript.appendNotice(msg.Notice)
		}
		m.refreshViewport()
		return m, nil

	case DetachedMsg:
		return m, tea.Quit
	}

	if len(m.pendingApprovals) == 0 && !m.detaching {
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *Model) setStatusNotice(notice string) {
	wasEmpty := m.statusNotice == ""
	isEmpty := notice == ""
	m.statusNotice = notice
	if wasEmpty != isEmpty {
		m.resizeLayout()
	}
}

func (m Model) handleKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	switch k {
	case "ctrl+c", "ctrl+d":
		if m.detaching {
			return m, tea.Quit
		}
		m.detaching = true
		m.setStatusNotice("Detaching without interrupting active turn...")
		return m, detachCmd(m.backend, m.sessionID)

	case "ctrl+r":
		m.showReasoning = !m.showReasoning
		m.refreshViewport()
		return m, nil

	case "pgup":
		m.vp.PageUp()
		m.autoScroll = m.vp.AtBottom()
		return m, nil

	case "pgdown":
		m.vp.PageDown()
		m.autoScroll = m.vp.AtBottom()
		return m, nil

	case "esc":
		if m.isTurnActive() {
			return m, cancelTurnCmd(m.backend, m.sessionID, m.activeTurnID)
		}
		return m, nil
	}

	// Interactive approval modal intercepts a/s/d while pending approvals exist.
	if len(m.pendingApprovals) > 0 {
		ap := m.pendingApprovals[0]
		targetSession := ap.SessionID
		if targetSession == "" {
			targetSession = m.sessionID
		}
		switch k {
		case "a":
			return m, decideApprovalCmd(m.backend, targetSession, ap.ApprovalID, "allow_once")
		case "s":
			if ap.Tier >= 2 {
				m.setStatusNotice("Session grant disabled on Tier 2 elevated actions — press [a] Allow once or [d] Deny.")
				return m, nil
			}
			return m, decideApprovalCmd(m.backend, targetSession, ap.ApprovalID, "allow_session")
		case "d":
			return m, decideApprovalCmd(m.backend, targetSession, ap.ApprovalID, "deny")
		default:
			return m, nil
		}
	}

	switch k {
	case "enter":
		raw := strings.TrimSpace(m.ta.Value())
		if raw == "" {
			return m, nil
		}
		m.ta.Reset()
		m.autoScroll = true
		m.setStatusNotice("")
		if strings.HasPrefix(raw, "/") {
			return m.handleSlashCommand(raw)
		}
		m.stepStatus = "submitting..."
		return m, submitTurnCmd(m.backend, m.sessionID, raw, m.modelOverride, m.withMCP, m.toolScope)

	case "shift+enter", "ctrl+j":
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		return m, cmd
	}

	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	return m, cmd
}

func (m Model) handleSlashCommand(raw string) (tea.Model, tea.Cmd) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return m, nil
	}
	cmdName := strings.ToLower(fields[0])
	arg := ""
	if len(fields) > 1 {
		arg = strings.TrimSpace(strings.TrimPrefix(raw, fields[0]))
	}

	switch cmdName {
	case "/help":
		m.transcript.appendNotice(helpText())
		m.refreshViewport()
		return m, nil

	case "/sessions":
		m.transcript.appendNotice("Fetching sessions from vaskd...")
		m.refreshViewport()
		return m, listSessionsCmd(m.backend)

	case "/models":
		m.transcript.appendNotice("Discovering models & profiles...")
		m.refreshViewport()
		return m, listModelsCmd(m.backend, m.workspaceRoot)

	case "/mcp":
		sub := strings.ToLower(strings.TrimSpace(arg))
		switch sub {
		case "":
			m.transcript.appendNotice("Inspecting MCP servers...")
			m.refreshViewport()
			return m, listMCPCmd(m.backend, m.workspaceRoot)
		case "reload":
			m.transcript.appendNotice("Reloading MCP servers...")
			m.refreshViewport()
			return m, reloadMCPCmd(m.backend, m.workspaceRoot)
		case "on", "enable":
			m.withMCP = true
			m.transcript.appendNotice("MCP tool schemas enabled for subsequent turns in this session (/mcp off to revert to lazy core-first mode).")
			m.refreshViewport()
			return m, nil
		case "off", "disable":
			m.withMCP = false
			m.transcript.appendNotice("MCP tool schemas set to lazy core_tools_first mode for subsequent turns.")
			m.refreshViewport()
			return m, nil
		default:
			m.transcript.appendNotice("Usage: /mcp [reload|on|off]")
			m.refreshViewport()
			return m, nil
		}

	case "/agents":
		if len(fields) == 1 || (len(fields) == 2 && strings.EqualFold(fields[1], "list")) {
			m.transcript.appendNotice("Listing session subagents...")
			m.refreshViewport()
			return m, listSubagentsCmd(m.backend, m.sessionID)
		}
		if len(fields) == 2 && strings.EqualFold(fields[1], "all") {
			m.transcript.appendNotice("Listing all subagents...")
			m.refreshViewport()
			return m, listSubagentsCmd(m.backend, "")
		}
		if len(fields) >= 3 && strings.EqualFold(fields[1], "cancel") {
			m.transcript.appendNotice("Cancelling subagent " + fields[2] + "...")
			m.refreshViewport()
			return m, cancelSubagentCmd(m.backend, fields[2])
		}
		m.transcript.appendNotice("Usage: /agents [list|all|cancel <subagentId>]")
		m.refreshViewport()
		return m, nil

	case "/schedule":
		if len(fields) == 1 || (len(fields) == 2 && strings.EqualFold(fields[1], "list")) {
			m.transcript.appendNotice("Listing persistent schedules...")
			m.refreshViewport()
			return m, listSchedulesCmd(m.backend)
		}
		if len(fields) == 3 {
			sub := strings.ToLower(fields[1])
			id := fields[2]
			switch sub {
			case "run":
				return m, runScheduleCmd(m.backend, id)
			case "enable":
				return m, toggleScheduleCmd(m.backend, id, true)
			case "disable":
				return m, toggleScheduleCmd(m.backend, id, false)
			case "delete":
				return m, deleteScheduleCmd(m.backend, id)
			}
		}
		m.transcript.appendNotice("Usage: /schedule [list|run <id>|enable <id>|disable <id>|delete <id>] (create via `vask schedule add ...`)")
		m.refreshViewport()
		return m, nil

	case "/compact":
		if m.isTurnActive() {
			m.transcript.appendNotice("Cannot compact while a turn is active.")
			m.refreshViewport()
			return m, nil
		}
		m.transcript.appendNotice("Compacting older session turns...")
		m.refreshViewport()
		return m, compactSessionCmd(m.backend, m.sessionID, arg)

	case "/diff":
		m.transcript.appendNotice("Computing session workspace diff...")
		m.refreshViewport()
		return m, diffSessionCmd(m.backend, m.sessionID)

	case "/rewind":
		if m.isTurnActive() {
			m.transcript.appendNotice("Cannot rewind while a turn is active.")
			m.refreshViewport()
			return m, nil
		}
		turns := 1
		force := false
		for _, f := range fields[1:] {
			if f == "--force" || f == "-f" {
				force = true
				continue
			}
			n, err := strconv.Atoi(f)
			if err != nil || n < 1 {
				m.transcript.appendNotice("Usage: /rewind [turns] [--force]")
				m.refreshViewport()
				return m, nil
			}
			turns = n
		}
		m.transcript.appendNotice(fmt.Sprintf("Rewinding %d turn(s)...", turns))
		m.refreshViewport()
		return m, rewindSessionCmd(m.backend, m.sessionID, turns, force)

	case "/model":
		if arg == "" {
			m.transcript.appendNotice(fmt.Sprintf("Current model: %s (usage: /model <provider>/<model> or profile name)", m.displayModel()))
			m.refreshViewport()
			return m, nil
		}
		m.modelOverride = normalizeModelArg(arg)
		m.model = arg
		m.transcript.appendNotice(fmt.Sprintf("Model set for subsequent turns: %s", m.displayModel()))
		m.refreshViewport()
		return m, nil

	case "/approval":
		switch strings.ToLower(arg) {
		case "ask", "auto":
			m.approvalMode = strings.ToLower(arg)
			if m.approvalMode == "ask" && m.daemonAuto {
				m.transcript.appendNotice("Approval mode badge set to ask (note: session was created on daemon with --approval auto; Tier 1 tools execute automatically in this session).")
			} else {
				m.transcript.appendNotice(fmt.Sprintf("Approval mode set to %s (Tier 2 elevated actions always require manual approval).", m.approvalMode))
			}
		default:
			m.transcript.appendNotice("Usage: /approval <ask|auto>")
		}
		m.refreshViewport()
		return m, nil

	case "/reasoning":
		m.showReasoning = !m.showReasoning
		state := "collapsed"
		if m.showReasoning {
			state = "expanded"
		}
		m.transcript.appendNotice("Reasoning blocks " + state + ".")
		m.refreshViewport()
		return m, nil

	case "/cancel":
		if !m.isTurnActive() {
			m.transcript.appendNotice("No active turn to cancel.")
			m.refreshViewport()
			return m, nil
		}
		return m, cancelTurnCmd(m.backend, m.sessionID, m.activeTurnID)

	case "/detach", "/quit", "/exit":
		m.detaching = true
		return m, detachCmd(m.backend, m.sessionID)

	default:
		m.transcript.appendNotice(fmt.Sprintf("Unknown command %q. Type /help for available commands.", cmdName))
		m.refreshViewport()
		return m, nil
	}
}

func (m *Model) handleEvent(ev ipc.EventEmittedParams) tea.Cmd {
	if ev.Seq > 0 && ev.Seq <= m.lastSeq {
		return nil
	}
	if ev.Seq > m.lastSeq {
		m.lastSeq = ev.Seq
	}
	m.transcript.applyEvent(ev)

	switch ev.Type {
	case "session.state_changed":
		var p struct {
			To string `json:"to"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.To != "" {
			m.sessionStatus = p.To
			if p.To == "idle" || p.To == "failed" {
				m.activeTurnID = ""
				m.stepStatus = ""
			}
		}

	case "turn.started":
		if ev.TurnID != "" {
			m.activeTurnID = ev.TurnID
		}
		var p struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Model != "" && m.model == "" {
			m.model = p.Model
		}
		if m.stepStatus == "" {
			if m.model != "" {
				m.stepStatus = fmt.Sprintf("Waiting for %s...", m.model)
			} else {
				m.stepStatus = "Waiting for model..."
			}
		}

	case "step.started":
		if ev.TurnID != "" {
			m.activeTurnID = ev.TurnID
		}
		var p struct {
			Step   int    `json:"step"`
			Model  string `json:"model"`
			Status string `json:"status"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			if p.Model != "" && m.model == "" {
				m.model = p.Model
			}
			status := strings.TrimSpace(p.Status)
			if status == "" {
				if p.Model != "" {
					status = fmt.Sprintf("Waiting for %s...", p.Model)
				} else {
					status = "Waiting for model..."
				}
			}
			m.stepStatus = status
		}

	case "assistant.delta", "assistant.message":
		m.stepStatus = ""

	case "tool.proposed":
		m.stepStatus = ""
		var p struct {
			CallID string `json:"callId"`
			Tool   string `json:"tool"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" && p.Tool != "" {
			m.toolNamesByCall[p.CallID] = p.Tool
		}

	case "approval.requested":
		m.stepStatus = ""
		var p struct {
			ApprovalID string   `json:"approvalId"`
			CallID     string   `json:"callId"`
			Tier       int      `json:"tier"`
			Summary    string   `json:"summary"`
			Command    *string  `json:"command"`
			Paths      []string `json:"paths"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.ApprovalID != "" {
			// Only auto-approve live Tier 1 approvals when user toggled `/approval auto` in TUI.
			if m.approvalMode == "auto" && p.Tier < 2 && ev.Seq > m.replayCutoff {
				return decideApprovalCmd(m.backend, m.sessionID, p.ApprovalID, "allow_session")
			}
			m.addPendingApproval(ipc.PendingApprovalSummary{
				ApprovalID: p.ApprovalID,
				TurnID:     ev.TurnID,
				CallID:     p.CallID,
				Tool:       m.toolNamesByCall[p.CallID],
				Tier:       p.Tier,
				Summary:    p.Summary,
				Command:    p.Command,
				Paths:      p.Paths,
			})
			m.resizeLayout()
		}

	case "approval.resolved":
		var p struct {
			ApprovalID string `json:"approvalId"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.ApprovalID != "" {
			m.removePendingApproval(p.ApprovalID)
			m.resizeLayout()
		}

	case "subagent.approval_needed":
		var p struct {
			SubagentID     string   `json:"subagentId"`
			ChildSessionID string   `json:"childSessionId"`
			SubagentRole   string   `json:"subagentRole"`
			ApprovalID     string   `json:"approvalId"`
			ChildTurnID    string   `json:"childTurnId"`
			CallID         string   `json:"callId"`
			Tool           string   `json:"tool"`
			Tier           int      `json:"tier"`
			Summary        string   `json:"summary"`
			Command        *string  `json:"command"`
			Paths          []string `json:"paths"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.ApprovalID != "" {
			targetSession := p.ChildSessionID
			if targetSession == "" {
				targetSession = m.sessionID
			}
			m.addPendingApproval(ipc.PendingApprovalSummary{
				ApprovalID:   p.ApprovalID,
				SessionID:    targetSession,
				SubagentID:   p.SubagentID,
				SubagentRole: p.SubagentRole,
				TurnID:       p.ChildTurnID,
				CallID:       p.CallID,
				Tool:         p.Tool,
				Tier:         p.Tier,
				Summary:      p.Summary,
				Command:      p.Command,
				Paths:        p.Paths,
			})
			m.resizeLayout()
		}

	case "subagent.approval_resolved":
		var p struct {
			ApprovalID string `json:"approvalId"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.ApprovalID != "" {
			m.removePendingApproval(p.ApprovalID)
			m.resizeLayout()
		}

	case "subagent.completed", "subagent.failed", "subagent.cancelled":
		var p struct {
			SubagentID string `json:"subagentId"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.SubagentID != "" {
			m.removePendingSubagentApprovals(p.SubagentID)
			m.resizeLayout()
		}

	case "security.warning":
		var p struct {
			Code                 string   `json:"code"`
			DegradedCapabilities []string `json:"degradedCapabilities"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			m.sandboxDegraded = true
			if len(p.DegradedCapabilities) > 0 {
				m.degradedCaps = p.DegradedCapabilities
			}
		}

	case "turn.completed":
		if ev.TurnID != "" {
			m.finishedTurns[ev.TurnID] = true
		}
		m.activeTurnID = ""
		m.sessionStatus = "idle"
		m.stepStatus = ""

	case "turn.failed":
		if ev.TurnID != "" {
			m.finishedTurns[ev.TurnID] = true
		}
		m.activeTurnID = ""
		m.sessionStatus = "idle"
		m.stepStatus = ""
		var p struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		msg := strings.TrimSpace(strings.ReplaceAll(p.Message, "\n", " "))
		if msg == "" {
			msg = "turn failed"
		}
		if len(msg) > 120 {
			msg = msg[:117] + "..."
		}
		m.setStatusNotice("Turn failed: " + msg)
	}

	return nil
}

func (m *Model) addPendingApproval(ap ipc.PendingApprovalSummary) {
	for _, existing := range m.pendingApprovals {
		if existing.ApprovalID == ap.ApprovalID {
			return
		}
	}
	m.pendingApprovals = append(m.pendingApprovals, ap)
}

func (m *Model) removePendingApproval(approvalID string) {
	for i, ap := range m.pendingApprovals {
		if ap.ApprovalID == approvalID {
			m.pendingApprovals = append(m.pendingApprovals[:i], m.pendingApprovals[i+1:]...)
			return
		}
	}
}

func (m *Model) removePendingSubagentApprovals(subagentID string) {
	filtered := m.pendingApprovals[:0]
	for _, ap := range m.pendingApprovals {
		if ap.SubagentID != subagentID {
			filtered = append(filtered, ap)
		}
	}
	m.pendingApprovals = filtered
}

func (m *Model) isTurnActive() bool {
	return m.activeTurnID != "" || m.sessionStatus == "running" || m.sessionStatus == "awaiting_approval" || m.stepStatus != ""
}

func (m *Model) resizeLayout() {
	if m.width < 20 {
		m.width = 20
	}
	if m.height < 10 {
		m.height = 10
	}

	headerH := 2
	footerH := 1
	composerH := 5 // 3-line textarea + rounded border
	modalH := 0
	if len(m.pendingApprovals) > 0 {
		modalH = 6
	}
	noticeH := 0
	if m.statusNotice != "" {
		noticeH = 1
	}

	vpHeight := m.height - headerH - footerH - composerH - modalH - noticeH
	if vpHeight < 3 {
		vpHeight = 3
	}

	m.vp.SetWidth(m.width)
	m.vp.SetHeight(vpHeight)

	taWidth := m.width - 4
	if taWidth < 12 {
		taWidth = 12
	}
	m.ta.SetWidth(taWidth)
}

func (m *Model) refreshViewport() {
	content := m.transcript.render(m.theme, m.vp.Width()-1, m.showReasoning)
	m.vp.SetContent(content)
	if m.autoScroll {
		m.vp.GotoBottom()
	}
}

// View renders the Bubble Tea v2 view with AltScreen and CellMotion mouse mode.
func (m Model) View() tea.View {
	sections := []string{
		m.renderHeader(),
		m.vp.View(),
	}
	if len(m.pendingApprovals) > 0 {
		sections = append(sections, m.renderApprovalModal(m.pendingApprovals[0]))
	}
	if m.statusNotice != "" {
		sections = append(sections, m.theme.StatusBar.Width(m.width).Render(" "+m.statusNotice))
	}
	sections = append(sections, m.renderComposer(), m.renderFooter())

	v := tea.NewView(lipgloss.JoinVertical(lipgloss.Left, sections...))
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

func (m Model) renderHeader() string {
	sessBadge := m.theme.BadgeNeutral.Render("ses:" + shortID(m.sessionID))
	wsBadge := m.theme.HeaderMeta.Render("ws:" + m.workspaceBase)
	modelBadge := m.theme.HeaderModel.Render(m.displayModel())

	approvalBadge := m.theme.BadgeNeutral.Render("approval:" + m.approvalMode)
	if m.approvalMode == "auto" {
		approvalBadge = m.theme.BadgeWarn.Render("approval:auto")
	}

	var sandboxBadge string
	switch {
	case m.sandboxDegraded:
		sandboxBadge = m.theme.BadgeDanger.Render("DEGRADED")
	case !m.runnerReady:
		sandboxBadge = m.theme.BadgeWarn.Render("runner:missing")
	case m.landlockABI > 0:
		sandboxBadge = m.theme.BadgeOK.Render(fmt.Sprintf("Landlock ABI %d", m.landlockABI))
	case runtime.GOOS == "linux":
		sandboxBadge = m.theme.BadgeWarn.Render("No Landlock")
	default:
		sandboxBadge = m.theme.BadgeOK.Render("Sandbox Ready")
	}

	var connBadge string
	if m.connStatus != "connected" {
		connBadge = m.theme.BadgeDanger.Render(m.connStatus)
	} else if m.isTurnActive() {
		label := m.sessionStatus
		if m.stepStatus != "" && (m.sessionStatus == "running" || m.sessionStatus == "idle") {
			label = m.stepStatus
		}
		connBadge = m.theme.BadgeWarn.Render(m.sp.View() + " " + label)
	} else {
		connBadge = m.theme.BadgeOK.Render("connected")
	}

	line1 := strings.Join([]string{sessBadge, wsBadge, modelBadge}, "  ")
	line2 := strings.Join([]string{approvalBadge, sandboxBadge, connBadge}, "  ")
	return m.theme.HeaderBar.Width(m.width).Render(line1 + "\n" + line2)
}

func (m Model) renderApprovalModal(ap ipc.PendingApprovalSummary) string {
	var tierBadge string
	if ap.Tier >= 2 {
		tierBadge = m.theme.ApprovalTier2.Render(fmt.Sprintf("TIER %d ELEVATED", ap.Tier))
	} else {
		tierBadge = m.theme.ApprovalTier1.Render(fmt.Sprintf("TIER %d WORKSPACE", ap.Tier))
	}

	toolPart := ""
	if ap.SubagentID != "" {
		role := ap.SubagentRole
		if role == "" {
			role = "agent"
		}
		toolPart += " " + m.theme.BadgeWarn.Render("subagent:"+role)
	}
	if ap.Tool != "" {
		toolPart += " " + m.theme.ToolHeader.Render(ap.Tool)
	}
	header := tierBadge + toolPart + " — " + ap.Summary

	var details []string
	if ap.Command != nil && *ap.Command != "" {
		details = append(details, "Command: "+*ap.Command)
	}
	if len(ap.Paths) > 0 {
		details = append(details, "Paths:   "+strings.Join(ap.Paths, ", "))
	}

	// Tier 2 never permits session-wide allowance.
	keys := m.theme.ApprovalKey.Render("[a]") + " Allow once"
	if ap.Tier < 2 {
		keys += "   " + m.theme.ApprovalKey.Render("[s]") + " Allow for session"
	} else {
		keys += "   " + m.theme.ApprovalMuted.Render("(session grant disabled on Tier 2)")
	}
	keys += "   " + m.theme.ApprovalKey.Render("[d]") + " Deny"

	lines := append([]string{header}, details...)
	lines = append(lines, keys)
	boxWidth := m.width - 2
	if boxWidth < 20 {
		boxWidth = 20
	}
	return m.theme.ApprovalModal.Width(boxWidth).Render(lipgloss.JoinVertical(lipgloss.Left, lines...))
}

func (m Model) renderComposer() string {
	boxWidth := m.width - 2
	if boxWidth < 20 {
		boxWidth = 20
	}
	return m.theme.ComposerBox.Width(boxWidth).Render(m.ta.View())
}

func (m Model) renderFooter() string {
	hint := "Enter: send  Shift+Enter/Ctrl+J: newline  Esc: cancel turn  Ctrl+R: reasoning  Ctrl+D: detach  /help"
	if !m.autoScroll {
		hint = "SCROLL LOCKED (PgDn to bottom)  |  " + hint
	}
	return m.theme.FooterHint.Width(m.width).Render(hint)
}

func (m Model) displayModel() string {
	if m.model != "" && m.providerProfile != "" && m.modelOverride == "" {
		return m.providerProfile + "/" + m.model
	}
	if m.model != "" {
		return m.model
	}
	if m.providerProfile != "" {
		return m.providerProfile
	}
	return "default"
}

func normalizeApprovalMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "auto", "workspace-write":
		return "auto"
	default:
		return "ask"
	}
}

func normalizeModelArg(arg string) string {
	arg = strings.TrimSpace(arg)
	switch strings.ToLower(arg) {
	case "coding", "local-only":
		return "openai_compat:qwen2.5-coder:32b"
	case "fast":
		return "gemini:gemini-3.8-flash"
	case "reasoning":
		return "gemini:gemini-3.8-pro"
	}
	for _, prefix := range []string{"gemini/", "openai/", "openai_compat/"} {
		if strings.HasPrefix(arg, prefix) {
			prov := strings.TrimSuffix(prefix, "/")
			rest := strings.TrimPrefix(arg, prefix)
			return prov + ":" + rest
		}
	}
	return arg
}

func helpText() string {
	return strings.Join([]string{
		"Slash commands:",
		"  /help                  Show this help",
		"  /sessions              List sessions from vaskd",
		"  /models                List configured profiles and local Ollama models",
		"  /mcp [reload|on|off] List MCP servers, reload config, or force MCP schemas",
		"  /agents [cancel <id>]  List background subagents or cancel one",
		"  /schedule [subcmd]     List or manage persistent schedules",
		"  /model <prov>/<model>  Override model or profile for subsequent turns",
		"  /compact [focus]       Summarize older turns to compact context",
		"  /diff                  Show unified diff of session workspace edits",
		"  /rewind [N] [--force]  Revert workspace edits & context back N turns",
		"  /approval <ask|auto>   Set interactive approval policy",
		"  /reasoning             Toggle collapsible reasoning output",
		"  /cancel                Cancel the currently running turn",
		"  /detach | /quit        Detach cleanly (daemon turn keeps running)",
	}, "\n")
}

func formatModelsNotice(res *ipc.ModelsListResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Default: %s/%s", res.DefaultProfile, res.DefaultModel)
	if res.OllamaReachable {
		fmt.Fprintf(&b, "\nOllama (%s): reachable (%d model(s))", res.OllamaBaseURL, len(res.OllamaModels))
		for _, m := range res.OllamaModels {
			fmt.Fprintf(&b, "\n  - %s", m.Name)
		}
	} else {
		fmt.Fprintf(&b, "\nOllama (%s): unreachable (%s)", res.OllamaBaseURL, res.OllamaError)
	}
	if len(res.Profiles) > 0 {
		b.WriteString("\nProfiles:")
		for _, p := range res.Profiles {
			mark := " "
			if p.Default {
				mark = "*"
			}
			fmt.Fprintf(&b, "\n  %s %-11s %-13s %s", mark, p.Name, p.Provider, p.Model)
		}
	}
	return b.String()
}

func formatMCPNotice(servers []ipc.MCPServerInfo, warnings []string, reloaded bool) string {
	var b strings.Builder
	if reloaded {
		b.WriteString("MCP servers reloaded:")
	} else {
		b.WriteString("MCP servers:")
	}
	if len(servers) == 0 {
		b.WriteString("\n  (none configured)")
	} else {
		for _, s := range servers {
			fmt.Fprintf(&b, "\n  %-18s %-15s %-9s trusted=%-5v status=%s (%d tool(s))",
				s.Name, s.Transport, s.Source, s.Trusted, s.Status, len(s.Tools))
			if s.ProtocolVersion != "" {
				fmt.Fprintf(&b, " [%s]", s.ProtocolVersion)
			}
			if s.LastError != "" {
				fmt.Fprintf(&b, "\n    error: %s", s.LastError)
			} else if s.UntrustedReason != "" {
				fmt.Fprintf(&b, "\n    note: %s", s.UntrustedReason)
			}
			for _, t := range s.Tools {
				desc := strings.ReplaceAll(strings.TrimSpace(t.Description), "\n", " ")
				if len(desc) > 70 {
					desc = desc[:67] + "..."
				}
				if desc != "" {
					fmt.Fprintf(&b, "\n    - %s [T%d]: %s", t.Name, t.Tier, desc)
				} else {
					fmt.Fprintf(&b, "\n    - %s [T%d]", t.Name, t.Tier)
				}
			}
		}
	}
	for _, w := range warnings {
		fmt.Fprintf(&b, "\n  warning: %s", w)
	}
	return b.String()
}

func formatDiffNotice(res *ipc.SessionDiffResult) string {
	if strings.TrimSpace(res.Diff) == "" {
		return "No workspace changes recorded for this session."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Workspace diff (%s, %d file(s)):\n%s", res.Source, len(res.Files), strings.TrimRight(res.Diff, "\n"))
	if res.Truncated {
		b.WriteString("\n... (diff truncated)")
	}
	return b.String()
}

func formatSessionsNotice(sessions []ipc.SessionSummary) string {
	if len(sessions) == 0 {
		return "No sessions found."
	}
	var b strings.Builder
	b.WriteString("Sessions:")
	for _, s := range sessions {
		fmt.Fprintf(&b, "\n  %s  %-17s  seq=%-4d  %s",
			shortID(s.SessionID), s.Status, s.LastSeq, s.WorkspaceRoot)
	}
	return b.String()
}

func formatSubagentsNotice(list []ipc.SubagentInfo) string {
	if len(list) == 0 {
		return "No subagents found."
	}
	var b strings.Builder
	b.WriteString("Subagents:")
	for _, sa := range list {
		fmt.Fprintf(&b, "\n  %s  %-8s  %-17s  child=%s  seq=%-4d  %s",
			sa.ID, sa.Role, sa.Status, shortID(sa.ChildSessionID), sa.LastSeq, truncateUTF8Bytes(sa.Goal, 60))
	}
	return b.String()
}

func formatSchedulesNotice(list []ipc.ScheduleInfo) string {
	if len(list) == 0 {
		return "No schedules configured."
	}
	var b strings.Builder
	b.WriteString("Schedules:")
	for _, sc := range list {
		state := "disabled"
		if sc.Enabled {
			state = "enabled"
			if sc.LastStatus != nil && *sc.LastStatus != "" {
				state = *sc.LastStatus
			}
		}
		fmt.Fprintf(&b, "\n  %s  %-16s  %-12s  %-10s  approval=%s  %s",
			sc.ID, sc.Name, sc.CronExpr, state, sc.ApprovalMode, sc.WorkspaceRoot)
	}
	return b.String()
}

// Async tea.Cmd helpers (all socket I/O runs outside Update).

func waitForEventCmd(events <-chan ipc.EventEmittedParams) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-events
		if !ok {
			return StreamClosedMsg{}
		}
		return EventMsg{Event: ev}
	}
}

func submitTurnCmd(b DaemonBackend, sessionID, prompt, modelOverride string, withMCP bool, toolScope string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return TurnSubmittedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		var mo *string
		if modelOverride != "" {
			v := modelOverride
			mo = &v
		}
		res, err := b.TurnSubmit(ctx, ipc.TurnSubmitParams{
			SessionID:     sessionID,
			Prompt:        prompt,
			ModelOverride: mo,
			WithMCP:       withMCP,
			ToolScope:     toolScope,
		})
		return TurnSubmittedMsg{Result: res, Err: err}
	}
}

func cancelTurnCmd(b DaemonBackend, sessionID, turnID string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return TurnCancelledMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.TurnCancel(ctx, ipc.TurnCancelParams{
			SessionID: sessionID,
			TurnID:    turnID,
			Reason:    "cancelled by user (Esc)",
		})
		return TurnCancelledMsg{Result: res, Err: err}
	}
}

func decideApprovalCmd(b DaemonBackend, sessionID, approvalID, decision string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return ApprovalDecidedMsg{ApprovalID: approvalID, Decision: decision, Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		_, err := b.ApprovalDecide(ctx, ipc.ApprovalDecideParams{
			SessionID:  sessionID,
			ApprovalID: approvalID,
			Decision:   decision,
		})
		return ApprovalDecidedMsg{ApprovalID: approvalID, Decision: decision, Err: err}
	}
}

func listSessionsCmd(b DaemonBackend) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return SessionsListedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.SessionList(ctx, ipc.SessionListParams{Limit: 20})
		return SessionsListedMsg{Result: res, Err: err}
	}
}

func listModelsCmd(b DaemonBackend, workspaceRoot string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return ModelsListedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.ModelsList(ctx, ipc.ModelsListParams{WorkspaceRoot: workspaceRoot})
		return ModelsListedMsg{Result: res, Err: err}
	}
}

func listMCPCmd(b DaemonBackend, workspaceRoot string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return MCPListedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := b.MCPList(ctx, ipc.MCPListParams{WorkspaceRoot: workspaceRoot})
		return MCPListedMsg{Result: res, Err: err}
	}
}

func reloadMCPCmd(b DaemonBackend, workspaceRoot string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return MCPReloadedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := b.MCPReload(ctx, ipc.MCPReloadParams{WorkspaceRoot: workspaceRoot})
		return MCPReloadedMsg{Result: res, Err: err}
	}
}

func compactSessionCmd(b DaemonBackend, sessionID, instructions string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return SessionCompactedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		res, err := b.SessionCompact(ctx, ipc.SessionCompactParams{
			SessionID:    sessionID,
			Instructions: instructions,
		})
		return SessionCompactedMsg{Result: res, Err: err}
	}
}

func diffSessionCmd(b DaemonBackend, sessionID string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return SessionDiffMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := b.SessionDiff(ctx, ipc.SessionDiffParams{SessionID: sessionID})
		return SessionDiffMsg{Result: res, Err: err}
	}
}

func rewindSessionCmd(b DaemonBackend, sessionID string, turns int, force bool) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return SessionRewoundMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := b.SessionRewind(ctx, ipc.SessionRewindParams{
			SessionID: sessionID,
			Turns:     turns,
			Force:     force,
		})
		return SessionRewoundMsg{Result: res, Err: err}
	}
}

func detachCmd(b DaemonBackend, sessionID string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return DetachedMsg{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := b.SessionDetach(ctx, sessionID)
		return DetachedMsg{Err: err}
	}
}

func listSubagentsCmd(b DaemonBackend, sessionID string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return SubagentsListedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.SubagentList(ctx, ipc.SubagentListParams{SessionID: sessionID, Limit: 50})
		return SubagentsListedMsg{Result: res, Err: err}
	}
}

func cancelSubagentCmd(b DaemonBackend, subagentID string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return SubagentCancelledMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.SubagentCancel(ctx, ipc.SubagentCancelParams{SubagentID: subagentID, Reason: "cancelled via /agents"})
		return SubagentCancelledMsg{Result: res, Err: err}
	}
}

func listSchedulesCmd(b DaemonBackend) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return SchedulesListedMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.ScheduleList(ctx)
		return SchedulesListedMsg{Result: res, Err: err}
	}
}

func toggleScheduleCmd(b DaemonBackend, id string, enabled bool) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return ScheduleActionMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.ScheduleToggle(ctx, ipc.ScheduleToggleParams{ID: id, Enabled: enabled})
		if err != nil {
			return ScheduleActionMsg{Err: err}
		}
		return ScheduleActionMsg{Notice: fmt.Sprintf("Schedule %s (%s) enabled=%v", res.Schedule.ID, res.Schedule.Name, res.Schedule.Enabled)}
	}
}

func deleteScheduleCmd(b DaemonBackend, id string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return ScheduleActionMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.ScheduleDelete(ctx, id)
		if err != nil {
			return ScheduleActionMsg{Err: err}
		}
		return ScheduleActionMsg{Notice: fmt.Sprintf("Deleted schedule %s", res.ID)}
	}
}

func runScheduleCmd(b DaemonBackend, id string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return ScheduleActionMsg{Err: fmt.Errorf("no daemon backend")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		defer cancel()
		res, err := b.ScheduleRunNow(ctx, id)
		if err != nil {
			return ScheduleActionMsg{Err: err}
		}
		return ScheduleActionMsg{Notice: fmt.Sprintf("Triggered schedule %s -> session %s", res.ScheduleID, res.SessionID)}
	}
}
