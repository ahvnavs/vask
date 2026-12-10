package theme

import (
	"bytes"
	"strings"
	"testing"
)

func TestCanonicalPalette(t *testing.T) {
	colors := map[string]string{
		MidnightGarnet: "#2C0107",
		DeepWine:       "#550416",
		VividMagenta:   "#C42759",
		ArchStone:      "#D8D6D7",
		ArchSilver:     "#C3C3C3",
		ArchAsh:        "#ABABAB",
		ArchSlate:      "#797878",
	}
	for got, want := range colors {
		if got != want {
			t.Errorf("palette color = %q, want %q", got, want)
		}
	}
}

func TestSemanticRoles(t *testing.T) {
	if BgPrimary != MidnightGarnet || CanvasBg != MidnightGarnet {
		t.Fatalf("MidnightGarnet semantic roles mismatch")
	}
	if BgElevated != DeepWine || SurfaceBg != DeepWine || BgSandbox != DeepWine || SuccessFill != DeepWine || AccentPrimaryBg != DeepWine || DangerFill != DeepWine {
		t.Fatalf("DeepWine semantic roles mismatch")
	}
	if Accent != VividMagenta || BorderFocus != VividMagenta || Warning != VividMagenta || Danger != VividMagenta || DiffDel != VividMagenta || Tier2 != VividMagenta || DangerFg != VividMagenta {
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

func TestInlineProseUsesForegroundOnly(t *testing.T) {
	got := Fg(true, ArchSilver, "response")
	if got != "\x1b[38;2;195;195;195mresponse\x1b[0m" {
		t.Fatalf("inline prose style = %q", got)
	}
}
