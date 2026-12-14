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
	SectionTitle    lipgloss.Style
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
	InlineCode      lipgloss.Style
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

func newTheme(isDark bool, presets ...string) Theme {
	var name string
	if len(presets) > 0 {
		name = presets[0]
	}
	focus, title, _ := theme.Accents(name)
	fg := lipgloss.Color(theme.TextPrimary)
	muted := lipgloss.Color(theme.TextMuted)
	surface := lipgloss.Color(theme.SurfaceBg)
	border := lipgloss.Color(theme.BorderSubtle)
	accent := lipgloss.Color(focus)
	bronze := lipgloss.Color(title)
	mint := lipgloss.Color(theme.Success)
	sandbox := lipgloss.Color(theme.SuccessFill)
	garnet := lipgloss.Color(theme.AccentPrimaryBg)

	frame := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).
		BorderForeground(border).Padding(0, 2)
	panel := frame.Background(surface).BorderBackground(surface).Foreground(fg)
	mode := lipgloss.NewStyle().Foreground(bronze).Background(garnet).Padding(0, 1).Bold(true)

	return Theme{
		IsDark: isDark,
		HeaderBar: lipgloss.NewStyle().
			Foreground(fg).
			Padding(0, 1),
		HeaderMeta: lipgloss.NewStyle().
			Foreground(muted),
		HeaderModel:  lipgloss.NewStyle().Foreground(fg),
		SectionTitle: lipgloss.NewStyle().Foreground(bronze).Bold(true),
		SandboxDot:   lipgloss.NewStyle().Foreground(mint),
		BadgeOK: lipgloss.NewStyle().
			Foreground(mint).Background(sandbox).Padding(0, 1),
		BadgeWarn: lipgloss.NewStyle().
			Foreground(accent).Bold(true),
		BadgeDanger: lipgloss.NewStyle().
			Foreground(accent).Bold(true),
		BadgeNeutral:   lipgloss.NewStyle().Foreground(muted),
		ModeCode:       mode,
		ModeReadOnly:   mode,
		UserLabel:      lipgloss.NewStyle().Foreground(bronze).Bold(true),
		UserText:       lipgloss.NewStyle().Foreground(fg),
		AssistantLabel: lipgloss.NewStyle().Foreground(fg).Bold(true),
		AssistantText:  lipgloss.NewStyle().Foreground(fg),
		InlineCode:     lipgloss.NewStyle().Foreground(accent),
		ReasoningHeader: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ReasoningText: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ToolCard: frame,
		ToolHeader: lipgloss.NewStyle().
			Foreground(fg).
			Bold(true),
		ToolOutput: lipgloss.NewStyle().
			Foreground(muted),
		ToolStatusOK: lipgloss.NewStyle().
			Foreground(mint).
			Bold(true),
		ToolStatusErr: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		ToolStatusRun: lipgloss.NewStyle().
			Foreground(mint).
			Bold(true),
		UsageText: lipgloss.NewStyle().
			Foreground(muted),
		WarningBanner: lipgloss.NewStyle().Foreground(accent),
		ErrorText: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true),
		SystemNotice: lipgloss.NewStyle().
			Foreground(muted).
			Italic(true),
		ApprovalModal: panel.Padding(1, 2),
		ApprovalTier1: lipgloss.NewStyle().
			Foreground(bronze).
			Background(surface).
			Bold(true).
			Padding(0, 1),
		ApprovalTier2: lipgloss.NewStyle().
			Foreground(accent).
			Bold(true).
			Padding(0, 1),
		ApprovalKey: lipgloss.NewStyle().
			Foreground(bronze).
			Bold(true),
		ApprovalMuted: lipgloss.NewStyle().
			Foreground(muted),
		ComposerBox: panel,
		StatusBar: lipgloss.NewStyle().
			Foreground(muted),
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
			Foreground(mint),
		DiffDel: lipgloss.NewStyle().
			Foreground(accent),
		DiffContext: lipgloss.NewStyle().
			Foreground(muted),
		HelpModal:     panel.Padding(1, 2),
		CompletionBar: panel,
		CompletionMatch: lipgloss.NewStyle().
			Foreground(accent).Bold(true),
	}
}

func composerStyles() textarea.Styles {
	fg := lipgloss.NewStyle().Foreground(lipgloss.Color(theme.TextPrimary))
	surface := lipgloss.Color(theme.SurfaceBg)
	muted := lipgloss.NewStyle().Foreground(lipgloss.Color(theme.TextMuted))
	style := textarea.StyleState{
		Base: fg.Background(surface), Text: fg, CursorLine: fg, Placeholder: muted,
		Prompt: lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Highlight)),
		Selection: lipgloss.NewStyle().
			Foreground(lipgloss.Color(theme.TextPrimary)).
			Background(lipgloss.Color(theme.Accent)),
	}
	return textarea.Styles{
		Focused: style,
		Blurred: style,
		Cursor:  textarea.CursorStyle{Color: lipgloss.Color(theme.Accent), Blink: true},
	}
}
