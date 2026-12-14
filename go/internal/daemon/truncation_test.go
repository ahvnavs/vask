package daemon

import (
	"strings"
	"testing"
)

func TestTruncateHeadTail(t *testing.T) {
	short := "hello\nworld"
	got, truncated := truncateHeadTail(short, 1024)
	if truncated || got != short {
		t.Fatalf("expected no truncation, got truncated=%v got=%q", truncated, got)
	}

	var sb strings.Builder
	for i := 0; i < 500; i++ {
		sb.WriteString("line-payload-0123456789\n")
	}
	large := sb.String()
	got, truncated = truncateHeadTail(large, 6*1024)
	if !truncated {
		t.Fatalf("expected truncation for %d bytes", len(large))
	}
	if !strings.Contains(got, "... [omitted ") || !strings.Contains(got, "lines] ...") {
		t.Fatalf("expected omitted marker in %q", got)
	}
	if len(got) > 6*1024+128 {
		t.Fatalf("expected capped output, got %d bytes", len(got))
	}
}

func TestBuildConversationHistoryIncludesSandboxHint(t *testing.T) {
	msgs := buildConversationHistory("/tmp/ws", "", nil)
	if len(msgs) == 0 || len(msgs[0].Parts) == 0 {
		t.Fatalf("expected system message")
	}
	sys := msgs[0].Parts[0].Text
	if !strings.Contains(sys, "sandbox or policy denial") {
		t.Fatalf("expected sandbox-awareness hint in system prompt, got %q", sys)
	}
}
