package theme

import (
	"bytes"
	"strings"
	"testing"
)

func TestCanonicalPaletteHexValidity(t *testing.T) {
	colors := map[string]string{
		"MidnightNavy":     MidnightNavy,
		"EspressoUmber":    EspressoUmber,
		"ForestMoss":       ForestMoss,
		"WarmAlabaster":    WarmAlabaster,
		"GlacierSlateBlue": GlacierSlateBlue,
		"MutedSageMist":    MutedSageMist,
		"DustyRoseQuartz":  DustyRoseQuartz,
	}
	for name, hex := range colors {
		if _, _, _, ok := ParseHex(hex); !ok {
			t.Fatalf("invalid hex for %s: %q", name, hex)
		}
	}
}

func TestSemanticRoles(t *testing.T) {
	if BgPrimary != MidnightNavy || CanvasBg != MidnightNavy || AccentPrimaryFg != MidnightNavy || DangerFillFg != MidnightNavy {
		t.Fatalf("MidnightNavy semantic roles mismatch")
	}
	if BgElevated != EspressoUmber || SurfaceBg != EspressoUmber {
		t.Fatalf("EspressoUmber semantic roles mismatch")
	}
	if BgSandbox != ForestMoss || Success != ForestMoss || DiffAdd != ForestMoss || SuccessFill != ForestMoss {
		t.Fatal("ForestMoss semantic roles mismatch")
	}
	if FgPrimary != WarmAlabaster || TextPrimary != WarmAlabaster || SuccessFg != WarmAlabaster {
		t.Fatalf("WarmAlabaster semantic roles mismatch")
	}
	if Accent != GlacierSlateBlue || Tier1 != GlacierSlateBlue || AccentPrimaryBg != GlacierSlateBlue || BorderFocus != GlacierSlateBlue {
		t.Fatal("GlacierSlateBlue semantic roles mismatch")
	}
	if FgSecondary != MutedSageMist || Tier0 != MutedSageMist || TextSecondary != MutedSageMist || BorderSubtle != MutedSageMist {
		t.Fatal("MutedSageMist semantic roles mismatch")
	}
	if Warning != DustyRoseQuartz || Danger != DustyRoseQuartz || DiffDel != DustyRoseQuartz || Tier2 != DustyRoseQuartz || DangerFg != DustyRoseQuartz || DangerFill != DustyRoseQuartz {
		t.Fatal("DustyRoseQuartz semantic roles mismatch")
	}
}

func TestNoColorAndNonTTY(t *testing.T) {
	var buf bytes.Buffer
	if UseColor(&buf) {
		t.Fatal("expected UseColor(bytes.Buffer) == false")
	}

	t.Setenv("NO_COLOR", "1")
	if got := Fg(false, GlacierSlateBlue, "hello"); got != "hello" {
		t.Fatalf("expected unstyled text when disabled, got %q", got)
	}
	if got := Badge(false, WarmAlabaster, ForestMoss, "ok"); got != "ok" {
		t.Fatalf("expected unstyled badge when disabled, got %q", got)
	}
}

func TestTruecolorStyleEnabled(t *testing.T) {
	got := Style(true, WarmAlabaster, ForestMoss, true, "ok")
	if !strings.Contains(got, "\x1b[1m") || !strings.Contains(got, "\x1b[38;2;242;236;225m") || !strings.Contains(got, "\x1b[48;2;31;54;43m") || !strings.HasSuffix(got, "\x1b[0m") {
		t.Fatalf("unexpected ANSI sequence: %q", got)
	}
}
