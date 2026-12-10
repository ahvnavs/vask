package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateScheduleWorkspace_Sanitization(t *testing.T) {
	if _, err := validateScheduleWorkspace(""); err == nil {
		t.Fatal("expected error for empty workspaceRoot")
	}
	if _, err := validateScheduleWorkspace("/"); err == nil {
		t.Fatal("expected error for filesystem root")
	}
	forbidden := t.TempDir()
	if _, err := validateScheduleWorkspace(forbidden, forbidden); err == nil {
		t.Fatal("expected error for forbidden directory overlap")
	}
	filePath := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := validateScheduleWorkspace(filePath); err == nil {
		t.Fatal("expected error for non-directory workspaceRoot")
	}
	valid := t.TempDir()
	got, err := validateScheduleWorkspace(valid)
	if err != nil {
		t.Fatalf("unexpected error for valid workspaceRoot: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty cleaned path")
	}
}
