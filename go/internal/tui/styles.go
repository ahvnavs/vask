package tui

import (
	"charm.land/lipgloss/v2"
	"github.com/vask-ai/vask/internal/theme"
)

// Theme holds the Lip Gloss v2 styles for the terminal interface.
type Theme struct {
	IsDark bool

	HeaderBar       lipgloss.Style
	HeaderMeta      lipgloss.Style
	HeaderModel     lipgloss.Style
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
	surface := lipgloss.Color(theme.DeepWine)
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
			Foreground(accent).
			Bold(true),
		BadgeOK: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, true).
			BorderForeground(accent).
			BorderBackground(surface).
			Foreground(fg).
			Background(surface).
			Bold(true).
			Padding(0, 1),
		BadgeWarn: lipgloss.NewStyle().
			Foreground(fg).
			Background(surface).
			Bold(true).
			Padding(0, 1),
		BadgeDanger: lipgloss.NewStyle().
			Foreground(fg).
			Background(accent).
			Bold(true).
			Padding(0, 1),
		BadgeNeutral: lipgloss.NewStyle().
			Foreground(fg).
			Background(surface).
			Padding(0, 1),
		ModeCode: lipgloss.NewStyle().
			Foreground(fg).
			Background(accent).
			Bold(true).
			Padding(0, 1),
		ModeReadOnly: lipgloss.NewStyle().
			Foreground(muted).
			Background(surface).
			Bold(true).
			Padding(0, 1),
		UserLabel: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		UserText: lipgloss.NewStyle().
			Foreground(fg),
		AssistantLabel: lipgloss.NewStyle().
			Foreground(silver).
			Bold(true),
		AssistantText: lipgloss.NewStyle().
			Foreground(fg),
		ReasoningHeader: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ReasoningText: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ToolCard: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Padding(0, 1),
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
		WarningBanner: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(accent).
			Foreground(silver).
			Padding(0, 1),
		ErrorText: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		SystemNotice: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ApprovalModal: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(accent).
			Background(surface).
			Foreground(fg).
			Padding(0, 1),
		ApprovalTier1: lipgloss.NewStyle().
			Foreground(silver).
			Background(surface).
			Bold(true).
			Padding(0, 1),
		ApprovalTier2: lipgloss.NewStyle().
			Foreground(fg).
			Background(accent).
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
			Background(surface).
			Padding(0, 1),
		StatusBar: lipgloss.NewStyle().
			Foreground(silver),
		FooterHint: lipgloss.NewStyle().
			Foreground(muted).
			Padding(0, 1),
		DiffHeader: lipgloss.NewStyle().
			Foreground(accent).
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
			BorderForeground(accent).
			Background(surface).
			Foreground(fg).
			Padding(1, 2),
		CompletionBar: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder(), true, false, false, false).
			BorderForeground(border).
			Foreground(muted).
			Background(surface).
			Padding(0, 1),
		CompletionMatch: lipgloss.NewStyle().
			Foreground(fg).
			Background(accent).
			Bold(true),
	}
}
