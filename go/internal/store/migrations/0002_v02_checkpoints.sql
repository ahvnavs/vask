-- Turn-level pre-patch file checkpoints for /diff and /rewind.

CREATE TABLE IF NOT EXISTS turn_file_snapshots (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL REFERENCES turns(turn_id) ON DELETE CASCADE,
    seq_order INTEGER NOT NULL,
    path TEXT NOT NULL,
    existed_before INTEGER NOT NULL,
    before_sha256 TEXT,
    before_content TEXT,
    after_existed INTEGER NOT NULL DEFAULT 0,
    after_sha256 TEXT,
    rewound INTEGER NOT NULL DEFAULT 0,
    created_at_unix_ms INTEGER NOT NULL,
    UNIQUE(session_id, turn_id, path)
);

CREATE INDEX IF NOT EXISTS idx_turn_file_snapshots_session_turn
    ON turn_file_snapshots(session_id, turn_id, seq_order);
