package tui

import (
	"charm.land/lipgloss/v2"
	"github.com/vask-ai/vask/internal/theme"
)

// Theme holds adaptive Lip Gloss v2 styles derived via lipgloss.LightDark.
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
	ld := lipgloss.LightDark(isDark)

	fg := ld(lipgloss.Color(theme.MidnightNavy), lipgloss.Color(theme.WarmAlabaster))
	muted := ld(lipgloss.Color("#47586B"), lipgloss.Color(theme.MutedSageMist))
	subtle := ld(lipgloss.Color("#5A6B7C"), lipgloss.Color(theme.MutedSageMist))
	surface := ld(lipgloss.Color(theme.WarmAlabaster), lipgloss.Color(theme.EspressoUmber))
	border := ld(lipgloss.Color(theme.GlacierSlateBlue), lipgloss.Color(theme.MutedSageMist))
	accent := ld(lipgloss.Color(theme.MidnightNavy), lipgloss.Color(theme.GlacierSlateBlue))
	green := ld(lipgloss.Color(theme.ForestMoss), lipgloss.Color(theme.MutedSageMist))
	amber := ld(lipgloss.Color(theme.EspressoUmber), lipgloss.Color(theme.GlacierSlateBlue))
	red := ld(lipgloss.Color("#8B3A3A"), lipgloss.Color(theme.DustyRoseQuartz))
	purple := ld(lipgloss.Color(theme.MidnightNavy), lipgloss.Color(theme.MutedSageMist))
	cyan := ld(lipgloss.Color(theme.MidnightNavy), lipgloss.Color(theme.GlacierSlateBlue))
	diffAddBg := ld(lipgloss.Color("#E4ECE6"), lipgloss.Color(theme.ForestMoss))
	diffDelBg := ld(lipgloss.Color("#F5E4E4"), lipgloss.Color(theme.EspressoUmber))
	badgeFg := ld(lipgloss.Color(theme.WarmAlabaster), lipgloss.Color(theme.MidnightNavy))
	sandboxBg := lipgloss.Color(theme.ForestMoss)
	sandboxFg := lipgloss.Color(theme.WarmAlabaster)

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
			Foreground(sandboxFg).
			Background(sandboxBg).
			Bold(true).
			Padding(0, 1),
		BadgeWarn: lipgloss.NewStyle().
			Foreground(badgeFg).
			Background(amber).
			Bold(true).
			Padding(0, 1),
		BadgeDanger: lipgloss.NewStyle().
			Foreground(badgeFg).
			Background(red).
			Bold(true).
			Padding(0, 1),
		BadgeNeutral: lipgloss.NewStyle().
			Foreground(fg).
			Background(surface).
			Padding(0, 1),
		ModeCode: lipgloss.NewStyle().
			Foreground(badgeFg).
			Background(cyan).
			Bold(true).
			Padding(0, 1),
		ModeReadOnly: lipgloss.NewStyle().
			Foreground(badgeFg).
			Background(purple).
			Bold(true).
			Padding(0, 1),
		UserLabel: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		UserText: lipgloss.NewStyle().
			Foreground(fg),
		AssistantLabel: lipgloss.NewStyle().
			Foreground(green).
			Bold(true),
		AssistantText: lipgloss.NewStyle().
			Foreground(fg),
		ReasoningHeader: lipgloss.NewStyle().
			Foreground(purple).
			Italic(true),
		ReasoningText: lipgloss.NewStyle().
			Foreground(subtle).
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
			Foreground(green).
			Bold(true),
		ToolStatusErr: lipgloss.NewStyle().
			Foreground(red).
			Bold(true),
		ToolStatusRun: lipgloss.NewStyle().
			Foreground(amber).
			Bold(true),
		UsageText: lipgloss.NewStyle().
			Foreground(muted),
		WarningBanner: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(amber).
			Foreground(amber).
			Padding(0, 1),
		ErrorText: lipgloss.NewStyle().
			Foreground(red).
			Bold(true),
		SystemNotice: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ApprovalModal: lipgloss.NewStyle().
			Border(lipgloss.ThickBorder()).
			BorderForeground(amber).
			Background(surface).
			Foreground(fg).
			Padding(0, 1),
		ApprovalTier1: lipgloss.NewStyle().
			Foreground(badgeFg).
			Background(amber).
			Bold(true).
			Padding(0, 1),
		ApprovalTier2: lipgloss.NewStyle().
			Foreground(badgeFg).
			Background(red).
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
			Padding(0, 1),
		StatusBar: lipgloss.NewStyle().
			Foreground(amber),
		FooterHint: lipgloss.NewStyle().
			Foreground(muted).
			Padding(0, 1),
		DiffHeader: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		DiffHunk: lipgloss.NewStyle().
			Foreground(purple).
			Bold(true),
		DiffAdd: lipgloss.NewStyle().
			Foreground(green).
			Background(diffAddBg),
		DiffDel: lipgloss.NewStyle().
			Foreground(red).
			Background(diffDelBg),
		DiffContext: lipgloss.NewStyle().
			Foreground(muted),
		HelpModal: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(cyan).
			Background(surface).
			Foreground(fg).
			Padding(1, 2),
		CompletionBar: lipgloss.NewStyle().
			Foreground(muted).
			Background(surface).
			Padding(0, 1),
		CompletionMatch: lipgloss.NewStyle().
			Foreground(cyan).
			Bold(true),
	}
}
