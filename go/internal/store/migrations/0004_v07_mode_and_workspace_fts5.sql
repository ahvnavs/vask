-- v0.7: agent execution mode per session and per-workspace SQLite FTS5 RAG index.

ALTER TABLE sessions ADD COLUMN mode TEXT NOT NULL DEFAULT 'code';

CREATE TABLE IF NOT EXISTS workspace_index_meta (
    workspace_root TEXT PRIMARY KEY,
    file_count INTEGER NOT NULL DEFAULT 0,
    chunk_count INTEGER NOT NULL DEFAULT 0,
    indexed_at_unix_ms INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS workspace_files (
    workspace_root TEXT NOT NULL,
    path TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL,
    language TEXT NOT NULL DEFAULT '',
    indexed_at_unix_ms INTEGER NOT NULL,
    PRIMARY KEY (workspace_root, path)
);

CREATE TABLE IF NOT EXISTS workspace_chunks (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    workspace_root TEXT NOT NULL,
    path TEXT NOT NULL,
    start_line INTEGER NOT NULL,
    end_line INTEGER NOT NULL,
    sha256 TEXT NOT NULL,
    language TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_workspace_chunks_ws_path
    ON workspace_chunks(workspace_root, path);

CREATE VIRTUAL TABLE IF NOT EXISTS workspace_chunks_fts USING fts5(
    workspace_root UNINDEXED,
    path,
    content,
    content='workspace_chunks',
    content_rowid='id',
    tokenize='unicode61'
);

CREATE TRIGGER IF NOT EXISTS trg_workspace_chunks_ai AFTER INSERT ON workspace_chunks BEGIN
    INSERT INTO workspace_chunks_fts(rowid, workspace_root, path, content)
    VALUES (new.id, new.workspace_root, new.path, new.content);
END;

CREATE TRIGGER IF NOT EXISTS trg_workspace_chunks_ad AFTER DELETE ON workspace_chunks BEGIN
    INSERT INTO workspace_chunks_fts(workspace_chunks_fts, rowid, workspace_root, path, content)
    VALUES ('delete', old.id, old.workspace_root, old.path, old.content);
END;

CREATE TRIGGER IF NOT EXISTS trg_workspace_chunks_au AFTER UPDATE ON workspace_chunks BEGIN
    INSERT INTO workspace_chunks_fts(workspace_chunks_fts, rowid, workspace_root, path, content)
    VALUES ('delete', old.id, old.workspace_root, old.path, old.content);
    INSERT INTO workspace_chunks_fts(rowid, workspace_root, path, content)
    VALUES (new.id, new.workspace_root, new.path, new.content);
END;
