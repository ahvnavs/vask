package vault

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultKeyfileDualModeLockUnlockAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	red := NewRedactor()

	v, err := Open(dir, red)
	if err != nil {
		t.Fatalf("Open(fresh): %v", err)
	}
	defer v.Close()

	// Verify directory 0700 and files 0600.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat config dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir mode = %o, want 0700", perm)
	}
	for _, fn := range []string{vaultFileName, keyfileFileName} {
		info, err := os.Stat(filepath.Join(dir, fn))
		if err != nil {
			t.Fatalf("stat %s: %v", fn, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", fn, perm)
		}
	}

	st := v.Status()
	if st.Locked || st.Mode != ModeKeyfile {
		t.Fatalf("unexpected initial status: %+v", st)
	}

	const apiKey = "super-secret-gemini-token-998877"
	if err := v.Set("GEMINI_API_KEY", apiKey); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, ok, err := v.Get("GEMINI_API_KEY")
	if err != nil || !ok || got != apiKey {
		t.Fatalf("Get = (%q, %v, %v), want %q", got, ok, err, apiKey)
	}

	// Reopen in keyfile mode -> auto-unlocks.
	_ = v.Close()
	v2, err := Open(dir, NewRedactor())
	if err != nil {
		t.Fatalf("Open(reopen keyfile): %v", err)
	}
	got2, ok, err := v2.Get("GEMINI_API_KEY")
	if err != nil || !ok || got2 != apiKey {
		t.Fatalf("Get after reopen = (%q, %v, %v)", got2, ok, err)
	}

	// Convert to Argon2id passphrase mode via Lock(passphrase).
	stLocked, err := v2.Lock("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("Lock(passphrase): %v", err)
	}
	if !stLocked.Locked || stLocked.Mode != ModePassphrase {
		t.Fatalf("unexpected locked status: %+v", stLocked)
	}
	if _, err := os.Stat(filepath.Join(dir, keyfileFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected vault.key to be removed in passphrase mode, got err=%v", err)
	}
	if _, _, err := v2.Get("GEMINI_API_KEY"); !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("expected ErrVaultLocked, got %v", err)
	}
	if err := v2.Set("OPENAI_API_KEY", "x"); !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("expected ErrVaultLocked on Set, got %v", err)
	}

	// Wrong passphrase fails.
	if err := v2.Unlock("wrong-passphrase"); !errors.Is(err, ErrInvalidPassphrase) {
		t.Fatalf("expected ErrInvalidPassphrase, got %v", err)
	}

	// Correct passphrase unlocks.
	if err := v2.Unlock("correct-horse-battery-staple"); err != nil {
		t.Fatalf("Unlock(valid): %v", err)
	}
	got3, ok, err := v2.Get("GEMINI_API_KEY")
	if err != nil || !ok || got3 != apiKey {
		t.Fatalf("Get after passphrase unlock = (%q, %v, %v)", got3, ok, err)
	}
	_ = v2.Close()

	// Reopen in passphrase mode using VASK_VAULT_PASSPHRASE and verify env var is scrubbed.
	t.Setenv("VASK_VAULT_PASSPHRASE", "correct-horse-battery-staple")
	v3, err := Open(dir, NewRedactor())
	if err != nil {
		t.Fatalf("Open(VASK_VAULT_PASSPHRASE): %v", err)
	}
	defer v3.Close()
	if _, stillSet := os.LookupEnv("VASK_VAULT_PASSPHRASE"); stillSet {
		t.Fatalf("VASK_VAULT_PASSPHRASE was not scrubbed from process environment")
	}
	if v3.Status().Locked {
		t.Fatalf("expected vault to be unlocked via VASK_VAULT_PASSPHRASE")
	}
	got4, ok, err := v3.Get("GEMINI_API_KEY")
	if err != nil || !ok || got4 != apiKey {
		t.Fatalf("Get after env unlock = (%q, %v, %v)", got4, ok, err)
	}
}

func TestRedactorScrubsVaultSecretsAndPatterns(t *testing.T) {
	red := NewRedactor()
	red.Track("custom-vault-secret-value")

	msg := "auth failed with custom-vault-secret-value and sk-proj-1234567890abcdef1234 and gsk_1234567890abcdef1234 and AIzaSyA1234567890bcdefghijklmnop and Authorization: Bearer mysecrettoken123"
	scrubbed := red.Redact(msg)
	for _, leak := range []string{
		"custom-vault-secret-value",
		"sk-proj-1234567890abcdef1234",
		"gsk_1234567890abcdef1234",
		"AIzaSyA1234567890bcdefghijklmnop",
		"mysecrettoken123",
	} {
		if strings.Contains(scrubbed, leak) {
			t.Fatalf("redacted string still contains %q: %s", leak, scrubbed)
		}
	}

	raw := json.RawMessage(`{"chunk":"token=custom-vault-secret-value","nested":{"err":"Bearer mysecrettoken123"}}`)
	cleanJSON := red.RedactJSON(raw)
	if strings.Contains(string(cleanJSON), "custom-vault-secret-value") || strings.Contains(string(cleanJSON), "mysecrettoken123") {
		t.Fatalf("RedactJSON leaked secret: %s", string(cleanJSON))
	}
	if !json.Valid(cleanJSON) {
		t.Fatalf("RedactJSON produced invalid JSON: %s", string(cleanJSON))
	}
}

func TestVaultRejectsInvalidKDFBeforeDerivingKey(t *testing.T) {
	env := vaultEnvelope{
		Version: 1, Mode: ModePassphrase,
		KDF: &kdfParams{Algo: "argon2id", Time: 0, MemoryKiB: argonMemory, Threads: 0},
	}
	dir := t.TempDir()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, vaultFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, nil); !errors.Is(err, ErrVaultCorrupt) {
		t.Fatalf("open with invalid KDF = %v, want ErrVaultCorrupt", err)
	}
}
