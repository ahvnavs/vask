-- Initial vaskd SQLite schema (WAL mode, append-only events, durable turns & approvals).

CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    applied_at_unix_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    session_id TEXT PRIMARY KEY,
    title TEXT NOT NULL DEFAULT '',
    workspace_root TEXT NOT NULL,
    provider_profile TEXT NOT NULL DEFAULT 'coding',
    model TEXT NOT NULL DEFAULT '',
    approval_policy TEXT NOT NULL DEFAULT 'tiered-default',
    status TEXT NOT NULL DEFAULT 'idle',
    active_turn_id TEXT,
    last_seq INTEGER NOT NULL DEFAULT 0,
    created_at_unix_ms INTEGER NOT NULL,
    updated_at_unix_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS turns (
    turn_id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    op_id TEXT NOT NULL,
    prompt TEXT NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'queued',
    error_code INTEGER,
    error_message TEXT,
    started_at_unix_ms INTEGER,
    completed_at_unix_ms INTEGER,
    created_at_unix_ms INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_turns_session ON turns(session_id, created_at_unix_ms);

CREATE TABLE IF NOT EXISTS events (
    session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    turn_id TEXT,
    op_id TEXT,
    type TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    ts_unix_ms INTEGER NOT NULL,
    PRIMARY KEY (session_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_events_turn ON events(session_id, turn_id);

CREATE TABLE IF NOT EXISTS approvals (
    approval_id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL,
    call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    tier INTEGER NOT NULL,
    summary TEXT NOT NULL,
    command TEXT,
    paths_json TEXT,
    args_json TEXT NOT NULL,
    decision TEXT NOT NULL DEFAULT 'pending',
    scope TEXT,
    note TEXT,
    resolved_by TEXT,
    created_at_unix_ms INTEGER NOT NULL,
    resolved_at_unix_ms INTEGER
);

CREATE INDEX IF NOT EXISTS idx_approvals_session_decision ON approvals(session_id, decision);

CREATE TABLE IF NOT EXISTS snapshots (
    session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    at_seq INTEGER NOT NULL,
    context_blob TEXT NOT NULL,
    policy_grants_json TEXT NOT NULL DEFAULT '{}',
    created_at_unix_ms INTEGER NOT NULL,
    PRIMARY KEY (session_id, at_seq)
);

CREATE TABLE IF NOT EXISTS jobs (
    job_id TEXT PRIMARY KEY,
    cron_expr TEXT,
    next_run_at_unix_ms INTEGER NOT NULL,
    session_template_json TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1
);
