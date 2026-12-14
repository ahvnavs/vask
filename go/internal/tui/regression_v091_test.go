package tui

import (
	"strings"
	"testing"
)

func TestRenderAssistantTextMarkdownStripsMarkers(t *testing.T) {
	theme := newTheme(true, "")
	md := "# Heading\n\nHere is **bold** and `code`.\n\n- item one\n\n```go\nfmt.Println(\"hi\")\n```"
	out := renderAssistantText(theme, md, 80)
	if strings.Contains(out, "**") {
		t.Fatalf("expected raw ** to be stripped, got %q", out)
	}
	if strings.Contains(out, "`code`") {
		t.Fatalf("expected raw backticks to be stripped, got %q", out)
	}
	if !strings.Contains(out, "Heading") || !strings.Contains(out, "• ") || !strings.Contains(out, "item one") {
		t.Fatalf("expected heading and bullet list, got %q", out)
	}
}

func TestNormalizeAndClampToolOutput(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 20; i++ {
		sb.WriteString("line\r\n\r\n\r\n")
	}
	out := normalizeAndClampToolOutput(sb.String(), 14)
	if !strings.Contains(out, "… ") || !strings.Contains(out, "lines omitted") {
		t.Fatalf("expected clamped output with omitted count, got %q", out)
	}
}

func TestComposerDefaultHeightIsOneLine(t *testing.T) {
	m := NewModel(Options{WorkspaceRoot: "/tmp/ws"})
	if h := m.desiredComposerTAHeight(); h != 1 {
		t.Fatalf("expected default composer height 1, got %d", h)
	}
	v := m.View()
	if !strings.Contains(v.Content, "╭") || !strings.Contains(v.Content, "╰") {
		t.Fatalf("expected rounded composer border in View(), got %q", v.Content)
	}
}
