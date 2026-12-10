package tui

import (
	"charm.land/bubbles/v2/textarea"
	"charm.land/lipgloss/v2"
	"github.com/vask-ai/vask/internal/theme"
)

// Theme holds the Lip Gloss v2 styles for the terminal interface.
type Theme struct {
	IsDark bool

	HeaderBar       lipgloss.Style
	HeaderMeta      lipgloss.Style
	HeaderModel     lipgloss.Style
	SandboxDot      lipgloss.Style
	BadgeOK         lipgloss.Style
	BadgeWarn       lipgloss.Style
	BadgeDanger     lipgloss.Style
	BadgeNeutral    lipgloss.Style
	ModeCode        lipgloss.Style
	ModeReadOnly    lipgloss.Style
	UserLabel       lipgloss.Style
	UserText        lipgloss.Style
	AssistantLabel  lipgloss.Style
	AssistantText   lipgloss.Style
	ReasoningHeader lipgloss.Style
	ReasoningText   lipgloss.Style
	ToolCard        lipgloss.Style
	ToolHeader      lipgloss.Style
	ToolOutput      lipgloss.Style
	ToolStatusOK    lipgloss.Style
	ToolStatusErr   lipgloss.Style
	ToolStatusRun   lipgloss.Style
	UsageText       lipgloss.Style
	WarningBanner   lipgloss.Style
	ErrorText       lipgloss.Style
	SystemNotice    lipgloss.Style
	ApprovalModal   lipgloss.Style
	ApprovalTier1   lipgloss.Style
	ApprovalTier2   lipgloss.Style
	ApprovalKey     lipgloss.Style
	ApprovalMuted   lipgloss.Style
	ComposerBox     lipgloss.Style
	StatusBar       lipgloss.Style
	FooterHint      lipgloss.Style
	DiffHeader      lipgloss.Style
	DiffHunk        lipgloss.Style
	DiffAdd         lipgloss.Style
	DiffDel         lipgloss.Style
	DiffContext     lipgloss.Style
	HelpModal       lipgloss.Style
	CompletionBar   lipgloss.Style
	CompletionMatch lipgloss.Style
}

func newTheme(isDark bool) Theme {
	fg := lipgloss.Color(theme.ArchStone)
	silver := lipgloss.Color(theme.ArchSilver)
	muted := lipgloss.Color(theme.ArchAsh)
	canvas := lipgloss.Color(theme.MidnightGarnet)
	wine := lipgloss.Color(theme.DeepWine)
	border := lipgloss.Color(theme.ArchSlate)
	accent := lipgloss.Color(theme.VividMagenta)

	return Theme{
		IsDark: isDark,
		HeaderBar: lipgloss.NewStyle().
			Foreground(fg).
			Padding(0, 1),
		HeaderMeta: lipgloss.NewStyle().
			Foreground(muted),
		HeaderModel: lipgloss.NewStyle().
			Foreground(fg).
			Bold(true),
		SandboxDot: lipgloss.NewStyle().Foreground(accent),
		BadgeOK: lipgloss.NewStyle().
			Foreground(fg).Background(wine).Padding(0, 1),
		BadgeWarn: lipgloss.NewStyle().
			Foreground(silver).Bold(true),
		BadgeDanger: lipgloss.NewStyle().
			Foreground(accent).Bold(true),
		BadgeNeutral: lipgloss.NewStyle().Foreground(muted),
		ModeCode: lipgloss.NewStyle().
			Foreground(fg).Bold(true),
		ModeReadOnly: lipgloss.NewStyle().Foreground(muted),
		UserLabel: lipgloss.NewStyle().
			Foreground(fg).
			Bold(true),
		UserText: lipgloss.NewStyle().
			Foreground(silver),
		AssistantLabel: lipgloss.NewStyle().
			Foreground(fg).
			Bold(true),
		AssistantText: lipgloss.NewStyle().
			Foreground(silver),
		ReasoningHeader: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ReasoningText: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ToolCard: lipgloss.NewStyle().PaddingLeft(2),
		ToolHeader: lipgloss.NewStyle().
			Foreground(fg).
			Bold(true),
		ToolOutput: lipgloss.NewStyle().
			Foreground(muted),
		ToolStatusOK: lipgloss.NewStyle().
			Foreground(silver).
			Bold(true),
		ToolStatusErr: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		ToolStatusRun: lipgloss.NewStyle().
			Foreground(silver).
			Bold(true),
		UsageText: lipgloss.NewStyle().
			Foreground(muted),
		WarningBanner: lipgloss.NewStyle().Foreground(muted),
		ErrorText: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		SystemNotice: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ApprovalModal: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(accent).
			Background(canvas).
			Foreground(fg).
			Padding(0, 1),
		ApprovalTier1: lipgloss.NewStyle().
			Foreground(silver).
			Background(canvas).
			Bold(true).
			Padding(0, 1),
		ApprovalTier2: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true).
			Padding(0, 1),
		ApprovalKey: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		ApprovalMuted: lipgloss.NewStyle().
			Foreground(muted),
		ComposerBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			BorderBackground(canvas).
			Padding(0, 1),
		StatusBar: lipgloss.NewStyle().
			Foreground(silver),
		FooterHint: lipgloss.NewStyle().
			Foreground(muted).
			Padding(0, 1),
		DiffHeader: lipgloss.NewStyle().
			Foreground(fg).
			Bold(true),
		DiffHunk: lipgloss.NewStyle().
			Foreground(muted).
			Bold(true),
		DiffAdd: lipgloss.NewStyle().
			Foreground(silver),
		DiffDel: lipgloss.NewStyle().
			Foreground(accent),
		DiffContext: lipgloss.NewStyle().
			Foreground(muted),
		HelpModal: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Background(canvas).
			Foreground(silver).
			Padding(1, 2),
		CompletionBar: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder(), true, false, false, false).
			BorderForeground(border).
			Foreground(muted).
			Background(canvas).
			Padding(0, 1),
		CompletionMatch: lipgloss.NewStyle().
			Foreground(accent).Bold(true),
	}
}

func composerStyles() textarea.Styles {
	silver := lipgloss.NewStyle().Foreground(lipgloss.Color(theme.ArchSilver))
	muted := lipgloss.NewStyle().Foreground(lipgloss.Color(theme.ArchAsh))
	style := textarea.StyleState{
		Base: silver, Text: silver, CursorLine: silver, Placeholder: muted, Prompt: muted,
		Selection: lipgloss.NewStyle().
			Foreground(lipgloss.Color(theme.ArchStone)).
			Background(lipgloss.Color(theme.VividMagenta)),
	}
	return textarea.Styles{
		Focused: style,
		Blurred: style,
		Cursor:  textarea.CursorStyle{Color: lipgloss.Color(theme.VividMagenta), Blink: true},
	}
}
