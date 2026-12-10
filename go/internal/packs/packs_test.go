package packs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vask-ai/vask/internal/commands"
	"github.com/vask-ai/vask/internal/config"
)

func TestCatalogAndInstallPacks(t *testing.T) {
	catalog := Catalog()
	wantPacks := []string{"browser", "db", "git-dev", "inference", "k8s", "media", "mlops", "rag"}
	if len(catalog) != len(wantPacks) {
		t.Fatalf("expected %d packs, got %d", len(wantPacks), len(catalog))
	}
	for i, want := range wantPacks {
		if catalog[i].Name != want {
			t.Fatalf("catalog[%d] = %q, want %q", i, catalog[i].Name, want)
		}
		for _, c := range catalog[i].Commands {
			if commands.IsBuiltinSlashCommand(c.Name) {
				t.Fatalf("pack %q command %q shadows built-in slash command", catalog[i].Name, c.Name)
			}
		}
	}

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "usercfg")

	res, err := Install(cfgDir, "git-dev", InstallOptions{})
	if err != nil {
		t.Fatalf("Install(git-dev): %v", err)
	}
	if res.Pack != "git-dev" {
		t.Fatalf("unexpected Pack: %q", res.Pack)
	}

	// Verify MCP server was written cleanly to user vask.toml (and github requires vault:GITHUB_TOKEN so disabled until set).
	cfg, err := config.Load(cfgDir, "", config.CLIOverrides{})
	if err != nil {
		t.Fatalf("config.Load after pack install: %v", err)
	}
	ghSrv, ok := cfg.MCPServers["github"]
	if !ok {
		t.Fatalf("expected github MCP server in user vask.toml, got %+v", cfg.MCPServers)
	}
	if ghSrv.Source != config.MCPSourceUser || !ghSrv.Trusted {
		t.Fatalf("expected user-trusted github server entry, got %+v", ghSrv)
	}
	if ghSrv.Enabled {
		t.Fatalf("expected github MCP server disabled until GITHUB_TOKEN secret is set")
	}

	// Verify slash commands installed into <cfgDir>/commands/*.md and discoverable via commands.Discover.
	reviewPath := filepath.Join(cfgDir, "commands", "review.md")
	if _, err := os.Stat(reviewPath); err != nil {
		t.Fatalf("expected %s to exist: %v", reviewPath, err)
	}
	discovered, warnings := commands.Discover(cfgDir, "")
	if len(warnings) > 0 {
		t.Fatalf("unexpected warnings discovering pack commands: %v", warnings)
	}
	if len(discovered) < 4 {
		t.Fatalf("expected >=4 git-dev commands discovered, got %d", len(discovered))
	}

	// Installing again without --overwrite skips existing command files cleanly.
	res2, err := Install(cfgDir, "git-dev", InstallOptions{})
	if err != nil {
		t.Fatalf("second Install(git-dev): %v", err)
	}
	for _, c := range res2.Commands {
		if c.Status != "skipped_existing" {
			t.Fatalf("expected skipped_existing on second install, got %+v", c)
		}
	}

	// Verify rag pack installs templates cleanly.
	if _, err := Install(cfgDir, "rag", InstallOptions{}); err != nil {
		t.Fatalf("Install(rag): %v", err)
	}
	cfg2, err := config.Load(cfgDir, "", config.CLIOverrides{})
	if err != nil {
		t.Fatalf("config.Load after rag install: %v", err)
	}
	if _, ok := cfg2.MCPServers["qdrant"]; !ok {
		t.Fatal("expected qdrant MCP server template installed")
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "commands", "rag-search.md")); err != nil {
		t.Fatalf("expected rag-search.md installed: %v", err)
	}

	// Unknown pack returns clear error.
	if _, err := Install(cfgDir, "nonexistent", InstallOptions{}); err == nil || !strings.Contains(err.Error(), "unknown pack") {
		t.Fatalf("expected unknown pack error, got %v", err)
	}
}

func TestDBPackListInfoAndInstall(t *testing.T) {
	var found bool
	for _, p := range Catalog() {
		if p.Name == "db" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected db pack in Catalog()")
	}

	p, ok := Lookup("db")
	if !ok {
		t.Fatalf("Lookup(db) = false, want true")
	}
	if len(p.Prerequisites) < 4 {
		t.Fatalf("expected >=4 prerequisites on db pack, got %d", len(p.Prerequisites))
	}

	cfgDir := t.TempDir()
	cmdDir := filepath.Join(cfgDir, "commands")
	if err := os.MkdirAll(cmdDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	existingPath := filepath.Join(cmdDir, "sql-explain.md")
	const customContent = "custom user sql-explain\n"
	if err := os.WriteFile(existingPath, []byte(customContent), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	res, err := Install(cfgDir, "db", InstallOptions{})
	if err != nil {
		t.Fatalf("Install(db): %v", err)
	}
	if res.Pack != "db" {
		t.Errorf("Pack = %q, want db", res.Pack)
	}
	if _, err := config.Load(cfgDir, t.TempDir(), config.CLIOverrides{}); err != nil {
		t.Fatalf("config.Load after Install(db): %v", err)
	}

	gotBytes, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(gotBytes) != customContent {
		t.Errorf("existing user command was overwritten: got %q", string(gotBytes))
	}
}

func TestPackOverwriteDoesNotFollowExistingTemplateSymlink(t *testing.T) {
	dir := t.TempDir()
	cmdDir := filepath.Join(dir, "commands")
	if err := os.Mkdir(cmdDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "personal.md")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cmdDir, "review.md")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dir, "git-dev", InstallOptions{OverwriteCommands: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "keep" {
		t.Fatalf("symlink target modified: %q, %v", got, err)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("command was not replaced by a regular file: %v, %v", info, err)
	}
}
