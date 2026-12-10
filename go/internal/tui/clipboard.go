package tui

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	tea "charm.land/bubbletea/v2"
)

const clipboardTimeout = 3 * time.Second

type clipboardBackend struct {
	read, write []string
	utf16Input  bool
}

func clipboardBackends(goos string, getenv func(string) string, wsl bool) []clipboardBackend {
	windows := clipboardBackend{
		read: []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false); [Console]::Write((Get-Clipboard -Raw -ErrorAction Stop))"},
		write:      []string{"clip.exe"},
		utf16Input: true,
	}
	switch goos {
	case "windows":
		return []clipboardBackend{windows}
	case "darwin":
		return []clipboardBackend{{read: []string{"pbpaste"}, write: []string{"pbcopy"}}}
	case "linux":
		var backends []clipboardBackend
		if wsl {
			backends = append(backends, windows)
		}
		if getenv("WAYLAND_DISPLAY") != "" {
			backends = append(backends, clipboardBackend{
				read:  []string{"wl-paste", "--no-newline", "--type", "text"},
				write: []string{"wl-copy", "--type", "text/plain;charset=utf-8"},
			})
		}
		if getenv("DISPLAY") != "" {
			backends = append(backends,
				clipboardBackend{read: []string{"xclip", "-selection", "clipboard", "-out"}, write: []string{"xclip", "-selection", "clipboard", "-in"}},
				clipboardBackend{read: []string{"xsel", "--clipboard", "--output"}, write: []string{"xsel", "--clipboard", "--input"}},
			)
		}
		return backends
	default:
		return nil
	}
}

func systemClipboardBackends() []clipboardBackend {
	wsl := os.Getenv("WSL_INTEROP") != "" || os.Getenv("WSL_DISTRO_NAME") != ""
	return clipboardBackends(runtime.GOOS, os.Getenv, wsl)
}

func readClipboard(ctx context.Context, backends []clipboardBackend) (string, error) {
	return useClipboard(ctx, backends, nil)
}

func writeClipboard(ctx context.Context, backends []clipboardBackend, text string) error {
	_, err := useClipboard(ctx, backends, &text)
	return err
}

func useClipboard(ctx context.Context, backends []clipboardBackend, text *string) (string, error) {
	var lastErr error
	for _, backend := range backends {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		args := backend.read
		if text != nil {
			args = backend.write
		}
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		if text == nil {
			out, err := cmd.Output()
			if err == nil {
				return string(out), nil
			}
			lastErr = err
			continue
		}
		input := *text
		if backend.utf16Input {
			codeUnits := utf16.Encode([]rune(input))
			encoded := make([]byte, 0, 2*(len(codeUnits)+1))
			encoded = binary.LittleEndian.AppendUint16(encoded, 0xFEFF)
			for _, unit := range codeUnits {
				encoded = binary.LittleEndian.AppendUint16(encoded, unit)
			}
			input = string(encoded)
		}
		cmd.Stdin = strings.NewReader(input)
		if err := cmd.Run(); err == nil {
			return "", nil
		} else {
			lastErr = err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if lastErr != nil && !errors.Is(lastErr, exec.ErrNotFound) {
		return "", fmt.Errorf("clipboard helper failed: %w", lastErr)
	}
	return "", errors.New("no system clipboard helper available")
}

type clipboardPasteMsg struct {
	id   uint64
	text string
	err  error
}

type clipboardCopyMsg struct {
	label string
	err   error
}

type clipboardNoticeExpired time.Time

func pasteClipboardCmd(id uint64) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
		defer cancel()
		text, err := readClipboard(ctx, systemClipboardBackends())
		return clipboardPasteMsg{id: id, text: text, err: err}
	}
}

func copyClipboardCmd(label, text string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
		defer cancel()
		return clipboardCopyMsg{label: label, err: writeClipboard(ctx, systemClipboardBackends(), text)}
	}
}

func (m Model) copyLatest(codeOnly bool) (Model, tea.Cmd) {
	reply := m.transcript.latestAssistantResponse(m.sessionID)
	if reply == "" {
		m.setStatusNotice("No assistant response to copy yet.")
		return m, nil
	}
	label := "Copied response"
	if codeOnly {
		reply = lastFencedCode(reply)
		if reply == "" {
			m.setStatusNotice("The latest response has no fenced code to copy.")
			return m, nil
		}
		label = "Copied code"
	}
	return m, copyClipboardCmd(label, reply)
}

// lastFencedCode returns the last complete Markdown code block, including its
// trailing newline, for both backtick and tilde fences.
func lastFencedCode(reply string) string {
	var last string
	var body strings.Builder
	var fence byte
	var count, indent int
	for line := range strings.SplitAfterSeq(strings.ReplaceAll(reply, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimLeft(line, " ")
		spaces := len(line) - len(trimmed)
		if count != 0 {
			if spaces <= 3 && len(trimmed) > 0 && trimmed[0] == fence {
				run := len(trimmed) - len(strings.TrimLeft(trimmed, string(fence)))
				if run >= count && strings.TrimSpace(trimmed[run:]) == "" {
					last = body.String()
					body.Reset()
					count = 0
					continue
				}
			}
			body.WriteString(line[min(spaces, indent):])
			continue
		}
		if spaces > 3 || len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
			continue
		}
		run := len(trimmed) - len(strings.TrimLeft(trimmed, string(trimmed[0])))
		if run >= 3 && (trimmed[0] == '~' || !strings.ContainsRune(trimmed[run:], '`')) {
			fence, count, indent = trimmed[0], run, spaces
		}
	}
	return last
}
