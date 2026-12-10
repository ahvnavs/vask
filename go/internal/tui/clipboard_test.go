package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/vask-ai/vask/internal/ipc"
)

func TestClipboardBackends(t *testing.T) {
	env := func(key string) string {
		switch key {
		case "WAYLAND_DISPLAY", "DISPLAY":
			return "display"
		default:
			return ""
		}
	}
	backends := clipboardBackends("linux", env, true)
	want := []string{"clip.exe", "wl-copy", "xclip", "xsel"}
	if len(backends) != len(want) {
		t.Fatalf("clipboard backends = %+v", backends)
	}
	for i, name := range want {
		if backends[i].write[0] != name || backends[i].utf16Input != (i == 0) {
			t.Fatalf("clipboard backend %d = %+v", i, backends[i])
		}
	}
	if backends[0].read[0] != "powershell.exe" || !strings.Contains(strings.Join(backends[0].read, " "), "Get-Clipboard -Raw") {
		t.Fatalf("Windows clipboard read = %q", backends[0].read)
	}
	if headless := clipboardBackends("linux", func(string) string { return "" }, false); len(headless) != 0 {
		t.Fatalf("headless Linux backends = %+v", headless)
	}
}

func TestClipboardReadWriteFallbackAndTimeout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("test uses Linux system utilities")
	}
	path := filepath.Join(t.TempDir(), "clipboard")
	backends := []clipboardBackend{
		{read: []string{"nonexistent-vask-clipboard"}, write: []string{"nonexistent-vask-clipboard"}},
		{
			read:  []string{"/bin/cat", path},
			write: []string{"/bin/sh", "-c", `cat > "$1"`, "test", path},
		},
	}
	text := "é λ 📋\n  indented\n"
	if err := writeClipboard(context.Background(), backends, text); err != nil {
		t.Fatal(err)
	}
	if got, err := readClipboard(context.Background(), backends); err != nil || got != text {
		t.Fatalf("clipboard read = %q, %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readClipboard(ctx, backends); !errors.Is(err, context.Canceled) {
		t.Fatalf("clipboard cancellation = %v", err)
	}
	backends[1].utf16Input = true
	if err := writeClipboard(context.Background(), backends, "A📋"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "\xff\xfeA\x00\x3d\xd8\xcb\xdc" {
		t.Fatalf("clip.exe input = %x, %v", data, err)
	}
}

func TestModelClipboardCopyAndPaste(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("test uses a fake Wayland clipboard helper")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "clipboard")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WAYLAND_DISPLAY", "test")
	t.Setenv("WSL_INTEROP", "")
	t.Setenv("WSL_DISTRO_NAME", "")
	t.Setenv("VASK_TEST_CLIPBOARD", path)
	for name, script := range map[string]string{
		"wl-copy":  "#!/bin/sh\ncat > \"$VASK_TEST_CLIPBOARD\"\n",
		"wl-paste": "#!/bin/sh\ncat \"$VASK_TEST_CLIPBOARD\"\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	m := newTestModel(newFakeBackend())
	reply := "Latest response\n\n~~~go\n  fmt.Println(\"é\")\n~~~\n"
	m = updateModel(t, m, EventMsg{Event: makeEvent(1, "t1", "assistant.message", map[string]string{"text": reply})})
	m = updateModel(t, m, EventMsg{Event: makeEvent(2, "t2", "assistant.delta", map[string]string{"delta": "Still streaming"})})

	m.ta.SetValue("/copy code")
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("/copy code did not invoke the clipboard")
	}
	next, expiryCmd := m.Update(cmd())
	m = next.(Model)
	if expiryCmd == nil || !strings.Contains(m.View().Content, "Copied code") {
		t.Fatalf("missing temporary clipboard confirmation: %q", m.View().Content)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "  fmt.Println(\"é\")\n" {
		t.Fatalf("/copy code = %q, %v", got, err)
	}
	m = updateModel(t, m, clipboardNoticeExpired(m.clipboardNoticeUntil.Add(-time.Second)))
	if m.clipboardNotice == "" {
		t.Fatal("an old expiration cleared a new confirmation")
	}
	m = updateModel(t, m, clipboardNoticeExpired(m.clipboardNoticeUntil))
	if m.clipboardNotice != "" {
		t.Fatal("clipboard confirmation did not expire")
	}

	next, cmd = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModAlt})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("Alt+C did not invoke the clipboard")
	}
	m = updateModel(t, m, cmd())
	if got, err := os.ReadFile(path); err != nil || string(got) != reply {
		t.Fatalf("Alt+C = %q, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("first\r\nsecond"), 0o600); err != nil {
		t.Fatal(err)
	}
	next, cmd = m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("Ctrl+V did not read the clipboard")
	}
	m = updateModel(t, m, cmd())
	if got := m.ta.Value(); got != "first\nsecond" {
		t.Fatalf("Ctrl+V inserted %q", got)
	}

	next, cmd = m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
	m = next.(Model)
	m = updateModel(t, m, tea.PasteMsg{Content: " native"})
	native := m.ta.Value()
	m = updateModel(t, m, cmd())
	if m.ta.Value() != native {
		t.Fatal("clipboard fallback duplicated bracketed paste")
	}

	m = updateModel(t, m, tea.PasteStartMsg{})
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
	if cmd != nil {
		t.Fatal("Ctrl+V invoked a clipboard read during bracketed paste")
	}
	m = updateModel(t, m, tea.PasteEndMsg{})

	m.pendingApprovals = []ipc.PendingApprovalSummary{{Tier: 2, ApprovalID: "approval"}}
	m = updateModel(t, m, tea.PasteMsg{Content: "a"})
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
	if cmd != nil || m.ta.Value() != native {
		t.Fatal("clipboard input reached composer during Tier 2 approval")
	}
}

func TestTerminalTextRemovesControlsBeforeScrollback(t *testing.T) {
	got := terminalText("one\x1b]52;c;test\x07\x1b[2J\r\ntwo\x08\tthree")
	if got != "one\ntwo\tthree" {
		t.Fatalf("terminal text = %q", got)
	}
}

func TestModelReplayedResponseIsAvailableForCopy(t *testing.T) {
	m := NewModel(Options{SessionID: "ses_01TESTSESSION", InitialLastSeq: 12, AfterSeq: 2})
	m = updateModel(t, m, EventMsg{Event: makeEvent(2, "old", "assistant.message", map[string]string{"text": "Before cursor"})})
	if got := m.transcript.latestAssistantResponse(m.sessionID); got != "" {
		t.Fatalf("copied text before the attachment cursor: %q", got)
	}
	m = updateModel(t, m, EventMsg{Event: makeEvent(8, "replayed", "turn.completed", map[string]string{"finalText": "In scrollback"})})
	if got := m.transcript.latestAssistantResponse(m.sessionID); got != "In scrollback" || m.printedEntries == 0 {
		t.Fatalf("replay: copy=%q printedEntries=%d", got, m.printedEntries)
	}
	if got := m.transcript.latestAssistantResponse("another"); got != "" {
		t.Fatalf("copied text from a different session: %q", got)
	}
}
