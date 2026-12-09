package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestWorkspaceFTS5IndexIncrementalAndSearch(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "rag.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	ws := "/tmp/my-repo"
	meta, err := s.ApplyWorkspaceIndexDiff(ctx, ws, nil, []WorkspaceFileChunks{
		{
			Path:      "go/internal/daemon/policy.go",
			SHA256:    "sha_policy_1",
			SizeBytes: 240,
			Language:  "go",
			Chunks: []WorkspaceChunkInput{
				{StartLine: 1, EndLine: 20, Content: "func ClassifyToolCall(toolName string) ToolClassification { return TierReadOnly }"},
			},
		},
		{
			Path:      "docs/SECURITY.md",
			SHA256:    "sha_sec_1",
			SizeBytes: 180,
			Language:  "markdown",
			Chunks: []WorkspaceChunkInput{
				{StartLine: 1, EndLine: 15, Content: "Landlock and seccomp-bpf isolate every sandboxed exec_run child process."},
			},
		},
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceIndexDiff: %v", err)
	}
	if meta.FileCount != 2 || meta.ChunkCount != 2 {
		t.Fatalf("unexpected meta after initial index: %+v", meta)
	}

	hashes, err := s.ListWorkspaceFileHashes(ctx, ws)
	if err != nil {
		t.Fatalf("ListWorkspaceFileHashes: %v", err)
	}
	if hashes["go/internal/daemon/policy.go"] != "sha_policy_1" {
		t.Fatalf("unexpected hashes: %+v", hashes)
	}

	// Search using BM25 + pathPrefix + special characters that would break raw FTS5 syntax.
	hits, err := s.SearchWorkspaceRAG(ctx, ws, "ClassifyToolCall", "", 5)
	if err != nil {
		t.Fatalf("SearchWorkspaceRAG: %v", err)
	}
	if len(hits) != 1 || hits[0].Path != "go/internal/daemon/policy.go" {
		t.Fatalf("unexpected RAG hits: %+v", hits)
	}

	hitsPref, err := s.SearchWorkspaceRAG(ctx, ws, "seccomp-bpf AND (exec_run)", "docs", 5)
	if err != nil {
		t.Fatalf("SearchWorkspaceRAG special chars: %v", err)
	}
	if len(hitsPref) != 1 || hitsPref[0].Path != "docs/SECURITY.md" {
		t.Fatalf("unexpected filtered RAG hits: %+v", hitsPref)
	}

	// Remove docs/SECURITY.md and update policy.go.
	meta2, err := s.ApplyWorkspaceIndexDiff(ctx, ws, []string{"docs/SECURITY.md"}, []WorkspaceFileChunks{
		{
			Path:      "go/internal/daemon/policy.go",
			SHA256:    "sha_policy_2",
			SizeBytes: 260,
			Language:  "go",
			Chunks: []WorkspaceChunkInput{
				{StartLine: 1, EndLine: 25, Content: "func ClassifyToolCallForMode(mode string) { /* updated */ }"},
			},
		},
	})
	if err != nil {
		t.Fatalf("ApplyWorkspaceIndexDiff update/remove: %v", err)
	}
	if meta2.FileCount != 1 || meta2.ChunkCount != 1 {
		t.Fatalf("unexpected meta after removal/update: %+v", meta2)
	}

	removedHits, err := s.SearchWorkspaceRAG(ctx, ws, "seccomp", "", 5)
	if err != nil {
		t.Fatalf("SearchWorkspaceRAG after delete: %v", err)
	}
	if len(removedHits) != 0 {
		t.Fatalf("expected deleted file removed from FTS5 index, got %+v", removedHits)
	}
}
