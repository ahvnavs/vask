package daemon

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
	"github.com/vask-ai/vask/internal/vault"
)

const (
	maxRAGIndexedFiles   = 2000
	maxRAGFileBytes      = 256 * 1024
	ragChunkLines        = 60
	ragChunkOverlapLines = 10
	ragMaxChunkBytes     = 4096
)

var ragIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	".venv":        true,
	"venv":         true,
	"__pycache__":  true,
	".next":        true,
	".cache":       true,
	"coverage":     true,
}

var ragIgnoredFiles = map[string]bool{
	"go.sum":            true,
	"cargo.lock":        true,
	"package-lock.json": true,
	"yarn.lock":         true,
	"pnpm-lock.yaml":    true,
}

var ragBinaryExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".ico": true,
	".pdf": true, ".zip": true, ".tar": true, ".gz": true, ".xz": true, ".7z": true,
	".exe": true, ".dll": true, ".so": true, ".dylib": true, ".a": true, ".o": true,
	".wasm": true, ".db": true, ".sqlite": true, ".sqlite3": true, ".bin": true,
	".mp3": true, ".wav": true, ".mp4": true, ".mov": true, ".ttf": true, ".woff2": true,
}

type ragFileReader interface {
	FSList(context.Context, ipc.FSListParams) (*ipc.FSListResult, error)
	FSRead(context.Context, ipc.FSReadParams) (*ipc.FSReadResult, error)
}

// indexWorkspaceWithRunner scans workspaceRoot strictly via vask-runner (fs.list + fs.read),
// redacts any detected secrets before persistence, and incrementally updates the SQLite FTS5 index.
func indexWorkspaceWithRunner(
	ctx context.Context,
	runner ragFileReader,
	st *store.Store,
	redactor *vault.Redactor,
	workspaceRoot string,
	force bool,
) (*ipc.WorkspaceIndexResult, error) {
	start := time.Now()
	canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)
	if canonWS == "" {
		canonWS = workspaceRoot
	}

	digest, err := workspaceIgnoreDigest(ctx, runner)
	if err != nil {
		return nil, err
	}
	candidates, skipped, complete, err := collectIndexableFiles(ctx, runner, digest)
	if err != nil {
		return nil, err
	}

	existingHashes, err := st.ListWorkspaceFileHashes(ctx, canonWS)
	if err != nil {
		return nil, err
	}

	present := make(map[string]bool, len(candidates))
	for _, p := range candidates {
		present[p] = true
	}

	var removed []string
	prior, err := st.GetWorkspaceIndexMeta(ctx, canonWS)
	if err != nil {
		return nil, err
	}
	// Never retain hidden stale rows after a policy change, even on a partial scan.
	if complete || prior.IgnoreDigest != digest {
		for oldPath := range existingHashes {
			if !present[oldPath] {
				removed = append(removed, oldPath)
			}
		}
	}

	var updated []store.WorkspaceFileChunks
	unchanged := 0
	chunksIndexed := 0

	maxRead := maxRAGFileBytes
	for _, relPath := range candidates {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, rerr := runner.FSRead(readCtx, ipc.FSReadParams{
			Path:     relPath,
			MaxBytes: &maxRead,
		})
		cancel()
		if rerr != nil || res == nil || res.Truncated {
			if existingHashes[relPath] != "" {
				removed = append(removed, relPath)
			}
			skipped++
			continue
		}
		if !force && existingHashes[relPath] != "" && existingHashes[relPath] == res.SHA256 {
			unchanged++
			continue
		}
		content := res.Content
		if redactor != nil {
			content = redactor.Redact(content)
		}
		chunks := chunkFileContent(content)
		if len(chunks) == 0 {
			if existingHashes[relPath] != "" {
				removed = append(removed, relPath)
			}
			skipped++
			continue
		}
		lang := detectLanguage(relPath)
		chunksIndexed += len(chunks)
		updated = append(updated, store.WorkspaceFileChunks{
			Path:      relPath,
			SHA256:    res.SHA256,
			SizeBytes: int64(len(content)),
			Language:  lang,
			Chunks:    chunks,
		})
	}

	sort.Strings(removed)
	current, err := workspaceIgnoreDigest(ctx, runner)
	if err != nil {
		return nil, err
	}
	if current != digest {
		return nil, errors.New(".vaskignore changed during indexing, retry")
	}
	meta, err := st.ApplyFilteredIndexDiff(ctx, canonWS, removed, updated, digest)
	if err != nil {
		return nil, err
	}

	return &ipc.WorkspaceIndexResult{
		WorkspaceRoot:   canonWS,
		FilesIndexed:    len(updated),
		FilesUnchanged:  unchanged,
		FilesRemoved:    len(removed),
		ChunksIndexed:   meta.ChunkCount,
		SkippedFiles:    skipped,
		DurationMs:      time.Since(start).Milliseconds(),
		IndexedAtUnixMs: meta.IndexedAtUnixMs,
	}, nil
}

func workspaceIgnoreDigest(ctx context.Context, runner ragFileReader) (string, error) {
	one := 1
	listing, err := runner.FSList(ctx, ipc.FSListParams{Path: ".", RespectVaskignore: true, Depth: &one, MaxEntries: &one})
	if err != nil {
		return "", err
	}
	if listing == nil {
		return "", errors.New("missing workspace listing")
	}
	if listing.IgnoreDigest == "" {
		return "", errors.New("update vask-runner for .vaskignore support")
	}
	return listing.IgnoreDigest, nil
}

func collectIndexableFiles(ctx context.Context, runner ragFileReader, digest string) (files []string, skipped int, complete bool, err error) {
	queue := []string{"."}
	seenDirs := map[string]bool{".": true}
	seenFiles := make(map[string]bool)
	complete = true

	for len(queue) > 0 && len(files) < maxRAGIndexedFiles {
		dir := queue[0]
		queue = queue[1:]

		depth := 4
		maxEntries := 2000
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		res, lerr := runner.FSList(callCtx, ipc.FSListParams{
			Path: dir, RespectVaskignore: true,
			Depth:      &depth,
			MaxEntries: &maxEntries,
		})
		cancel()
		if lerr == nil && res != nil && res.Truncated {
			// Fall back to shallow listing so nested subdirectories don't crowd out siblings.
			shallowDepth := 1
			shallowCtx, shallowCancel := context.WithTimeout(ctx, 10*time.Second)
			if sres, serr := runner.FSList(shallowCtx, ipc.FSListParams{
				Path: dir, RespectVaskignore: true,
				Depth:      &shallowDepth,
				MaxEntries: &maxEntries,
			}); serr == nil && sres != nil {
				res = sres
				depth = shallowDepth
			}
			shallowCancel()
			if res.Truncated {
				skipped++
				complete = false
			}
		}
		if lerr == nil && res != nil && res.IgnoreDigest != digest {
			return nil, skipped, false, errors.New(".vaskignore changed during scan")
		}
		if lerr != nil || res == nil {
			if dir == "." {
				if lerr == nil {
					lerr = errors.New("runner returned an empty directory listing")
				}
				return nil, skipped, false, lerr
			}
			complete = false
			skipped++
			continue
		}

		// Track deepest directory levels at depth==4 in case workspace is deeper than 4 levels.
		for _, ent := range res.Entries {
			if strings.TrimSpace(ent.Path) != ent.Path {
				continue
			}
			rel := path.Clean(filepath.ToSlash(ent.Path))
			if rel == "" || rel == "." {
				continue
			}
			if shouldSkipRAGPath(rel) {
				if ent.Kind == "file" {
					skipped++
				}
				continue
			}
			if ent.Kind == "dir" {
				// Count path segments relative to dir; if depth == 4 from dir, enqueue for further BFS.
				relFromDir := rel
				if dir != "." && strings.HasPrefix(rel, dir+"/") {
					relFromDir = strings.TrimPrefix(rel, dir+"/")
				}
				if strings.Count(relFromDir, "/")+1 >= depth && !seenDirs[rel] {
					seenDirs[rel] = true
					queue = append(queue, rel)
				}
				continue
			}
			if ent.Kind != "file" {
				continue
			}
			if ent.Size != nil && (*ent.Size == 0 || *ent.Size > maxRAGFileBytes) {
				skipped++
				continue
			}
			if ragBinaryExts[strings.ToLower(path.Ext(rel))] || ragIgnoredFiles[strings.ToLower(path.Base(rel))] {
				skipped++
				continue
			}
			if !seenFiles[rel] {
				seenFiles[rel] = true
				files = append(files, rel)
				if len(files) >= maxRAGIndexedFiles {
					break
				}
			}
		}
	}

	sort.Strings(files)
	return files, skipped, complete && len(files) < maxRAGIndexedFiles, nil
}

func shouldSkipRAGPath(rel string) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if ragIgnoredDirs[part] {
			return true
		}
	}
	return false
}

func chunkFileContent(content string) []store.WorkspaceChunkInput {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	var chunks []store.WorkspaceChunkInput

	step := ragChunkLines - ragChunkOverlapLines
	if step < 1 {
		step = ragChunkLines
	}

	for start := 0; start < len(lines); {
		end := start + ragChunkLines
		if end > len(lines) {
			end = len(lines)
		} else {
			// Snap to a symbol boundary within the second half of the window when available.
			minSplit := start + ragChunkLines/2
			if minSplit < start+4 {
				minSplit = start + 4
			}
			for idx := end - 1; idx >= minSplit; idx-- {
				if isSymbolBoundaryLine(lines[idx]) {
					end = idx
					break
				}
			}
		}
		block := strings.TrimSpace(strings.Join(lines[start:end], "\n"))
		if block != "" {
			if len(block) > ragMaxChunkBytes {
				block = truncateUTF8(block, ragMaxChunkBytes)
			}
			chunks = append(chunks, store.WorkspaceChunkInput{
				StartLine: start + 1,
				EndLine:   end,
				Content:   block,
			})
		}
		if end == len(lines) {
			break
		}
		next := end - ragChunkOverlapLines
		if next <= start {
			next = end
		}
		start = next
	}
	return chunks
}

var symbolBoundaryPrefixes = []string{
	"fn ", "pub fn ", "async fn ", "pub async fn ",
	"impl ", "struct ", "pub struct ", "enum ", "pub enum ", "trait ", "pub trait ",
	"export function ", "export async function ", "function ", "async function ",
	"export class ", "class ", "export interface ", "interface ",
	"def ", "async def ",
	// Go
	"func ", "type ",
	// C / C++
	"union ", "namespace ", "typedef ",
	"template<", "template <",
	"enum class ", "enum struct ",
	`extern "C"`,
	// Java / Kotlin
	"record ", "@interface ",
	"fun ", "object ", "companion object",
}

// Java/Kotlin modifiers that may precede a keyword in symbolBoundaryPrefixes.
var symbolModifierPrefixes = []string{
	"public ", "private ", "protected ", "internal ",
	"static ", "final ", "abstract ", "open ", "sealed ",
	"data ", "inline ", "suspend ", "override ", "operator ", "infix ",
}

func isSymbolBoundaryLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if hasSymbolPrefix(trimmed) {
		return true
	}
	// Strip leading modifiers, then retry (e.g. "public static final class Foo").
	rest := trimmed
	for {
		stripped := false
		for _, m := range symbolModifierPrefixes {
			if strings.HasPrefix(rest, m) {
				rest = strings.TrimLeft(rest[len(m):], " \t")
				stripped = true
				break
			}
		}
		if !stripped {
			return false
		}
		if hasSymbolPrefix(rest) {
			return true
		}
	}
}

func hasSymbolPrefix(s string) bool {
	for _, p := range symbolBoundaryPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func detectLanguage(relPath string) string {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx":
		return "cpp"
	case ".java":
		return "java"
	case ".kt", ".kts":
		return "kotlin"
	case ".go":
		return "go"
	case ".rs":
		return "rust"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx", ".mjs":
		return "javascript"
	case ".py":
		return "python"
	case ".md", ".mdx":
		return "markdown"
	case ".toml":
		return "toml"
	case ".yaml", ".yml":
		return "yaml"
	case ".json":
		return "json"
	case ".sql":
		return "sql"
	case ".sh", ".bash", ".zsh":
		return "shell"
	case ".html":
		return "html"
	case ".css":
		return "css"
	default:
		return "text"
	}
}

func (d *Daemon) indexWorkspaceRPC(ctx context.Context, params ipc.WorkspaceIndexParams) (*ipc.WorkspaceIndexResult, *ipc.RPCError) {
	wsRoot := strings.TrimSpace(params.WorkspaceRoot)
	if wsRoot == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "workspaceRoot must not be empty")
	}
	runner, _, _, err := d.runners.Acquire(ctx, wsRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeSandboxUnavailable, err.Error())
	}
	canonWS := config.CanonicalWorkspaceRoot(wsRoot)
	if canonWS == "" {
		canonWS = wsRoot
	}
	unlock := d.acquireWorkspaceRAGLock(canonWS)
	defer unlock()

	res, err := indexWorkspaceWithRunner(ctx, runner, d.store, d.redactor, canonWS, params.Force)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	return res, nil
}

func (d *Daemon) searchWorkspaceRAGRPC(ctx context.Context, params ipc.WorkspaceRAGSearchParams) (*ipc.WorkspaceRAGSearchResult, *ipc.RPCError) {
	wsRoot := strings.TrimSpace(params.WorkspaceRoot)
	if wsRoot == "" || strings.TrimSpace(params.Query) == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "workspaceRoot and query are required")
	}
	runner, _, _, err := d.runners.Acquire(ctx, wsRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeSandboxUnavailable, err.Error())
	}
	return d.searchWorkspaceRAGWithRunner(ctx, runner, params)
}

func (d *Daemon) searchWorkspaceRAGWithRunner(ctx context.Context, runner *ipc.RunnerClient, params ipc.WorkspaceRAGSearchParams) (*ipc.WorkspaceRAGSearchResult, *ipc.RPCError) {
	canonWS := config.CanonicalWorkspaceRoot(params.WorkspaceRoot)
	if canonWS == "" {
		canonWS = params.WorkspaceRoot
	}
	unlock := d.acquireWorkspaceRAGLock(canonWS)
	defer unlock()
	meta, err := d.store.GetWorkspaceIndexMeta(ctx, canonWS)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	autoIndexed := false
	if runner == nil {
		return nil, ipc.NewRPCError(ipc.CodeSandboxUnavailable, "runner required to check .vaskignore")
	}
	digest, err := workspaceIgnoreDigest(ctx, runner)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	if meta.IndexedAtUnixMs == 0 || digest != meta.IgnoreDigest {
		if _, err = indexWorkspaceWithRunner(ctx, runner, d.store, d.redactor, canonWS, false); err != nil {
			return nil, ipc.NewRPCError(ipc.CodeInternalError, "auto-index workspace: "+err.Error())
		}
		autoIndexed = true
	}
	hits, err := d.store.SearchWorkspaceRAG(ctx, canonWS, params.Query, params.PathPrefix, params.Limit)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	outHits := make([]ipc.WorkspaceRAGHit, len(hits))
	for i, h := range hits {
		snippet := h.Snippet
		content := h.Content
		if d.redactor != nil {
			snippet = d.redactor.Redact(snippet)
			content = d.redactor.Redact(content)
		}
		outHits[i] = ipc.WorkspaceRAGHit{
			Path:      h.Path,
			StartLine: h.StartLine,
			EndLine:   h.EndLine,
			Language:  h.Language,
			Score:     h.Score,
			Snippet:   snippet,
			Content:   content,
		}
	}

	return &ipc.WorkspaceRAGSearchResult{
		WorkspaceRoot: canonWS,
		Query:         params.Query,
		AutoIndexed:   autoIndexed,
		Hits:          outHits,
	}, nil
}
