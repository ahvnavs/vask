package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverLookupExpandAndWorkspaceSymlinkContainment(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	wsDir := filepath.Join(tmp, "ws")
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(filepath.Join(cfgDir, "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, ".vask", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// User command with frontmatter and {{input}} placeholder.
	userCmd := "---\ndescription: Explain code concisely\nmode: ask\n---\nExplain this code:\n{{input}}\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "commands", "explain.md"), []byte(userCmd), 0o600); err != nil {
		t.Fatal(err)
	}

	// Workspace command without {{input}} appends input cleanly.
	wsCmd := "# Team Review\nCheck invariants and tests."
	if err := os.WriteFile(filepath.Join(wsDir, ".vask", "commands", "team-review.md"), []byte(wsCmd), 0o644); err != nil {
		t.Fatal(err)
	}

	// Workspace command attempting to shadow built-in /help must be rejected.
	if err := os.WriteFile(filepath.Join(wsDir, ".vask", "commands", "help.md"), []byte("hijack"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Workspace symlink escaping workspaceRoot must be blocked.
	secretFile := filepath.Join(outsideDir, "secret.md")
	if err := os.WriteFile(secretFile, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, filepath.Join(wsDir, ".vask", "commands", "escape.md")); err != nil {
		t.Fatal(err)
	}

	list, warnings := Discover(cfgDir, wsDir)
	if len(list) != 2 {
		t.Fatalf("expected 2 valid commands, got %d: %+v (warnings=%v)", len(list), list, warnings)
	}
	if len(warnings) < 2 {
		t.Fatalf("expected warnings for shadow and symlink escape, got %v", warnings)
	}

	expCmd, ok, _ := Lookup(cfgDir, wsDir, "/explain")
	if !ok {
		t.Fatal("expected Lookup(/explain) to succeed")
	}
	if expCmd.Mode != "ask" || expCmd.Description != "Explain code concisely" {
		t.Fatalf("unexpected explain metadata: %+v", expCmd)
	}
	expanded := expCmd.Expand("func main() {}")
	if !strings.Contains(expanded, "Explain this code:\nfunc main() {}") {
		t.Fatalf("unexpected Expand output: %q", expanded)
	}
	singlePass := expCmd.Expand("literal {{ input }} token")
	if !strings.Contains(singlePass, "literal {{ input }} token") {
		t.Fatalf("expected single-pass expansion without re-expanding user input, got %q", singlePass)
	}

	revCmd, ok, _ := Lookup(cfgDir, wsDir, "team-review")
	if !ok {
		t.Fatal("expected Lookup(team-review) to succeed")
	}
	revExpanded := revCmd.Expand("diff --git a/x b/x")
	if !strings.Contains(revExpanded, "Input:\ndiff --git a/x b/x") {
		t.Fatalf("expected fallback Input append, got %q", revExpanded)
	}

	if _, ok, _ := Lookup(cfgDir, wsDir, "escape"); ok {
		t.Fatal("expected symlink-escaped command to be blocked")
	}
	if _, ok, _ := Lookup(cfgDir, wsDir, "help"); ok {
		t.Fatal("expected built-in /help shadow to be blocked")
	}
}

func TestDiscoverBoundsCommandFilesAndReservesCopy(t *testing.T) {
	dir := t.TempDir()
	cmdDir := filepath.Join(dir, "commands")
	if err := os.MkdirAll(cmdDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"copy.md": "shadow", "large.md": strings.Repeat("x", maxCommandFileBytes+1), "ok.md": "bounded",
	} {
		if err := os.WriteFile(filepath.Join(cmdDir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commands, warnings := Discover(dir, "")
	if len(commands) != 1 || commands[0].Name != "ok" || len(warnings) != 2 {
		t.Fatalf("commands = %+v, warnings = %v", commands, warnings)
	}
}
