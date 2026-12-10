// Package theme defines the universal Midnight Navy & dusty pastel color
// palette and lightweight ANSI truecolor helpers for vask.
//
// This package uses only the Go standard library so it can be shared across
// the CLI, TUI, and any other surface without introducing UI dependencies.
package theme

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Canonical 7-color universal palette.
const (
	MidnightNavy     = "#132238" // Deep, grounded primary anchor
	EspressoUmber    = "#2C1E16" // Rich dark brown for elevated surfaces, modals, quiet structure
	ForestMoss       = "#1F362B" // Moody heritage green for sandbox-active badges, success, diff additions
	WarmAlabaster    = "#F2ECE1" // Soft cream neutral for primary typography and breathable contrast
	GlacierSlateBlue = "#A6BCC8" // Soft blue-gray pastel for primary interactive accents, focus, links
	MutedSageMist    = "#B5C2B7" // Quiet earthy pastel green for secondary text, hairline borders, Tier 0
	DustyRoseQuartz  = "#CFA5A5" // Muted pastel pink for Tier 2 warnings, errors, diff deletions
)

// Semantic role mappings.
const (
	CanvasBg        = MidnightNavy
	SurfaceBg       = EspressoUmber
	AccentPrimaryBg = GlacierSlateBlue
	AccentPrimaryFg = MidnightNavy
	SuccessFill     = ForestMoss
	SuccessFg       = WarmAlabaster
	DangerFg        = DustyRoseQuartz
	DangerFill      = DustyRoseQuartz
	DangerFillFg    = MidnightNavy
	TextPrimary     = WarmAlabaster
	TextSecondary   = MutedSageMist
	BorderSubtle    = MutedSageMist
	BorderFocus     = GlacierSlateBlue

	BgPrimary   = MidnightNavy
	BgElevated  = EspressoUmber
	BgSandbox   = ForestMoss
	FgPrimary   = WarmAlabaster
	FgSecondary = MutedSageMist
	Accent      = GlacierSlateBlue
	Border      = MutedSageMist
	Success     = ForestMoss
	Warning     = DustyRoseQuartz
	Danger      = DustyRoseQuartz
	DiffAdd     = ForestMoss
	DiffDel     = DustyRoseQuartz
	Tier0       = MutedSageMist
	Tier1       = GlacierSlateBlue
	Tier2       = DustyRoseQuartz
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
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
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
