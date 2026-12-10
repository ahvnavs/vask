package theme

import (
	"bytes"
	"strings"
	"testing"
)

func TestCanonicalPaletteHexValidity(t *testing.T) {
	colors := map[string]string{
		"MidnightGarnet": MidnightGarnet,
		"DeepWine":       DeepWine,
		"VividMagenta":   VividMagenta,
		"ArchStone":      ArchStone,
		"ArchSilver":     ArchSilver,
		"ArchAsh":        ArchAsh,
		"ArchSlate":      ArchSlate,
	}
	for name, hex := range colors {
		if _, _, _, ok := ParseHex(hex); !ok {
			t.Fatalf("invalid hex for %s: %q", name, hex)
		}
	}
}

func TestSemanticRoles(t *testing.T) {
	if BgPrimary != MidnightGarnet || CanvasBg != MidnightGarnet {
		t.Fatalf("MidnightGarnet semantic roles mismatch")
	}
	if BgElevated != DeepWine || SurfaceBg != DeepWine || BgSandbox != DeepWine || SuccessFill != DeepWine {
		t.Fatalf("DeepWine semantic roles mismatch")
	}
	if Accent != VividMagenta || AccentPrimaryBg != VividMagenta || BorderFocus != VividMagenta || Warning != VividMagenta || Danger != VividMagenta || DiffDel != VividMagenta || Tier2 != VividMagenta || DangerFg != VividMagenta || DangerFill != VividMagenta {
		t.Fatal("VividMagenta semantic roles mismatch")
	}
	if FgPrimary != ArchStone || TextPrimary != ArchStone || AccentPrimaryFg != ArchStone || SuccessFg != ArchStone || DangerFillFg != ArchStone {
		t.Fatalf("ArchStone semantic roles mismatch")
	}
	if FgSecondary != ArchSilver || TextSecondary != ArchSilver || Success != ArchSilver || DiffAdd != ArchSilver || Tier1 != ArchSilver {
		t.Fatal("ArchSilver semantic roles mismatch")
	}
	if TextMuted != ArchAsh || Tier0 != ArchAsh {
		t.Fatal("ArchAsh semantic roles mismatch")
	}
	if Border != ArchSlate || BorderSubtle != ArchSlate {
		t.Fatal("ArchSlate semantic roles mismatch")
	}
}

func TestNoColorAndNonTTY(t *testing.T) {
	var buf bytes.Buffer
	if UseColor(&buf) {
		t.Fatal("expected UseColor(bytes.Buffer) == false")
	}

	t.Setenv("NO_COLOR", "1")
	if got := Fg(false, VividMagenta, "hello"); got != "hello" {
		t.Fatalf("expected unstyled text when disabled, got %q", got)
	}
	if got := Badge(false, ArchStone, DeepWine, "ok"); got != "ok" {
		t.Fatalf("expected unstyled badge when disabled, got %q", got)
	}
}

func TestTruecolorStyleEnabled(t *testing.T) {
	got := Style(true, ArchStone, DeepWine, true, "ok")
	if !strings.Contains(got, "\x1b[1m") || !strings.Contains(got, "\x1b[38;2;216;214;215m") || !strings.Contains(got, "\x1b[48;2;85;4;22m") || !strings.HasSuffix(got, "\x1b[0m") {
		t.Fatalf("unexpected ANSI sequence: %q", got)
	}
}
