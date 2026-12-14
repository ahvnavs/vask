package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

func TestDaemonSocketPathIsNotDeletedOrParentPermissionsChanged(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "socket")
	if err := os.WriteFile(sock, []byte("keep this file"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := New(t.Context(), Config{SocketPath: sock, DataDir: t.TempDir(), ConfigDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ListenAndServe(); err == nil {
		t.Fatal("expected daemon to reject a regular file at its socket path")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(sock); err != nil || string(got) != "keep this file" {
		t.Fatalf("socket path bytes = %q, %v", got, err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("existing socket parent was changed: %v, %v", info, err)
	}
}

func TestQuotedWorkspaceMentions(t *testing.T) {
	got := ExtractContextMentions(`Review @"notes/build plan.md", @src/ and @"path\"with quote.txt". a@host`)
	want := []contextMention{
		{Path: "notes/build plan.md", Explicit: true},
		{Path: "src", IsDirHint: true, Explicit: true},
		{Path: "path\"with quote.txt", Explicit: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mentions = %+v, want %+v", got, want)
	}
}

func TestCronSkipsMissingHourAndFindsLeapDayAcrossCentury(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		expr        string
		after, want time.Time
	}{
		{"30 3 * * *", time.Date(2026, 3, 8, 1, 55, 0, 0, ny), time.Date(2026, 3, 8, 3, 30, 0, 0, ny)},
		{"0 0 29 2 *", time.Date(2096, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2104, 2, 29, 0, 0, 0, 0, time.UTC)},
	} {
		spec, err := ParseScheduleExpr(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan time.Time, 1)
		go func() { result <- spec.Next(tc.after) }()
		select {
		case got := <-result:
			if !got.Equal(tc.want) {
				t.Errorf("Next(%q, %v) = %v, want %v", tc.expr, tc.after, got, tc.want)
			}
		case <-time.After(time.Second):
			t.Fatalf("Next(%q, %v) did not advance", tc.expr, tc.after)
		}
	}
}

type ragAuditReader struct {
	partial bool
	content string
}

func (r ragAuditReader) FSList(_ context.Context, p ipc.FSListParams) (*ipc.FSListResult, error) {
	if p.Path != "." {
		return nil, errors.New("temporarily unreadable directory")
	}
	if r.partial {
		return &ipc.FSListResult{IgnoreDigest: "test", Entries: []ipc.FSListEntry{{Path: "note.go", Kind: "file"}}, Truncated: true}, nil
	}
	return &ipc.FSListResult{IgnoreDigest: "test", Entries: []ipc.FSListEntry{{Path: "note.go", Kind: "file"}}}, nil
}

func (r ragAuditReader) FSRead(context.Context, ipc.FSReadParams) (*ipc.FSReadResult, error) {
	return &ipc.FSReadResult{Content: r.content, SHA256: "changed"}, nil
}

func TestRAGReindexRemovesEmptyContentAndPreservesUnscannedPaths(t *testing.T) {
	ctx := t.Context()
	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	known := []store.WorkspaceFileChunks{
		{Path: "note.go", SHA256: "old", Chunks: []store.WorkspaceChunkInput{{StartLine: 1, EndLine: 1, Content: "vanishedcontent"}}},
		{Path: "other.go", SHA256: "old", Chunks: []store.WorkspaceChunkInput{{StartLine: 1, EndLine: 1, Content: "retainedcontent"}}},
	}
	if _, err := st.ApplyFilteredIndexDiff(ctx, ws, nil, known, "test"); err != nil {
		t.Fatal(err)
	}
	result, err := indexWorkspaceWithRunner(ctx, ragAuditReader{partial: true, content: "  \n"}, st, nil, ws, false)
	if err != nil || result.FilesRemoved != 1 {
		t.Fatalf("partial index result = %+v, %v", result, err)
	}
	for query, count := range map[string]int{"vanishedcontent": 0, "retainedcontent": 1} {
		hits, err := st.SearchWorkspaceRAG(ctx, ws, query, "", 8)
		if err != nil || len(hits) != count {
			t.Fatalf("search %q: %+v, %v", query, hits, err)
		}
	}
	result, err = indexWorkspaceWithRunner(ctx, ragAuditReader{content: "freshcontent"}, st, nil, ws, false)
	if err != nil || result.FilesRemoved != 1 || result.FilesIndexed != 1 {
		t.Fatalf("complete index result = %+v, %v", result, err)
	}
}

func TestScopedRewindRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../file", "/file", ".git/config", "alias", "alias/file", "a/../file", "a\\file"} {
		if validateRewindPath(root, name) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if err := validateRewindPath(root, "src/deleted.go"); err != nil {
		t.Fatal(err)
	}
}
