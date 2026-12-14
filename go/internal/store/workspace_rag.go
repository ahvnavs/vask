package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode"
)

// WorkspaceIndexMeta summarizes the stored FTS5 index for a workspace.
type WorkspaceIndexMeta struct {
	IgnoreDigest    string
	WorkspaceRoot   string
	FileCount       int
	ChunkCount      int
	IndexedAtUnixMs int64
}

// WorkspaceFileChunks describes a single indexed workspace file and its line-bounded chunks.
type WorkspaceFileChunks struct {
	Path      string
	SHA256    string
	SizeBytes int64
	Language  string
	Chunks    []WorkspaceChunkInput
}

// WorkspaceChunkInput represents one chunk of text/code to store in SQLite FTS5.
type WorkspaceChunkInput struct {
	StartLine int
	EndLine   int
	Content   string
}

// WorkspaceRAGHit represents one ranked FTS5 search hit.
type WorkspaceRAGHit struct {
	Path      string  `json:"path"`
	StartLine int     `json:"startLine"`
	EndLine   int     `json:"endLine"`
	Language  string  `json:"language"`
	Score     float64 `json:"score"`
	Snippet   string  `json:"snippet"`
	Content   string  `json:"content"`
}

// GetWorkspaceIndexMeta returns stored index metadata for workspaceRoot (zero value if unindexed).
func (s *Store) GetWorkspaceIndexMeta(ctx context.Context, workspaceRoot string) (WorkspaceIndexMeta, error) {
	row := s.readerDB.QueryRowContext(ctx, `
		SELECT workspace_root, file_count, chunk_count, indexed_at_unix_ms, ignore_digest
		FROM workspace_index_meta
		WHERE workspace_root = ?`, workspaceRoot)
	var meta WorkspaceIndexMeta
	err := row.Scan(&meta.WorkspaceRoot, &meta.FileCount, &meta.ChunkCount, &meta.IndexedAtUnixMs, &meta.IgnoreDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkspaceIndexMeta{WorkspaceRoot: workspaceRoot}, nil
	}
	if err != nil {
		return WorkspaceIndexMeta{}, err
	}
	return meta, nil
}

// ListWorkspaceFileHashes returns path -> sha256 for all currently indexed files in workspaceRoot.
func (s *Store) ListWorkspaceFileHashes(ctx context.Context, workspaceRoot string) (map[string]string, error) {
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT path, sha256 FROM workspace_files WHERE workspace_root = ?`, workspaceRoot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var p, sha string
		if err := rows.Scan(&p, &sha); err != nil {
			return nil, err
		}
		out[p] = sha
	}
	return out, rows.Err()
}

// ApplyWorkspaceIndexDiff atomically removes deleted files, upserts changed/new file chunks,
// and updates workspace_index_meta inside a single serialized WAL transaction.
func (s *Store) ApplyWorkspaceIndexDiff(
	ctx context.Context,
	workspaceRoot string,
	removedPaths []string,
	updatedFiles []WorkspaceFileChunks,
) (WorkspaceIndexMeta, error) {
	return s.ApplyFilteredIndexDiff(ctx, workspaceRoot, removedPaths, updatedFiles, "")
}

// ApplyFilteredIndexDiff commits the rule digest and visible files together.
func (s *Store) ApplyFilteredIndexDiff(ctx context.Context, workspaceRoot string, removedPaths []string, updatedFiles []WorkspaceFileChunks, digest string) (WorkspaceIndexMeta, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return WorkspaceIndexMeta{}, errors.New("workspaceRoot must not be empty")
	}
	now := time.Now().UnixMilli()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return WorkspaceIndexMeta{}, err
	}
	defer func() { _ = tx.Rollback() }()

	delChunksStmt, err := tx.PrepareContext(ctx, `DELETE FROM workspace_chunks WHERE workspace_root = ? AND path = ?`)
	if err != nil {
		return WorkspaceIndexMeta{}, err
	}
	defer delChunksStmt.Close()

	delFileStmt, err := tx.PrepareContext(ctx, `DELETE FROM workspace_files WHERE workspace_root = ? AND path = ?`)
	if err != nil {
		return WorkspaceIndexMeta{}, err
	}
	defer delFileStmt.Close()

	for _, p := range removedPaths {
		if _, err := delChunksStmt.ExecContext(ctx, workspaceRoot, p); err != nil {
			return WorkspaceIndexMeta{}, fmt.Errorf("delete chunks for %q: %w", p, err)
		}
		if _, err := delFileStmt.ExecContext(ctx, workspaceRoot, p); err != nil {
			return WorkspaceIndexMeta{}, fmt.Errorf("delete file row for %q: %w", p, err)
		}
	}

	upsertFileStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO workspace_files (workspace_root, path, sha256, size_bytes, language, indexed_at_unix_ms)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(workspace_root, path) DO UPDATE SET
			sha256 = excluded.sha256,
			size_bytes = excluded.size_bytes,
			language = excluded.language,
			indexed_at_unix_ms = excluded.indexed_at_unix_ms`)
	if err != nil {
		return WorkspaceIndexMeta{}, err
	}
	defer upsertFileStmt.Close()

	insChunkStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO workspace_chunks (workspace_root, path, start_line, end_line, sha256, language, content)
		VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return WorkspaceIndexMeta{}, err
	}
	defer insChunkStmt.Close()

	for _, f := range updatedFiles {
		if _, err := delChunksStmt.ExecContext(ctx, workspaceRoot, f.Path); err != nil {
			return WorkspaceIndexMeta{}, fmt.Errorf("clear stale chunks for %q: %w", f.Path, err)
		}
		if _, err := upsertFileStmt.ExecContext(ctx, workspaceRoot, f.Path, f.SHA256, f.SizeBytes, f.Language, now); err != nil {
			return WorkspaceIndexMeta{}, fmt.Errorf("upsert workspace_files %q: %w", f.Path, err)
		}
		for _, ch := range f.Chunks {
			if _, err := insChunkStmt.ExecContext(ctx, workspaceRoot, f.Path, ch.StartLine, ch.EndLine, f.SHA256, f.Language, ch.Content); err != nil {
				return WorkspaceIndexMeta{}, fmt.Errorf("insert chunk for %q: %w", f.Path, err)
			}
		}
	}

	var fileCount, chunkCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_files WHERE workspace_root = ?`, workspaceRoot).Scan(&fileCount); err != nil {
		return WorkspaceIndexMeta{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_chunks WHERE workspace_root = ?`, workspaceRoot).Scan(&chunkCount); err != nil {
		return WorkspaceIndexMeta{}, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO workspace_index_meta (workspace_root, file_count, chunk_count, indexed_at_unix_ms,ignore_digest)
 VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(workspace_root) DO UPDATE SET
			ignore_digest=excluded.ignore_digest,file_count = excluded.file_count,
			chunk_count = excluded.chunk_count,
			indexed_at_unix_ms = excluded.indexed_at_unix_ms`,
		workspaceRoot, fileCount, chunkCount, now, digest,
	); err != nil {
		return WorkspaceIndexMeta{}, fmt.Errorf("update workspace_index_meta: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return WorkspaceIndexMeta{}, err
	}

	return WorkspaceIndexMeta{
		WorkspaceRoot: workspaceRoot, IgnoreDigest: digest,
		FileCount:       fileCount,
		ChunkCount:      chunkCount,
		IndexedAtUnixMs: now,
	}, nil
}

// SearchWorkspaceRAG searches the FTS5 workspace index using BM25 ranking.
// It tries an AND match across query tokens first, falling back to OR if no chunks match all terms.
func (s *Store) SearchWorkspaceRAG(ctx context.Context, workspaceRoot, query, pathPrefix string, limit int) ([]WorkspaceRAGHit, error) {
	if limit <= 0 {
		limit = 8
	} else if limit > 20 {
		limit = 20
	}
	tokens := tokenizeFTSQuery(query)
	if len(tokens) == 0 {
		return []WorkspaceRAGHit{}, nil
	}

	cleanPrefix := strings.TrimSpace(pathPrefix)
	if cleanPrefix != "" {
		cleanPrefix = strings.TrimPrefix(path.Clean(cleanPrefix), "./")
		if cleanPrefix == "." {
			cleanPrefix = ""
		}
	}

	// Prefer conjunctive match when >1 token, then fall back to disjunctive OR.
	if len(tokens) > 1 {
		andExpr := strings.Join(tokens, " AND ")
		hits, err := s.runFTSQuery(ctx, workspaceRoot, andExpr, cleanPrefix, limit)
		if err != nil {
			return nil, err
		}
		if len(hits) > 0 {
			return hits, nil
		}
	}
	orExpr := strings.Join(tokens, " OR ")
	return s.runFTSQuery(ctx, workspaceRoot, orExpr, cleanPrefix, limit)
}

func (s *Store) runFTSQuery(ctx context.Context, workspaceRoot, ftsMatch, pathPrefix string, limit int) ([]WorkspaceRAGHit, error) {
	sqlQuery := `
		SELECT c.path, c.start_line, c.end_line, c.language,
		       bm25(workspace_chunks_fts, 0.0, 2.0, 1.0) AS rank_score,
		       snippet(workspace_chunks_fts, 2, '>>', '<<', '...', 24) AS snip,
		       c.content
		FROM workspace_chunks_fts
		JOIN workspace_chunks c ON c.id = workspace_chunks_fts.rowid
		WHERE workspace_chunks_fts MATCH ?
		  AND c.workspace_root = ?`
	args := []any{ftsMatch, workspaceRoot}
	if pathPrefix != "" {
		sqlQuery += ` AND (c.path = ? OR c.path LIKE ? ESCAPE '\')`
		escaped := escapeSQLLike(pathPrefix)
		args = append(args, pathPrefix, escaped+"/%")
	}
	sqlQuery += ` ORDER BY rank_score ASC, c.path ASC, c.start_line ASC LIMIT ?`
	args = append(args, limit)

	rows, err := s.readerDB.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits := make([]WorkspaceRAGHit, 0)
	for rows.Next() {
		var h WorkspaceRAGHit
		var rawRank float64
		if err := rows.Scan(&h.Path, &h.StartLine, &h.EndLine, &h.Language, &rawRank, &h.Snippet, &h.Content); err != nil {
			return nil, err
		}
		// SQLite FTS5 bm25() returns negative scores where more-negative is a stronger match.
		h.Score = -rawRank
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

func tokenizeFTSQuery(raw string) []string {
	var tokens []string
	var cur strings.Builder
	seen := make(map[string]bool)

	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		lower := strings.ToLower(tok)
		if seen[lower] {
			return
		}
		seen[lower] = true
		// Quote token as FTS5 string literal so reserved words (AND/OR/NOT/NEAR) are safe.
		tokens = append(tokens, `"`+strings.ReplaceAll(tok, `"`, `""`)+`"`)
	}

	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
		if len(tokens) >= 16 {
			break
		}
	}
	flush()
	return tokens
}

func escapeSQLLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
