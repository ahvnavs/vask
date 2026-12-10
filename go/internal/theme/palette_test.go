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
	if BgPrimary != MidnightNavy {
		t.Fatalf("BgPrimary = %q, want %q", BgPrimary, MidnightNavy)
	}
	if BgElevated != EspressoUmber {
		t.Fatalf("BgElevated = %q, want %q", BgElevated, EspressoUmber)
	}
	if BgSandbox != ForestMoss || Success != ForestMoss || DiffAdd != ForestMoss {
		t.Fatal("ForestMoss semantic roles mismatch")
	}
	if FgPrimary != WarmAlabaster {
		t.Fatalf("FgPrimary = %q, want %q", FgPrimary, WarmAlabaster)
	}
	if Accent != GlacierSlateBlue || Tier1 != GlacierSlateBlue {
		t.Fatal("GlacierSlateBlue semantic roles mismatch")
	}
	if FgSecondary != MutedSageMist || Tier0 != MutedSageMist {
		t.Fatal("MutedSageMist semantic roles mismatch")
	}
	if Warning != DustyRoseQuartz || Danger != DustyRoseQuartz || DiffDel != DustyRoseQuartz || Tier2 != DustyRoseQuartz {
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
