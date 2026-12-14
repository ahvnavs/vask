package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/vask-ai/vask/internal/commands"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
)

const rpcTimeout = 10 * time.Second

// Options configures a Bubble Tea v2 interactive vask session Model.
type Options struct {
	Terminal        config.Terminal
	Backend         DaemonBackend
	SessionID       string
	WorkspaceRoot   string
	ConfigDir       string
	ProviderProfile string
	Model           string
	Mode            string // "code", "plan", "architect", or "ask"
	ApprovalMode    string // "ask" or "auto"
	WithMCP         bool
	ToolScope       string
	RunnerReady     bool
	LandlockABI     int
	InitialStatus   string
	InitialLastSeq  int64 // Replay cutoff; events above it are live.
	AfterSeq        int64 // Last acknowledged event before subscription.
	InitialPending  []ipc.PendingApprovalSummary
	InitialNotice   string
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
	WorkspaceFilesLoadedMsg struct {
		Files     []string
		Workspace string
	}
	CustomCommandsLoadedMsg struct {
		Commands  []commands.Command
		Workspace string
	}
	MCPCountLoadedMsg struct {
		Count     int
		Workspace string
	}
	DetachedMsg struct {
		Err error
	}
)

// Model implements tea.Model for the interactive vask TUI.
type Model struct {
	terminal config.Terminal
	pick     picker
	backend  DaemonBackend

	sessionID       string
	workspaceRoot   string
	workspaceBase   string
	configDir       string
	providerProfile string
	model           string
	modelOverride   string
	mode            string
	modeExplicit    bool
	approvalMode    string
	daemonAuto      bool
	withMCP         bool
	toolScope       string
	runnerReady     bool
	landlockABI     int
	sandboxDegraded bool
	degradedCaps    []string
	activeMCPCount  int
	lastLatencyMs   int64

	connStatus    string
	sessionStatus string
	stepStatus    string
	activeTurnID  string
	lastSeq       int64
	replayCutoff  int64

	pendingApprovals []ipc.PendingApprovalSummary
	approvalOffset   int
	toolNamesByCall  map[string]string
	finishedTurns    map[string]bool
	transcript       *transcript

	vp                   viewport.Model
	ta                   textarea.Model
	sp                   spinner.Model
	hasDarkBg            bool
	theme                Theme
	width                int
	height               int
	printedEntries       int
	lastPrintedStart     int
	showReasoning        bool
	showHelpOverlay      bool
	helpOffset           int
	statusNotice         string
	detaching            bool
	clipboardPasteID     uint64
	bracketedPaste       bool
	clipboardNotice      string
	clipboardNoticeUntil time.Time

	sessionsOverlayOpen bool
	sessionsList        []ipc.SessionSummary
	sessionsFilter      string
	sessionsSelected    int
	sessionSwitch       *sessionSwitch

	customCommands []commands.Command
	workspaceFiles []string
	atMatches      []string
	atMatchIdx     int
	atPrefix       string
	acItems        []autocompleteItem
	acIndex        int
	acDismissed    bool
	pastedBlocks   []pastedBlock
}

type autocompleteItem struct {
	Text string
	Desc string
}

type pastedBlock struct {
	token   string
	content string
	lines   int
}

// NewModel constructs the Bubble Tea v2 Model for an attached session.
func NewModel(opts Options) Model {
	hasDark := true
	theme := newTheme(hasDark, opts.Terminal.Accent)

	vp := viewport.New()
	vp.SoftWrap = true
	vp.MouseWheelEnabled = false

	ta := textarea.New()
	ta.Prompt = "› "
	ta.Placeholder = "Describe a task or paste a spec · /help"
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.SetHeight(3)
	ta.KeyMap.InsertNewline.SetKeys("shift+enter", "alt+enter", "ctrl+j")
	ta.SetStyles(composerStyles())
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

	mode, ok := config.NormalizeMode(opts.Mode)
	if !ok {
		mode = config.ModeCode
	}
	cfgDir := strings.TrimSpace(opts.ConfigDir)
	if cfgDir == "" {
		cfgDir = config.DefaultConfigDir()
	}

	m := Model{terminal: opts.Terminal,
		backend:          opts.Backend,
		sessionID:        opts.SessionID,
		workspaceRoot:    opts.WorkspaceRoot,
		workspaceBase:    wsBase,
		configDir:        cfgDir,
		providerProfile:  opts.ProviderProfile,
		model:            opts.Model,
		mode:             mode,
		approvalMode:     approvalMode,
		daemonAuto:       daemonAuto,
		withMCP:          opts.WithMCP,
		toolScope:        opts.ToolScope,
		runnerReady:      opts.RunnerReady,
		landlockABI:      landlockABI,
		connStatus:       "connected",
		sessionStatus:    status,
		lastSeq:          opts.AfterSeq,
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
	}
	if strings.TrimSpace(opts.InitialNotice) != "" {
		m.transcript.appendNotice(strings.TrimSpace(opts.InitialNotice))
	}
	m.resizeLayout()
	m.refreshViewport()
	return m
}

// Init requests terminal background color, focuses the composer, starts the spinner,
// and begins pumping incoming daemon events.
func (m Model) Init() tea.Cmd {
	var cmds []tea.Cmd
	cmds = append(cmds,
		tea.RequestBackgroundColor,
		m.ta.Focus(),
		m.sp.Tick,
		loadCustomCommandsCmd(m.configDir, m.workspaceRoot),
		scanWorkspaceFilesCmd(m.workspaceRoot),
	)
	if m.backend != nil {
		cmds = append(cmds, loadMCPCountCmd(m.backend, m.workspaceRoot))
		if m.backend.Events() != nil {
			cmds = append(cmds, waitForEventCmd(m.backend.Events()))
		}
	}
	return tea.Batch(cmds...)
}

// Update handles Bubble Tea v2 messages without performing blocking I/O.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		m.hasDarkBg = msg.IsDark()
		m.theme = newTheme(m.hasDarkBg, m.terminal.Accent)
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

	case tea.PasteStartMsg:
		m.bracketedPaste = true
		m.clipboardPasteID++
		return m, nil

	case tea.PasteEndMsg:
		m.bracketedPaste = false
		return m, nil

	case loaded:
		if m.pick.id == msg.id && m.pick.title != "" {
			m.pick.rows = msg.rows
			m.pick.status = msg.status
			m.pick.pos = 0
		}
		return m, nil
	case picked:
		if m.pick.id == msg.id && m.pick.title == "Models" {
			m.pick.title = ""
			m.modelOverride = "profile/" + msg.row.profile + "/" + msg.row.model
			m.model = msg.row.profile + "/" + msg.row.model
			m.providerProfile = msg.row.profile
			m.setStatusNotice(terminalText("Selected " + m.model))
		}
		return m, nil
	case tea.PasteMsg:
		if m.pick.title != "" {
			m.pick.query += terminalText(msg.Content)
			m.pick.pos = 0
			return m, nil
		}
		m.clipboardPasteID++
		if m.composerAcceptsPaste() {
			m.handlePaste(msg.Content)
		}
		return m, nil

	case clipboardPasteMsg:
		if msg.id != m.clipboardPasteID || !m.composerAcceptsPaste() {
			return m, nil
		}
		if msg.err != nil {
			m.setStatusNotice("Paste failed: " + msg.err.Error())
		} else {
			m.handlePaste(msg.text)
		}
		return m, nil

	case clipboardCopyMsg:
		if msg.err != nil {
			m.setStatusNotice("Copy failed: " + msg.err.Error())
			return m, nil
		}
		m.clipboardNotice = msg.label
		m.clipboardNoticeUntil = time.Now().Add(2 * time.Second)
		expiry := m.clipboardNoticeUntil
		m.resizeLayout()
		return m, tea.Tick(time.Until(expiry), func(time.Time) tea.Msg {
			return clipboardNoticeExpired(expiry)
		})

	case clipboardNoticeExpired:
		if time.Time(msg).Equal(m.clipboardNoticeUntil) {
			m.clipboardNotice = ""
			m.resizeLayout()
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)

	case EventMsg:
		if sid := msg.Event.SessionID; sid != "" && sid != m.sessionID {
			if m.sessionSwitch != nil && sid == m.sessionSwitch.targetID {
				// The attach response precedes replay on the wire, but its
				// command can reach Update after the first event. Pause the
				// event pump until the new session is installed.
				m.sessionSwitch.first = &msg
				return m, nil
			}
			return m, m.nextEvent()
		}
		cmd := m.handleEvent(msg.Event)
		var print tea.Cmd
		if msg.Event.Type == "turn.completed" || msg.Event.Type == "turn.failed" {
			print = m.flushTranscript()
		}
		m.refreshViewport()
		return m, tea.Sequence(print, tea.Batch(cmd, m.nextEvent()))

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
			m.sessionsOverlayOpen = false
			m.transcript.appendError(0, "Failed to list sessions: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.sessionsList = msg.Result.Sessions
			m.sessionsSelected = 0
			if !m.sessionsOverlayOpen {
				m.transcript.appendNotice(formatSessionsNotice(msg.Result.Sessions))
			}
		}
		m.refreshViewport()
		return m, nil

	case sessionSwitchedMsg:
		if m.sessionSwitch == nil || m.sessionSwitch.targetID != msg.Target.SessionID {
			return m, nil
		}
		first := m.sessionSwitch.first
		m.sessionSwitch = nil
		if m.detaching {
			return m, nil
		}
		if msg.Err != nil {
			m.setStatusNotice("Switch failed: " + terminalText(msg.Err.Error()))
			if first != nil {
				return m, m.nextEvent()
			}
			return m, nil
		}
		oldID := m.sessionID
		print := m.flushTranscript()
		m.installSession(msg.Target, msg.Result)
		cmd := tea.Batch(
			detachPreviousSessionCmd(m.backend, oldID),
			loadCustomCommandsCmd(m.configDir, m.workspaceRoot),
			scanWorkspaceFilesCmd(m.workspaceRoot),
			loadMCPCountCmd(m.backend, m.workspaceRoot),
		)
		if first != nil {
			updated, next := m.Update(*first)
			return updated, tea.Sequence(print, tea.Batch(cmd, next))
		}
		return m, tea.Sequence(print, cmd)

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
			m.activeMCPCount = countConnectedMCP(msg.Result.Servers)
			m.transcript.appendNotice(formatMCPNotice(msg.Result.Servers, msg.Result.Warnings, false))
		}
		m.refreshViewport()
		return m, nil

	case MCPReloadedMsg:
		if msg.Err != nil {
			m.transcript.appendError(0, "Failed to reload MCP servers: "+msg.Err.Error())
		} else if msg.Result != nil {
			m.activeMCPCount = countConnectedMCP(msg.Result.Servers)
			m.transcript.appendNotice(formatMCPNotice(msg.Result.Servers, msg.Result.Warnings, true))
		}
		m.refreshViewport()
		return m, nil

	case MCPCountLoadedMsg:
		if msg.Workspace == m.workspaceRoot {
			m.activeMCPCount = msg.Count
		}
		return m, nil

	case WorkspaceFilesLoadedMsg:
		if msg.Workspace == m.workspaceRoot {
			m.workspaceFiles = msg.Files
		}
		return m, nil

	case CustomCommandsLoadedMsg:
		if msg.Workspace == m.workspaceRoot {
			m.customCommands = msg.Commands
		}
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
			if strings.TrimSpace(msg.Result.Diff) == "" {
				m.transcript.appendNotice("No workspace changes recorded for this session.")
			} else {
				m.transcript.appendDiff(msg.Result.Source, len(msg.Result.Files), msg.Result.Diff, msg.Result.Truncated)
			}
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
		print := m.flushTranscript()
		m.refreshViewport()
		return m, tea.Sequence(print, tea.Quit)
	}

	if len(m.pendingApprovals) == 0 && !m.detaching {
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m Model) nextEvent() tea.Cmd {
	if m.backend == nil || m.backend.Events() == nil {
		return nil
	}
	return waitForEventCmd(m.backend.Events())
}

func (m *Model) installSession(target ipc.SessionSummary, snapshot *ipc.SessionAttachResult) {
	m.sessionID = target.SessionID
	if target.WorkspaceRoot != "" {
		m.workspaceRoot = target.WorkspaceRoot
		m.workspaceBase = filepath.Base(target.WorkspaceRoot)
	}
	m.providerProfile, m.model, m.modelOverride = snapshot.ProviderProfile, snapshot.Model, ""
	m.mode, _ = config.NormalizeMode(snapshot.Mode)
	if m.mode == "" {
		m.mode = config.ModeCode
	}
	m.modeExplicit = false
	m.approvalMode = normalizeApprovalMode(snapshot.ApprovalPolicy)
	m.daemonAuto = m.approvalMode == "auto"
	m.sessionStatus = snapshot.Status
	m.lastSeq, m.replayCutoff = 0, snapshot.LastSeq
	m.pendingApprovals = append([]ipc.PendingApprovalSummary(nil), snapshot.PendingApprovals...)
	m.toolNamesByCall = make(map[string]string)
	m.finishedTurns = make(map[string]bool)
	m.activeTurnID, m.stepStatus = "", ""
	m.lastLatencyMs, m.activeMCPCount = 0, 0
	m.sandboxDegraded, m.degradedCaps = false, nil
	m.transcript = newTranscript()
	m.printedEntries, m.lastPrintedStart = 0, 0
	m.workspaceFiles, m.customCommands = nil, nil
	m.acItems = nil
	m.clearAtCompletion()
	m.ta.Reset()
	m.pastedBlocks = nil
	m.sessionsOverlayOpen = false
	m.setStatusNotice("Switched to session " + shortID(m.sessionID))
	m.refreshViewport()
}

func detachPreviousSessionCmd(backend DaemonBackend, id string) tea.Cmd {
	return func() tea.Msg {
		if backend != nil && id != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = backend.SessionDetach(ctx, id)
		}
		return nil
	}
}

func (m *Model) setStatusNotice(notice string) {
	wasEmpty := m.statusNotice == ""
	isEmpty := notice == ""
	m.statusNotice = notice
	if wasEmpty != isEmpty {
		m.resizeLayout()
	}
}

func (m Model) composerAcceptsPaste() bool {
	return m.pick.title == "" && len(m.pendingApprovals) == 0 && !m.detaching && m.sessionSwitch == nil && !m.showHelpOverlay && !m.sessionsOverlayOpen
}

func (m Model) handleKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	if k != "ctrl+c" && k != "ctrl+d" {
		if m.sessionSwitch != nil || m.detaching {
			return m, nil
		}
		if m.sessionsOverlayOpen {
			return m.handleSessionsOverlayKey(msg)
		}
		if len(m.pendingApprovals) == 0 && !m.showHelpOverlay {
			if m.pick.title != "" {
				return m.pickKey(msg)
			}
			switch k {
			case m.terminal.Key("history"):
				return m.openPicker("History")
			case m.terminal.Key("models"):
				return m.openPicker("Models")
			case m.terminal.Key("sessions"):
				return m.handleSlashCommand("/sessions")
			case m.terminal.Key("reasoning"):
				m.showReasoning = !m.showReasoning
				m.refreshViewport()
				return m, nil
			}
		}
	}
	switch k {
	case "ctrl+c", "ctrl+d":
		if m.detaching {
			return m, tea.Quit
		}
		m.detaching = true
		m.setStatusNotice("Detaching without interrupting active turn...")
		return m, detachCmd(m.backend, m.sessionID)

	case "pgup":
		if m.showHelpOverlay {
			m.helpOffset = max(0, m.helpOffset-m.helpPageSize())
			return m, nil
		}
		if len(m.pendingApprovals) > 0 {
			m.approvalOffset = max(0, min(m.approvalScrollLimit(m.pendingApprovals[0]), m.approvalOffset+(-3)))
			return m, nil
		}
		m.vp.PageUp()
		return m, nil

	case "pgdown":
		if m.showHelpOverlay {
			m.helpOffset = min(max(0, len(m.helpLines())-m.helpPageSize()), m.helpOffset+m.helpPageSize())
			return m, nil
		}
		if len(m.pendingApprovals) > 0 {
			m.approvalOffset = max(0, min(m.approvalScrollLimit(m.pendingApprovals[0]), m.approvalOffset+(3)))
			return m, nil
		}
		m.vp.PageDown()
		return m, nil

	case "esc":
		if m.showHelpOverlay {
			m.showHelpOverlay = false
			m.resizeLayout()
			return m, nil
		}
		if len(m.acItems) > 0 && !m.acDismissed {
			m.acDismissed = true
			m.resizeLayout()
			return m, nil
		}
		if len(m.atMatches) > 0 {
			m.clearAtCompletion()
			m.resizeLayout()
			return m, nil
		}
		if m.isTurnActive() {
			return m, cancelTurnCmd(m.backend, m.sessionID, m.activeTurnID)
		}
		if len(m.pendingApprovals) > 0 {
			ap := m.pendingApprovals[0]
			targetSession := ap.SessionID
			if targetSession == "" {
				targetSession = m.sessionID
			}
			return m, decideApprovalCmd(m.backend, targetSession, ap.ApprovalID, "deny")
		}
		return m, nil
	}

	if m.showHelpOverlay {
		switch k {
		case "q", "enter", "?", "f1":
			m.showHelpOverlay = false
			m.resizeLayout()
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

	if len(m.acItems) > 0 && !m.acDismissed {
		switch k {
		case "tab":
			m.acceptAutocomplete()
			return m, nil
		case "right":
			if m.ta.LineInfo().ColumnOffset >= len([]rune(m.ta.Value())) {
				m.acceptAutocomplete()
				return m, nil
			}
		case "up":
			m.acIndex = (m.acIndex - 1 + len(m.acItems)) % len(m.acItems)
			return m, nil
		case "down":
			m.acIndex = (m.acIndex + 1) % len(m.acItems)
			return m, nil
		}
	}

	switch k {
	case "ctrl+v":
		if m.bracketedPaste || !m.composerAcceptsPaste() {
			return m, nil
		}
		m.clipboardPasteID++
		return m, pasteClipboardCmd(m.clipboardPasteID)

	case "alt+c":
		if m.detaching {
			return m, nil
		}
		return m.copyLatest(false)

	case "tab":
		if m.handleAtTabComplete() {
			m.resizeLayout()
			return m, nil
		}

	case "enter":
		m.clipboardPasteID++
		raw := strings.TrimSpace(m.expandPastedBlocks(m.ta.Value()))
		if raw == "" {
			return m, nil
		}
		m.ta.Reset()
		m.pastedBlocks = nil
		m.clearAtCompletion()
		m.setStatusNotice("")
		m.resizeLayout()
		if strings.HasPrefix(raw, "/") {
			return m.handleSlashCommand(raw)
		}
		m.stepStatus = "submitting..."
		return m, submitTurnCmd(m.backend, m.sessionID, raw, m.modelOverride, m.mode, m.withMCP, m.toolScope)

	case "shift+enter", "alt+enter", "ctrl+j":
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		m.refreshAtSuggestions()
		m.resizeLayout()
		return m, cmd
	}

	if strings.Contains(msg.Text, "\n") || strings.Contains(msg.Text, "\r") {
		m.handlePaste(msg.Text)
		return m, nil
	}

	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	m.acDismissed = false
	m.refreshAutocomplete()
	m.refreshAtSuggestions()
	m.resizeLayout()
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
		m.showHelpOverlay = !m.showHelpOverlay
		m.helpOffset = 0
		if m.showHelpOverlay {
			list, _ := commands.Discover(m.configDir, m.workspaceRoot)
			m.customCommands = list
		}
		m.resizeLayout()
		return m, nil

	case "/mode":
		if arg == "" {
			m.transcript.appendNotice(fmt.Sprintf("Current mode: %s (available: code, plan, architect, ask)", m.mode))
			m.refreshViewport()
			return m, nil
		}
		normMode, ok := config.NormalizeMode(arg)
		if !ok {
			m.transcript.appendNotice("Usage: /mode <code|plan|architect|ask>")
			m.refreshViewport()
			return m, nil
		}
		m.mode = normMode
		m.modeExplicit = true
		if config.IsReadOnlyMode(normMode) {
			m.transcript.appendNotice(fmt.Sprintf("Mode set to %s (strictly read-only: fs_list, fs_read, fs_search, fs_rag_search).", normMode))
		} else {
			m.transcript.appendNotice("Mode set to code (full workspace tools with Tier 0/1/2 approvals).")
		}
		m.refreshViewport()
		return m, nil

	case "/commands":
		list, warnings := commands.Discover(m.configDir, m.workspaceRoot)
		m.customCommands = list
		m.transcript.appendNotice(formatCustomCommandsNotice(list, warnings))
		m.refreshViewport()
		return m, nil

	case "/sessions":
		m.sessionsOverlayOpen = true
		m.sessionsFilter = ""
		m.sessionsSelected = 0
		m.refreshViewport()
		return m, listSessionsCmd(m.backend)

	case "/models":
		return m.openPicker("Models")
	case "/mcp":
		sub := strings.ToLower(strings.TrimSpace(arg))
		switch sub {
		case "", "list":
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
			m.transcript.appendNotice("Usage: /mcp [list|reload|on|off]")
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
			if strings.EqualFold(arg, "ask") && m.daemonAuto {
				m.transcript.appendNotice("This session grants Tier 1 automatically. Create a new session with --approval ask to require confirmation.")
			} else {
				m.approvalMode = strings.ToLower(arg)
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
		m.setStatusNotice("Reasoning blocks " + state + ".")
		m.refreshViewport()
		return m, nil

	case "/copy":
		switch arg {
		case "":
			return m.copyLatest(false)
		case "code":
			return m.copyLatest(true)
		default:
			m.setStatusNotice("Usage: /copy [code]")
			return m, nil
		}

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
		if customCmd, found, warnings := commands.Lookup(m.configDir, m.workspaceRoot, cmdName); found {
			for _, w := range warnings {
				m.transcript.appendWarning(w, nil)
			}
			expanded := customCmd.Expand(arg)
			effectiveMode := m.mode
			if customCmd.Mode != "" {
				// Security invariant: never let any custom command escalate out of a read-only mode
				// (plan/architect/ask) into code mode, and prevent workspace commands from overriding
				// an explicit /mode selection unless narrowing from code into a read-only mode.
				neverEscalate := config.IsReadOnlyMode(m.mode) && !config.IsReadOnlyMode(customCmd.Mode)
				narrowFromCode := !config.IsReadOnlyMode(m.mode) && config.IsReadOnlyMode(customCmd.Mode)
				workspaceOverrideBlocked := customCmd.Source != "user" && m.modeExplicit && !narrowFromCode
				if !neverEscalate && !workspaceOverrideBlocked {
					effectiveMode = customCmd.Mode
				}
			}
			m.transcript.appendNotice(fmt.Sprintf("Running /%s (%s, mode=%s)", customCmd.Name, customCmd.Source, effectiveMode))
			m.refreshViewport()
			m.stepStatus = "submitting..."
			return m, submitTurnCmd(m.backend, m.sessionID, expanded, m.modelOverride, effectiveMode, m.withMCP, m.toolScope)
		}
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

	wasActive := m.isTurnActive()
	defer func() {
		if m.isTurnActive() != wasActive {
			m.resizeLayout()
		}
	}()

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
			if m.approvalMode == "auto" && p.Tier < 2 && ev.Seq > m.replayCutoff {
				return decideApprovalCmd(m.backend, targetSession, p.ApprovalID, "allow_session")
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
		var p struct {
			DurationMs int64 `json:"durationMs"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.DurationMs > 0 {
			m.lastLatencyMs = p.DurationMs
		}
		m.activeTurnID = ""
		m.sessionStatus = "idle"
		m.stepStatus = ""
		return scanWorkspaceFilesCmd(m.workspaceRoot)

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
		m.setStatusNotice("Turn failed: " + terminalText(msg))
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
			m.approvalOffset = 0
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

func (m *Model) desiredComposerTAHeight() int {
	lines := m.ta.LineCount()
	if lines < 3 {
		return 3
	}
	if lines > 6 {
		return 6
	}
	return lines
}

func (m *Model) composerMetaLine() string {
	val := m.ta.Value()
	var parts []string
	if m.isTurnActive() {
		label := m.stepStatus
		if label == "" {
			label = m.sessionStatus
		}
		parts = append(parts, m.sp.View()+" "+label)
	}
	activeBlocks := 0
	pastedLines := 0
	for _, b := range m.pastedBlocks {
		if strings.Contains(val, b.token) {
			activeBlocks++
			pastedLines += b.lines
		}
	}
	taLines := m.ta.LineCount()
	if activeBlocks > 0 {
		parts = append(parts, fmt.Sprintf("Pasted %d block(s) · %d lines · Enter to send", activeBlocks, pastedLines))
	} else if taLines > 1 {
		parts = append(parts, fmt.Sprintf("%d lines · Enter to send · Shift+Enter/Alt+Enter for newline", taLines))
	}
	return strings.Join(parts, "  ·  ")
}

func (m *Model) resizeLayout() {
	if m.width < 20 {
		m.width = 20
	}
	if m.height < 10 {
		m.height = 10
	}

	m.ta.SetWidth(m.width - m.theme.ComposerBox.GetHorizontalFrameSize())
	m.ta.SetHeight(min(m.desiredComposerTAHeight(), max(1, m.height/5)))
	vpHeight := m.height - m.chromeHeight()
	if !m.showHelpOverlay && !m.sessionsOverlayOpen && len(m.pendingApprovals) == 0 {
		if len(m.acItems) > 0 && !m.acDismissed {
			vpHeight -= lipgloss.Height(m.renderAutocompletePopup())
		} else if len(m.atMatches) > 0 {
			vpHeight -= lipgloss.Height(m.renderCompletionBar())
		}
	}
	m.vp.SetWidth(m.width)
	m.vp.SetHeight(min(max(0, vpHeight), max(1, m.vp.TotalLineCount())))

}

func (m *Model) flushTranscript() tea.Cmd {
	end := len(m.transcript.entries)
	if end == m.printedEntries {
		return nil
	}
	block := m.transcript.renderFrom(m.theme, m.width-1, m.showReasoning, m.printedEntries)
	m.lastPrintedStart, m.printedEntries = m.printedEntries, end
	if block == "" {
		return nil
	}
	return tea.Println(block + "\n")
}

func (m *Model) refreshViewport() {
	atBottom := m.vp.AtBottom()
	content := m.transcript.renderFrom(m.theme, m.width-1, m.showReasoning, m.printedEntries)
	if content == "" && m.showReasoning && m.printedEntries > 0 {
		content = m.transcript.latestReasoning(m.theme, min(m.width-1, 110), m.lastPrintedStart, m.printedEntries)
	}
	m.vp.SetContent(content)
	m.resizeLayout()
	if atBottom {
		m.vp.GotoBottom()
	}
}

func (m Model) renderStatus() string {
	parts := []string{}
	if m.statusNotice != "" {
		parts = append(parts, m.theme.StatusBar.Render(m.statusNotice))
	}
	if m.clipboardNotice != "" {
		parts = append(parts, m.theme.BadgeOK.Render(m.clipboardNotice))
	}
	return ansi.Truncate(strings.Join(parts, "  "), m.width, "…")
}

// View keeps the live turn and composer inline below completed scrollback.
func (m Model) View() tea.View {
	var sections []string
	sections = append(sections, m.renderHeader())
	switch {
	case m.pick.title != "" && len(m.pendingApprovals) == 0:
		sections = append(sections, m.pickerView())
	case m.sessionsOverlayOpen:
		sections = append(sections, m.renderSessionsOverlay())
	case m.showHelpOverlay:
		sections = append(sections, m.renderHelpOverlay())
	case len(m.pendingApprovals) > 0:
		sections = append(sections, m.renderApprovalModal(m.pendingApprovals[0]))
	default:
		if m.vp.TotalLineCount() > 0 && m.vp.Height() > 0 {
			sections = append(sections, m.vp.View())
		}
		if len(m.acItems) > 0 && !m.acDismissed {
			sections = append(sections, m.renderAutocompletePopup())
		} else if len(m.atMatches) > 0 {
			sections = append(sections, m.renderCompletionBar())
		}
	}
	if m.statusNotice != "" || m.clipboardNotice != "" {
		sections = append(sections, m.renderStatus())
	}
	sections = append(sections, m.renderComposer(), m.renderFooter())

	v := tea.NewView(lipgloss.JoinVertical(lipgloss.Left, sections...))
	v.WindowTitle = "vask — " + m.workspaceBase
	return v
}

func (m Model) renderHeader() string {
	sessBadge := m.theme.BadgeNeutral.Render("ses:" + shortID(m.sessionID))
	wsBadge := m.theme.HeaderMeta.Render("ws:" + m.workspaceBase)

	var modeBadge string
	if config.IsReadOnlyMode(m.mode) {
		modeBadge = m.theme.ModeReadOnly.Render("mode:" + m.mode + " (ro)")
	} else {
		modeBadge = m.theme.ModeCode.Render("mode:" + m.mode)
	}

	modelText := m.displayModel()
	if m.lastLatencyMs > 0 {
		modelText += fmt.Sprintf(" · %dms", m.lastLatencyMs)
	}
	modelBadge := m.theme.HeaderModel.Render(modelText)

	approvalBadge := m.theme.BadgeNeutral.Render("approval:" + m.approvalMode)
	if m.approvalMode == "auto" {
		approvalBadge = m.theme.BadgeWarn.Render("( auto )")
	}

	var sandboxLabel string
	dot := m.theme.SandboxDot.Render("●")
	switch {
	case m.sandboxDegraded:
		sandboxLabel = "sandbox degraded"
	case !m.runnerReady:
		sandboxLabel = "runner missing"
	case m.landlockABI > 0:
		sandboxLabel = "landlock"
	case runtime.GOOS == "linux":
		sandboxLabel = "landlock unavailable"
		dot = m.theme.BadgeWarn.Render("○")
	default:
		sandboxLabel = "sandbox ready"
	}
	if !m.runnerReady || m.sandboxDegraded {
		dot = m.theme.BadgeWarn.Render("○")
	} else if m.isTurnActive() && (m.landlockABI > 0 || runtime.GOOS != "linux") {
		dot = m.theme.SandboxDot.Render(m.sp.View())
	}
	sandboxBadge := "( " + dot + " " + m.theme.HeaderMeta.Render(sandboxLabel) + " )"

	mcpStyle := m.theme.BadgeNeutral
	if m.activeMCPCount > 0 {
		mcpStyle = m.theme.SandboxDot
	}
	mcpBadge := mcpStyle.Render(fmt.Sprintf("mcp:%d", m.activeMCPCount))

	var connBadge string
	if m.connStatus != "connected" {
		connBadge = m.theme.BadgeDanger.Render(m.connStatus)
	} else {
		connBadge = m.theme.HeaderMeta.Render("connected")
	}

	width := m.width - m.theme.HeaderBar.GetHorizontalFrameSize()
	if m.width < 72 {
		tail := "  " + modeBadge + "  " + mcpBadge
		if room := width - ansi.StringWidth(sandboxBadge) - ansi.StringWidth(tail) - 2; room >= 4 {
			return m.theme.HeaderBar.Render(sandboxBadge + "  " + ansi.Truncate(modelBadge, room, "…") + tail)
		}
		room := max(1, width-ansi.StringWidth(tail)-6)
		return m.theme.HeaderBar.Render(ansi.Truncate(sandboxBadge, room, "…") + "  " + ansi.Truncate(modelBadge, 4, "…") + tail)
	}
	// Keep operator state visible when the workspace name or model is long.
	status := strings.Join([]string{sandboxBadge, modeBadge, mcpBadge, connBadge, approvalBadge}, "  ")
	modelRoom := max(1, width-ansi.StringWidth(status)-2)
	line1 := ansi.Truncate(status, width, "…")
	if modelRoom > 1 {
		line1 += "  " + ansi.Truncate(modelBadge, modelRoom, "…")
	}
	line2 := ansi.Truncate(sessBadge+"  "+wsBadge, width, "…")
	return m.theme.HeaderBar.Render(line1 + "\n" + line2)
}

func (m Model) chromeHeight() int {
	height := lipgloss.Height(m.renderHeader()) + lipgloss.Height(m.renderComposer()) + lipgloss.Height(m.renderFooter())
	if m.statusNotice != "" || m.clipboardNotice != "" {
		height += lipgloss.Height(m.renderStatus())
	}
	return height
}

func (m Model) modalWidth(limit int) int {
	return min(m.width-2, limit)
}

func (m Model) modalHeight() int {
	return min(max(6, m.height-6), max(4, m.height-m.chromeHeight()))
}

func renderPanel(style lipgloss.Style, width int, content string) string {
	inner := max(1, width-style.GetHorizontalFrameSize())
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, inner, "…")
	}
	return style.Width(width).Render(strings.Join(lines, "\n"))
}

func (m Model) approvalContent(ap ipc.PendingApprovalSummary) (lines, keys []string) {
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
	header := tierBadge + toolPart + " — " + terminalText(ap.Summary)

	var details []string
	if ap.Command != nil && *ap.Command != "" {
		details = append(details, "Command: "+terminalText(*ap.Command))
	}
	if len(ap.Paths) > 0 {
		details = append(details, "Paths:   "+terminalText(strings.Join(ap.Paths, ", ")))
	}

	// Tier 2 never permits session-wide allowance.
	actions := m.theme.ApprovalKey.Render("[a]") + " Allow once"
	if ap.Tier < 2 {
		actions += "   " + m.theme.ApprovalKey.Render("[s]") + " Allow for session"
	}
	actions += "   " + m.theme.ApprovalKey.Render("[d]") + " Deny"
	if ap.Tier >= 2 {
		actions += "\n" + m.theme.ApprovalMuted.Render("session grant disabled on Tier 2")
	}

	width := m.modalWidth(96) - m.theme.ApprovalModal.GetHorizontalFrameSize()
	content := strings.Join(append([]string{header}, details...), "\n")
	return strings.Split(ansi.Wrap(content, width, ""), "\n"), strings.Split(ansi.Wrap(actions, width, ""), "\n")
}

func (m Model) approvalScrollLimit(ap ipc.PendingApprovalSummary) int {
	lines, keys := m.approvalContent(ap)
	return max(0, len(lines)-m.approvalPageSize(len(keys)))
}

func (m Model) approvalPageSize(keyRows int) int {
	return max(1, m.modalHeight()-m.theme.ApprovalModal.GetVerticalFrameSize()-keyRows-1)
}

func (m Model) renderApprovalModal(ap ipc.PendingApprovalSummary) string {
	lines, keys := m.approvalContent(ap)
	page := m.approvalPageSize(len(keys))
	start := min(m.approvalOffset, max(0, len(lines)-page))
	end := min(start+page, len(lines))
	content := strings.Join(lines[start:end], "\n")
	if len(lines) > page {
		content += "\n" + m.theme.HeaderMeta.Render(fmt.Sprintf("Details %d–%d/%d · PgUp/PgDn", start+1, end, len(lines)))
	}
	return renderPanel(m.theme.ApprovalModal, m.modalWidth(96), content+"\n"+strings.Join(keys, "\n"))
}

func (m Model) renderComposer() string {
	body := m.ta.View()
	if meta := m.composerMetaLine(); meta != "" {
		body = m.theme.SystemNotice.Render(meta) + "\n" + body
	}
	return renderPanel(m.theme.ComposerBox, m.width, body)
}

func (m *Model) handlePaste(raw string) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	if norm == "" {
		return
	}
	lines := strings.Count(norm, "\n") + 1
	runes := utf8.RuneCountInString(norm)
	if lines >= 6 || runes >= 400 {
		idx := len(m.pastedBlocks) + 1
		tok := fmt.Sprintf("[Pasted #%d · %d lines · %s]", idx, lines, formatByteCount(len(norm)))
		m.pastedBlocks = append(m.pastedBlocks, pastedBlock{
			token:   tok,
			content: norm,
			lines:   lines,
		})
		m.ta.InsertString(tok)
	} else {
		m.ta.InsertString(norm)
	}
	m.acDismissed = false
	m.refreshAutocomplete()
	m.refreshAtSuggestions()
	m.resizeLayout()
}

func (m *Model) expandPastedBlocks(val string) string {
	if len(m.pastedBlocks) == 0 {
		return val
	}
	expanded := val
	for _, b := range m.pastedBlocks {
		expanded = strings.ReplaceAll(expanded, b.token, b.content)
	}
	return expanded
}

func formatByteCount(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KiB", float64(n)/1024.0)
}

func (m Model) renderFooter() string {
	key := m.theme.ApprovalKey.Render
	hint := key("Enter") + " send · " + key("Ctrl+V") + " paste · " +
		key("Alt+C") + " copy · " + key("Esc") + " cancel · " + key("/help")
	if m.showHelpOverlay {
		hint = key("PgUp/PgDn") + " scroll · " + key("Esc") + " closes help"
	}
	return m.theme.FooterHint.Render(ansi.Truncate(hint, m.width-m.theme.FooterHint.GetHorizontalFrameSize(), "…"))
}

func (m Model) helpLines() []string {
	var b strings.Builder
	b.WriteString(helpText())
	if len(m.customCommands) > 0 {
		b.WriteString("\n\nCustom Commands (~/.config/vask/commands & .vask/commands):\n")
		maxShow := len(m.customCommands)
		if maxShow > 10 {
			maxShow = 10
		}
		for i := 0; i < maxShow; i++ {
			c := m.customCommands[i]
			fmt.Fprintf(&b, "  /%-18s [%s] %s\n", c.Name, c.Source, c.Description)
		}
	}
	b.WriteString("\nKeybindings:\n")
	b.WriteString("  Tab            Complete @file / @dir/ context mention in composer\n")
	b.WriteString("  Enter          Submit prompt or slash command\n")
	b.WriteString("  Shift/Alt+Ent  Insert newline without submitting (also Ctrl+J)\n")
	b.WriteString("  " + m.terminal.Key("history") + "         Search prompts\n  " + m.terminal.Key("reasoning") + "         Toggle reasoning\n")
	fmt.Fprintf(&b, "  %-14s Choose model\n  %-14s Switch sessions\n", m.terminal.Key("models"), m.terminal.Key("sessions"))
	b.WriteString("  Ctrl+V         Paste from the system clipboard\n")
	b.WriteString("  Alt+C          Copy the latest assistant response\n")
	b.WriteString("  Esc            Cancel active turn (or close overlay)\n")
	b.WriteString("  Ctrl+D         Detach cleanly without stopping active daemon turn\n")

	return strings.Split(ansi.Wrap(terminalText(strings.TrimRight(b.String(), "\n")), m.modalWidth(96)-m.theme.HelpModal.GetHorizontalFrameSize(), ""), "\n")
}

func (m Model) helpPageSize() int {
	return max(1, m.modalHeight()-m.theme.HelpModal.GetVerticalFrameSize()-2)
}

func (m Model) renderHelpOverlay() string {
	lines := m.helpLines()
	page := m.helpPageSize()
	start := min(m.helpOffset, max(0, len(lines)-page))
	title := m.theme.SectionTitle.Render("vask Interactive Reference")
	content := title + "\n\n" + strings.Join(lines[start:min(start+page, len(lines))], "\n")
	return renderPanel(m.theme.HelpModal, m.modalWidth(96), content)
}

func (m Model) renderCompletionBar() string {
	if len(m.atMatches) == 0 {
		return ""
	}
	var parts []string
	maxShow := len(m.atMatches)
	if maxShow > 6 {
		maxShow = 6
	}
	for i := 0; i < maxShow; i++ {
		tok := "@" + m.atMatches[i]
		if i == m.atMatchIdx {
			parts = append(parts, m.theme.CompletionMatch.Render(tok))
		} else {
			parts = append(parts, tok)
		}
	}
	line := m.theme.SectionTitle.Render("@file (Tab)") + "  " + strings.Join(parts, "  ")
	if len(m.atMatches) > maxShow {
		line += fmt.Sprintf("  (+%d more)", len(m.atMatches)-maxShow)
	}
	return renderPanel(m.theme.CompletionBar, m.modalWidth(96), line)
}

func (m *Model) clearAtCompletion() {
	m.atMatches = nil
	m.atMatchIdx = 0
	m.atPrefix = ""
}

func extractTrailingAtPrefix(val string) (startIdx int, prefix string, ok bool) {
	if val == "" {
		return 0, "", false
	}
	idx := len(val)
	for idx > 0 {
		c := val[idx-1]
		if c == '@' {
			if idx-1 == 0 || val[idx-2] <= ' ' || strings.ContainsRune("([\"',:", rune(val[idx-2])) {
				return idx - 1, val[idx:], true
			}
			return 0, "", false
		}
		if c <= ' ' {
			return 0, "", false
		}
		idx--
	}
	return 0, "", false
}

func (m *Model) refreshAtSuggestions() {
	val := m.ta.Value()
	_, prefix, ok := extractTrailingAtPrefix(val)
	if !ok || len(m.workspaceFiles) == 0 {
		m.clearAtCompletion()
		return
	}
	if prefix == m.atPrefix && len(m.atMatches) > 0 {
		return
	}
	lowerPrefix := strings.ToLower(prefix)
	var starts []string
	var contains []string
	for _, f := range m.workspaceFiles {
		lf := strings.ToLower(f)
		if lowerPrefix == "" || strings.HasPrefix(lf, lowerPrefix) {
			starts = append(starts, f)
		} else if strings.Contains(lf, lowerPrefix) {
			contains = append(contains, f)
		}
	}
	matches := append(starts, contains...)
	if len(matches) > 25 {
		matches = matches[:25]
	}
	m.atPrefix = prefix
	m.atMatches = matches
	m.atMatchIdx = 0
}

func formatMention(path string) string {
	if strings.ContainsAny(path, ",;)]}\"'`<>") || strings.IndexFunc(path, unicode.IsSpace) >= 0 ||
		strings.HasSuffix(path, "!") || strings.HasSuffix(path, "?") || strings.HasSuffix(path, ".") || strings.HasSuffix(path, ":") {
		return "@" + strconv.Quote(path)
	}
	return "@" + path
}

func (m *Model) handleAtTabComplete() bool {
	val := m.ta.Value()
	atIdx, _, ok := extractTrailingAtPrefix(val)
	if !ok {
		previous := formatMention(m.atPrefix)
		if len(m.atMatches) == 0 || !strings.HasSuffix(val, previous) {
			return false
		}
		atIdx = len(val) - len(previous)
	}
	if len(m.atMatches) == 0 {
		m.refreshAtSuggestions()
	}
	if len(m.atMatches) == 0 {
		return false
	}
	chosen := m.atMatches[m.atMatchIdx%len(m.atMatches)]
	m.atMatchIdx = (m.atMatchIdx + 1) % len(m.atMatches)
	nextVal := val[:atIdx] + formatMention(chosen)
	m.ta.SetValue(nextVal)
	m.ta.MoveToEnd()
	m.atPrefix = chosen
	return true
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
		"  /help                  Show or hide keyboard shortcuts and commands",
		"  /mode [mode]           Show or switch mode (code|plan|architect|ask)",
		"  /commands              List custom slash commands (~/.config/vask/commands/)",
		"  /sessions              List sessions from vaskd",
		"  /models                Choose a local or cloud model",
		"  /mcp [reload|on|off] List MCP servers, reload config, or force MCP schemas",
		"  /agents [cancel <id>]  List background subagents or cancel one",
		"  /schedule [subcmd]     List or manage persistent schedules",
		"  /model <prov>/<model>  Override model or profile for subsequent turns",
		"  /compact [focus]       Summarize older turns to compact context",
		"  /diff                  Show unified diff of session workspace edits",
		"  /copy [code]           Copy the latest response or its last fenced block",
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
	if len(res.LocalEngines) > 0 {
		b.WriteString("\nLocal Engines:")
		for _, eng := range res.LocalEngines {
			if eng.Reachable {
				modelsDesc := "0 listed"
				if len(eng.Models) > 0 {
					modelsDesc = strings.Join(eng.Models, ", ")
					if len(modelsDesc) > 80 {
						modelsDesc = fmt.Sprintf("%d model(s): %s...", len(eng.Models), modelsDesc[:77])
					}
				}
				fmt.Fprintf(&b, "\n  - %-10s (%s): reachable [%s]", eng.Name, eng.BaseURL, modelsDesc)
			} else {
				fmt.Fprintf(&b, "\n  - %-10s (%s): unreachable", eng.Name, eng.BaseURL)
			}
		}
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

func submitTurnCmd(b DaemonBackend, sessionID, prompt, modelOverride, mode string, withMCP bool, toolScope string) tea.Cmd {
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
			Mode:          mode,
			WithMCP:       withMCP,
			ToolScope:     toolScope,
		})
		return TurnSubmittedMsg{Result: res, Err: err}
	}
}

func countConnectedMCP(servers []ipc.MCPServerInfo) int {
	n := 0
	for _, s := range servers {
		if s.Status == "connected" {
			n++
		}
	}
	return n
}

func formatCustomCommandsNotice(list []commands.Command, warnings []string) string {
	var b strings.Builder
	if len(list) == 0 {
		b.WriteString("No custom commands found in ~/.config/vask/commands/ or .vask/commands/.")
	} else {
		b.WriteString("Custom commands (invoke as /<name> [args]):")
		for _, c := range list {
			modeNote := ""
			if c.Mode != "" {
				modeNote = " mode=" + c.Mode
			}
			fmt.Fprintf(&b, "\n  /%-16s [%s%s] %s", c.Name, c.Source, modeNote, c.Description)
		}
	}
	for _, w := range warnings {
		fmt.Fprintf(&b, "\n  warning: %s", w)
	}
	return b.String()
}

func loadMCPCountCmd(b DaemonBackend, workspaceRoot string) tea.Cmd {
	return func() tea.Msg {
		if b == nil {
			return MCPCountLoadedMsg{Workspace: workspaceRoot, Count: 0}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := b.MCPList(ctx, ipc.MCPListParams{WorkspaceRoot: workspaceRoot})
		if err != nil || res == nil {
			return MCPCountLoadedMsg{Workspace: workspaceRoot, Count: 0}
		}
		return MCPCountLoadedMsg{Workspace: workspaceRoot, Count: countConnectedMCP(res.Servers)}
	}
}

func loadCustomCommandsCmd(configDir, workspaceRoot string) tea.Cmd {
	return func() tea.Msg {
		list, _ := commands.Discover(configDir, workspaceRoot)
		return CustomCommandsLoadedMsg{Workspace: workspaceRoot, Commands: list}
	}
}

func scanWorkspaceFilesCmd(workspaceRoot string) tea.Cmd {
	return func() tea.Msg {
		if strings.TrimSpace(workspaceRoot) == "" {
			return WorkspaceFilesLoadedMsg{Workspace: workspaceRoot}
		}
		absRoot, err := filepath.Abs(workspaceRoot)
		if err != nil {
			return WorkspaceFilesLoadedMsg{Workspace: workspaceRoot}
		}
		var files []string
		const maxFiles = 400
		_ = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			rel, rerr := filepath.Rel(absRoot, p)
			if rerr != nil || rel == "." {
				return nil
			}
			slash := filepath.ToSlash(rel)
			name := d.Name()
			if d.IsDir() {
				switch name {
				case ".git", "node_modules", "target", "vendor", ".venv", "__pycache__", "dist", ".next":
					return filepath.SkipDir
				}
				if strings.Count(slash, "/") >= 4 {
					return filepath.SkipDir
				}
				files = append(files, slash+"/")
			} else {
				files = append(files, slash)
			}
			if len(files) >= maxFiles {
				return fs.SkipAll
			}
			return nil
		})
		sort.Strings(files)
		return WorkspaceFilesLoadedMsg{Workspace: workspaceRoot, Files: files}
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
