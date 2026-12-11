// Package theme defines the Obsidian Atelier color
// palette and lightweight ANSI truecolor helpers for vask.
//
// This package uses pure Go so it can be shared across
// the CLI, TUI, and any other surface without introducing UI dependencies.
package theme

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/term"
)

// Canonical Obsidian Atelier palette.
const (
	ObsidianVoid     = "#0B0B0E"
	VelvetPlinth     = "#16151C"
	ImperialGarnet   = "#3B0712"
	CrimsonRose      = "#D9386A"
	ChampagneBronze  = "#D4AF7A"
	VerdigrisMint    = "#5EEAD4"
	AlabasterSilk    = "#EDEAE6"
	ArchitecturalAsh = "#9E9BA4"
)

// Semantic color roles, including the sandbox fill and hairline border.
const (
	CanvasBg        = ObsidianVoid
	SurfaceBg       = VelvetPlinth
	AccentPrimaryBg = ImperialGarnet
	AccentPrimaryFg = AlabasterSilk
	SuccessFill     = "#13382E"
	SuccessFg       = VerdigrisMint
	DangerFg        = CrimsonRose
	DangerFill      = ImperialGarnet
	DangerFillFg    = AlabasterSilk
	TextPrimary     = AlabasterSilk
	TextSecondary   = ArchitecturalAsh
	TextMuted       = ArchitecturalAsh
	BorderSubtle    = "#32303C"
	BorderFocus     = CrimsonRose
	Highlight       = ChampagneBronze

	BgPrimary   = CanvasBg
	BgElevated  = SurfaceBg
	BgSandbox   = SuccessFill
	FgPrimary   = TextPrimary
	FgSecondary = TextSecondary
	Accent      = BorderFocus
	Border      = BorderSubtle
	Success     = SuccessFg
	Warning     = CrimsonRose
	Danger      = DangerFg
	DiffAdd     = VerdigrisMint
	DiffDel     = CrimsonRose
	Tier0       = ArchitecturalAsh
	Tier1       = ChampagneBronze
	Tier2       = CrimsonRose
)

// ParseHex parses a #RRGGBB hex color string into its RGB components.
func ParseHex(hex string) (r, g, b uint8, ok bool) {
	s := strings.TrimPrefix(hex, "#")
	if len(s) != 6 {
		return 0, 0, 0, false
	}
	rv, err1 := strconv.ParseUint(s[0:2], 16, 8)
	gv, err2 := strconv.ParseUint(s[2:4], 16, 8)
	bv, err3 := strconv.ParseUint(s[4:6], 16, 8)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return uint8(rv), uint8(gv), uint8(bv), true
}

// UseColor reports whether ANSI color output should be enabled for w.
// It respects the NO_COLOR convention (https://no-color.org/) and disables
// color when w is not an interactive terminal.
func UseColor(w io.Writer) bool {
	if _, set := os.LookupEnv("NO_COLOR"); set {
		return false
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	return ok && f != nil && term.IsTerminal(int(f.Fd()))
}

// Style wraps text in ANSI 24-bit truecolor escape sequences when enabled.
// Pass empty strings for fgHex or bgHex to omit foreground or background.
func Style(enabled bool, fgHex, bgHex string, bold bool, text string) string {
	if !enabled || text == "" {
		return text
	}
	var seq strings.Builder
	if bold {
		seq.WriteString("\x1b[1m")
	}
	if r, g, b, ok := ParseHex(fgHex); ok {
		fmt.Fprintf(&seq, "\x1b[38;2;%d;%d;%dm", r, g, b)
	}
	if r, g, b, ok := ParseHex(bgHex); ok {
		fmt.Fprintf(&seq, "\x1b[48;2;%d;%d;%dm", r, g, b)
	}
	if seq.Len() == 0 {
		return text
	}
	seq.WriteString(text)
	seq.WriteString("\x1b[0m")
	return seq.String()
}

// Fg styles text with a foreground hex color when enabled.
func Fg(enabled bool, fgHex, text string) string {
	return Style(enabled, fgHex, "", false, text)
}

// Bold styles text with a bold foreground hex color when enabled.
func Bold(enabled bool, fgHex, text string) string {
	return Style(enabled, fgHex, "", true, text)
}

// Badge styles text as a pill/badge with foreground, background, and bold text.
func Badge(enabled bool, fgHex, bgHex, text string) string {
	return Style(enabled, fgHex, bgHex, true, text)
}
