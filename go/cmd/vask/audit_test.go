package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandHelpWorksWithoutDaemon(t *testing.T) {
	commands := []string{
		"", "init", "bench", "doctor", "sessions", "attach", "daemon", "daemon start", "daemon stop", "daemon status",
		"auth", "auth set", "auth status", "auth lock", "auth unlock", "models",
		"mcp", "mcp list", "mcp reload", "mcp test", "mcp inspect", "mcp trust", "mcp untrust",
		"pack", "pack list", "pack info", "pack install", "run", "index", "diff", "rewind", "web", "acp", "agents",
		"schedule", "schedule add", "schedule list", "schedule enable", "schedule disable", "schedule delete", "schedule run",
		"win-bridge", "win-bridge status", "win-bridge install", "completion", "completion bash", "completion zsh", "completion fish",
	}
	base := []string{"--no-autostart", "--socket", filepath.Join(t.TempDir(), "absent.sock")}
	for _, command := range commands {
		for _, flag := range []string{"--help", "-h"} {
			t.Run(command+" "+flag, func(t *testing.T) {
				args := append(append(append([]string{}, base...), strings.Fields(command)...), flag)
				if got := runCLI(args); got != 0 {
					t.Fatalf("exit = %d, want 0", got)
				}
			})
		}
	}
	if got := runCLI([]string{"help", "completion"}); got != 0 {
		t.Fatalf("help completion exited %d", got)
	}
}

func TestUsageErrorsBeforeConnectingToDaemon(t *testing.T) {
	base := []string{"--no-autostart", "--socket", filepath.Join(t.TempDir(), "absent.sock")}
	for _, args := range [][]string{
		{"sessions", "ignored"}, {"models", "ignored"}, {"daemon", "stop", "ignored"},
		{"auth", "set"}, {"auth", "unknown"}, {"auth", "status", "ignored"},
		{"mcp", "list", "ignored"}, {"mcp", "inspect", "example", "--interactive", "--json"},
		{"pack", "list", "ignored"}, {"run", "--list", "ignored"}, {"run", "--json", "review"},
		{"index", "ignored"}, {"web", "ignored"}, {"acp", "ignored"}, {"agents", "ignored"},
		{"schedule", "add"}, {"schedule", "run"}, {"schedule", "list", "ignored"},
		{"schedule", "unknown"}, {"win-bridge", "install", "ignored"},
		{"bench", "--runs", "0"}, {"doctor", "ignored"}, {"init", "ignored"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if got := runCLI(append(append([]string{}, base...), args...)); got != 2 {
				t.Fatalf("exit = %d, want 2", got)
			}
		})
	}
	if got := runCLI(append(base, "attach")); got != 1 {
		t.Fatalf("attach without an available daemon exited %d, want 1", got)
	}
}

func TestCommandModeCannotImplicitlyWidenReadOnlySession(t *testing.T) {
	for _, tc := range []struct {
		current, command, want string
		explicit               bool
	}{
		{current: "plan", command: "code", want: "plan"},
		{current: "ask", command: "", want: "ask"},
		{current: "code", command: "plan", want: "plan"},
		{current: "code", command: "plan", want: "code", explicit: true},
	} {
		if got := modeForCommand(tc.current, tc.command, tc.explicit); got != tc.want {
			t.Errorf("modeForCommand(%q, %q, %t) = %q, want %q", tc.current, tc.command, tc.explicit, got, tc.want)
		}
	}
}
