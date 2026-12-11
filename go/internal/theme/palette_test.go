package theme

import (
	"bytes"
	"math"
	"os"
	"strings"
	"testing"
)

func TestCanonicalPalette(t *testing.T) {
	colors := [][2]string{
		{ObsidianVoid, "#0B0B0E"},
		{VelvetPlinth, "#16151C"},
		{ImperialGarnet, "#3B0712"},
		{CrimsonRose, "#D9386A"},
		{ChampagneBronze, "#D4AF7A"},
		{VerdigrisMint, "#5EEAD4"},
		{AlabasterSilk, "#EDEAE6"},
		{ArchitecturalAsh, "#9E9BA4"},
	}
	for _, pair := range colors {
		got, want := pair[0], pair[1]
		if got != want {
			t.Errorf("palette color = %q, want %q", got, want)
		}
	}
}

func TestSemanticRoles(t *testing.T) {
	roles := []struct{ name, got, want string }{
		{"canvas", CanvasBg, ObsidianVoid},
		{"surface", SurfaceBg, VelvetPlinth},
		{"active surface", AccentPrimaryBg, ImperialGarnet},
		{"success fill", SuccessFill, "#13382E"},
		{"success text", SuccessFg, VerdigrisMint},
		{"primary text", TextPrimary, AlabasterSilk},
		{"muted text", TextMuted, ArchitecturalAsh},
		{"hairline", BorderSubtle, "#32303C"},
		{"focus border", BorderFocus, CrimsonRose},
		{"keybinding", Highlight, ChampagneBronze},
		{"addition", DiffAdd, VerdigrisMint},
		{"deletion", DiffDel, CrimsonRose},
		{"tier 0", Tier0, ArchitecturalAsh},
		{"tier 1", Tier1, ChampagneBronze},
		{"tier 2", Tier2, CrimsonRose},
	}
	for _, role := range roles {
		if role.got != role.want {
			t.Errorf("%s = %s, want %s", role.name, role.got, role.want)
		}
	}
}

func TestPrimaryTextContrast(t *testing.T) {
	luminance := func(hex string) float64 {
		r, g, b, _ := ParseHex(hex)
		linear := func(component uint8) float64 {
			value := float64(component) / 255
			if value <= 0.04045 {
				return value / 12.92
			}
			return math.Pow((value+0.055)/1.055, 2.4)
		}
		return 0.2126*linear(r) + 0.7152*linear(g) + 0.0722*linear(b)
	}
	for _, bg := range []string{CanvasBg, SurfaceBg} {
		ratio := (luminance(TextPrimary) + 0.05) / (luminance(bg) + 0.05)
		if ratio <= 14 {
			t.Errorf("primary text contrast on %s = %.2f:1, want over 14:1", bg, ratio)
		}
	}
}

func TestNoColorAndNonTTY(t *testing.T) {
	var buf bytes.Buffer
	if UseColor(&buf) {
		t.Fatal("expected UseColor(bytes.Buffer) == false")
	}

	file, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if UseColor(file) {
		t.Fatal("expected plain output for a redirected file")
	}

	t.Setenv("NO_COLOR", "")
	if UseColor(os.Stdout) {
		t.Fatal("expected plain output when NO_COLOR is present")
	}
	if got := Fg(false, CrimsonRose, "hello"); got != "hello" {
		t.Fatalf("expected unstyled text when disabled, got %q", got)
	}
	if got := Badge(false, AlabasterSilk, VelvetPlinth, "ok"); got != "ok" {
		t.Fatalf("expected unstyled badge when disabled, got %q", got)
	}
}

func TestTruecolorStyleEnabled(t *testing.T) {
	got := Style(true, AlabasterSilk, VelvetPlinth, true, "ok")
	if !strings.Contains(got, "\x1b[1m") || !strings.Contains(got, "\x1b[38;2;237;234;230m") || !strings.Contains(got, "\x1b[48;2;22;21;28m") || !strings.HasSuffix(got, "\x1b[0m") {
		t.Fatalf("unexpected ANSI sequence: %q", got)
	}
}

func TestInlineProseUsesForegroundOnly(t *testing.T) {
	got := Fg(true, AlabasterSilk, "response")
	if got != "\x1b[38;2;237;234;230mresponse\x1b[0m" {
		t.Fatalf("inline prose style = %q", got)
	}
}
