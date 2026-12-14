package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const (
	// DefaultSubscriberBuffer is the bounded per-subscriber event queue capacity (SPEC-IPC.md).
	DefaultSubscriberBuffer = 256
)

var (
	ErrSessionNotFound  = errors.New("session not found")
	ErrApprovalNotFound = errors.New("approval not found")
	ErrApprovalResolved = errors.New("approval already resolved")
	ErrTurnNotFound     = errors.New("turn not found")
	ErrSubagentNotFound = errors.New("subagent not found")
	ErrScheduleNotFound = errors.New("schedule not found")
	ErrInvalidCursor    = errors.New("afterSeq out of bounds")
	ErrSlowSubscriber   = errors.New("subscriber event buffer overflowed")
)

// Session represents a durable vaskd session row.
type Session struct {
	SessionID       string  `json:"sessionId"`
	Title           string  `json:"title"`
	WorkspaceRoot   string  `json:"workspaceRoot"`
	ProviderProfile string  `json:"providerProfile"`
	Model           string  `json:"model"`
	Mode            string  `json:"mode"`
	ApprovalPolicy  string  `json:"approvalPolicy"`
	UserConfigOnly  bool    `json:"userConfigOnly,omitempty"`
	Status          string  `json:"status"`
	ActiveTurnID    *string `json:"activeTurnId,omitempty"`
	LastSeq         int64   `json:"lastSeq"`
	CreatedAtUnixMs int64   `json:"createdAtUnixMs"`
	UpdatedAtUnixMs int64   `json:"updatedAtUnixMs"`
}

// Event represents an immutable append-only row in the events table.
type Event struct {
	SessionID string          `json:"sessionId"`
	Seq       int64           `json:"seq"`
	TurnID    string          `json:"turnId,omitempty"`
	OpID      string          `json:"opId,omitempty"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	TsUnixMs  int64           `json:"tsUnixMs"`
}

// Turn represents a durable turn record.
type Turn struct {
	TurnID            string  `json:"turnId"`
	SessionID         string  `json:"sessionId"`
	OpID              string  `json:"opId"`
	Prompt            string  `json:"prompt"`
	Model             string  `json:"model"`
	Status            string  `json:"status"`
	ErrorCode         *int    `json:"errorCode,omitempty"`
	ErrorMessage      *string `json:"errorMessage,omitempty"`
	StartedAtUnixMs   *int64  `json:"startedAtUnixMs,omitempty"`
	CompletedAtUnixMs *int64  `json:"completedAtUnixMs,omitempty"`
	CreatedAtUnixMs   int64   `json:"createdAtUnixMs"`
}

// Approval represents a durable approval request and decision record.
type Approval struct {
	ApprovalID       string          `json:"approvalId"`
	SessionID        string          `json:"sessionId"`
	TurnID           string          `json:"turnId"`
	CallID           string          `json:"callId"`
	ToolName         string          `json:"toolName"`
	Tier             int             `json:"tier"`
	Summary          string          `json:"summary"`
	Command          *string         `json:"command,omitempty"`
	Paths            []string        `json:"paths,omitempty"`
	Args             json.RawMessage `json:"args"`
	Decision         string          `json:"decision"`
	Scope            *string         `json:"scope,omitempty"`
	Note             *string         `json:"note,omitempty"`
	ResolvedBy       *string         `json:"resolvedBy,omitempty"`
	CreatedAtUnixMs  int64           `json:"createdAtUnixMs"`
	ResolvedAtUnixMs *int64          `json:"resolvedAtUnixMs,omitempty"`
}

// CreateSessionParams defines parameters for creating a new session.
type CreateSessionParams struct {
	SessionID       string
	Title           string
	WorkspaceRoot   string
	ProviderProfile string
	Model           string
	Mode            string
	ApprovalPolicy  string
	UserConfigOnly  bool
}

// AppendEventInput defines an event to append atomically to a session.
type AppendEventInput struct {
	SessionID    string
	TurnID       string
	OpID         string
	Type         string
	Payload      any
	UpdateStatus *string
	ActiveTurnID *string
	ClearTurnID  bool
}

// Subscription represents a replay snapshot plus bounded live event stream.
type Subscription struct {
	Session          Session
	PendingApprovals []PendingApprovalRecord
	Replay           []Event
	ReplayMaxSeq     int64

	store     *Store
	sessionID string
	ch        chan Event
	droppedCh chan struct{}
	dropOnce  sync.Once
	dropped   atomic.Bool
	closeOnce sync.Once
	closed    atomic.Bool
}

// Events returns the bounded live event channel (events strictly after ReplayMaxSeq may arrive).
func (sub *Subscription) Events() <-chan Event {
	return sub.ch
}

// DroppedSignal is closed if the subscriber falls behind the 256-event buffer.
func (sub *Subscription) DroppedSignal() <-chan struct{} {
	return sub.droppedCh
}

// Dropped reports whether this subscriber overflowed its bounded queue.
func (sub *Subscription) Dropped() bool {
	return sub.dropped.Load()
}

// Close unsubscribes and releases subscription resources.
func (sub *Subscription) Close() {
	sub.closeOnce.Do(func() {
		sub.closed.Store(true)
		sub.store.removeSubscriber(sub.sessionID, sub)
	})
}

func (sub *Subscription) markDropped() {
	sub.dropped.Store(true)
	sub.dropOnce.Do(func() {
		close(sub.droppedCh)
	})
}

// Store wraps pure-Go SQLite (modernc.org/sqlite) with WAL mode, serialized writes,
// embedded migrations, and bounded live event fan-out.
type Store struct {
	writerDB *sql.DB
	readerDB *sql.DB
	writeMu  sync.Mutex

	subMu sync.RWMutex
	subs  map[string]map[*Subscription]struct{}
}

// Open opens (or creates) the SQLite database at dbPath, configures WAL/pragmas,
// and applies any pending embedded SQL migrations.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	if dbPath == "" {
		return nil, errors.New("dbPath must not be empty")
	}
	if dbPath != ":memory:" {
		dir := filepath.Dir(dbPath)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create db directory %q: %w", dir, err)
		}
	}

	writerDSN := buildSQLiteDSN(dbPath, false)
	readerDSN := buildSQLiteDSN(dbPath, true)

	writerDB, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open writer sqlite: %w", err)
	}
	writerDB.SetMaxOpenConns(1)
	writerDB.SetMaxIdleConns(1)

	if err := configureConnection(ctx, writerDB, false); err != nil {
		_ = writerDB.Close()
		return nil, err
	}

	readerDB, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writerDB.Close()
		return nil, fmt.Errorf("open reader sqlite: %w", err)
	}
	readerDB.SetMaxOpenConns(8)
	readerDB.SetMaxIdleConns(4)

	if err := configureConnection(ctx, readerDB, true); err != nil {
		_ = readerDB.Close()
		_ = writerDB.Close()
		return nil, err
	}

	s := &Store{
		writerDB: writerDB,
		readerDB: readerDB,
		subs:     make(map[string]map[*Subscription]struct{}),
	}

	if err := s.migrate(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}

	return s, nil
}

func buildSQLiteDSN(dbPath string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		q.Add("_pragma", "query_only(ON)")
	}
	return "file:" + filepath.ToSlash(dbPath) + "?" + q.Encode()
}

func configureConnection(ctx context.Context, db *sql.DB, readOnly bool) error {
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping sqlite: %w", err)
	}
	pragmas := []string{
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	if !readOnly {
		pragmas = append([]string{
			"PRAGMA journal_mode=WAL;",
			"PRAGMA synchronous=NORMAL;",
		}, pragmas...)
	} else {
		pragmas = append(pragmas, "PRAGMA query_only=ON;")
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("exec %q: %w", p, err)
		}
	}
	return nil
}

// Close closes both reader and writer SQLite pools.
func (s *Store) Close() error {
	s.subMu.Lock()
	for sessionID, set := range s.subs {
		for sub := range set {
			sub.closed.Store(true)
			sub.markDropped()
		}
		delete(s.subs, sessionID)
	}
	s.subMu.Unlock()

	var errs []error
	if s.readerDB != nil {
		if err := s.readerDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.writerDB != nil {
		if err := s.writerDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// JournalMode returns the active SQLite journal_mode (expected "wal").
func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	if err := s.readerDB.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode); err != nil {
		return "", err
	}
	return strings.ToLower(mode), nil
}

type migrationFile struct {
	version int
	name    string
	sql     string
}

func loadEmbeddedMigrations() ([]migrationFile, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	var list []migrationFile
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(entry.Name(), "_", 2)
		if len(parts) < 2 {
			return nil, fmt.Errorf("invalid migration filename %q (expected NNNN_name.sql)", entry.Name())
		}
		ver, err := strconv.Atoi(parts[0])
		if err != nil || ver <= 0 {
			return nil, fmt.Errorf("invalid migration version in %q", entry.Name())
		}
		raw, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", entry.Name(), err)
		}
		list = append(list, migrationFile{
			version: ver,
			name:    entry.Name(),
			sql:     string(raw),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].version < list[j].version
	})
	for i := 1; i < len(list); i++ {
		if list[i].version == list[i-1].version {
			return nil, fmt.Errorf("duplicate migration version %d", list[i].version)
		}
	}
	return list, nil
}

func (s *Store) migrate(ctx context.Context) error {
	migrations, err := loadEmbeddedMigrations()
	if err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.writerDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at_unix_ms INTEGER NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := s.writerDB.QueryContext(ctx, `SELECT version FROM schema_migrations;`)
	if err != nil {
		return fmt.Errorf("query schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if scanErr := rows.Scan(&v); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		applied[v] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		tx, err := s.writerDB.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, applied_at_unix_ms) VALUES (?, ?)`,
			m.version,
			time.Now().UnixMilli(),
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", m.name, err)
		}
	}
	return nil
}

// AppliedMigrations returns sorted applied migration version numbers.
func (s *Store) AppliedMigrations(ctx context.Context) ([]int, error) {
	rows, err := s.readerDB.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version ASC;`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var versions []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}

// NewID generates a collision-resistant prefixed identifier (e.g., ses_..., trn_..., apr_...).
func NewID(prefix string) string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// CreateSession inserts a new session and emits its initial `session.state_changed` event at seq 1.
func (s *Store) CreateSession(ctx context.Context, params CreateSessionParams) (*Session, error) {
	if params.WorkspaceRoot == "" {
		return nil, errors.New("workspaceRoot must not be empty")
	}
	if params.SessionID == "" {
		params.SessionID = NewID("ses")
	}
	if params.ProviderProfile == "" {
		params.ProviderProfile = "coding"
	}
	if params.Mode == "" {
		params.Mode = "code"
	}
	if params.ApprovalPolicy == "" {
		params.ApprovalPolicy = "tiered-default"
	}

	now := time.Now().UnixMilli()
	initialPayload, _ := json.Marshal(map[string]any{
		"from":   "",
		"to":     "idle",
		"reason": "session_created",
	})

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (
			session_id, title, workspace_root, provider_profile, model, mode,
			approval_policy, user_config_only, status, active_turn_id, last_seq, created_at_unix_ms, updated_at_unix_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'idle', NULL, 1, ?, ?)`,
		params.SessionID,
		params.Title,
		params.WorkspaceRoot,
		params.ProviderProfile,
		params.Model,
		params.Mode,
		params.ApprovalPolicy,
		boolToInt(params.UserConfigOnly),
		now,
		now,
	); err != nil {
		return nil, fmt.Errorf("insert session: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO events (session_id, seq, turn_id, op_id, type, payload_json, ts_unix_ms)
		VALUES (?, 1, NULL, NULL, 'session.state_changed', ?, ?)`,
		params.SessionID,
		string(initialPayload),
		now,
	); err != nil {
		return nil, fmt.Errorf("insert initial session event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &Session{
		SessionID:       params.SessionID,
		Title:           params.Title,
		WorkspaceRoot:   params.WorkspaceRoot,
		ProviderProfile: params.ProviderProfile,
		Model:           params.Model,
		Mode:            params.Mode,
		ApprovalPolicy:  params.ApprovalPolicy,
		UserConfigOnly:  params.UserConfigOnly,
		Status:          "idle",
		LastSeq:         1,
		CreatedAtUnixMs: now,
		UpdatedAtUnixMs: now,
	}, nil
}

// GetSession returns metadata for a single session.
func (s *Store) GetSession(ctx context.Context, sessionID string) (*Session, error) {
	row := s.readerDB.QueryRowContext(ctx, `
		SELECT session_id, title, workspace_root, provider_profile, model, mode,
		       approval_policy, user_config_only, status, active_turn_id, last_seq, created_at_unix_ms, updated_at_unix_ms
		FROM sessions WHERE session_id = ?`, sessionID)

	var sess Session
	var activeTurn sql.NullString
	var userCfgOnly int
	err := row.Scan(
		&sess.SessionID,
		&sess.Title,
		&sess.WorkspaceRoot,
		&sess.ProviderProfile,
		&sess.Model,
		&sess.Mode,
		&sess.ApprovalPolicy,
		&userCfgOnly,
		&sess.Status,
		&activeTurn,
		&sess.LastSeq,
		&sess.CreatedAtUnixMs,
		&sess.UpdatedAtUnixMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	sess.UserConfigOnly = userCfgOnly != 0
	if activeTurn.Valid {
		v := activeTurn.String
		sess.ActiveTurnID = &v
	}
	return &sess, nil
}

// ListSessions lists sessions ordered by most recently updated first.
func (s *Store) ListSessions(ctx context.Context, limit int, statusFilter string) ([]Session, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `
		SELECT session_id, title, workspace_root, provider_profile, model, mode,
		       approval_policy, user_config_only, status, active_turn_id, last_seq, created_at_unix_ms, updated_at_unix_ms
		FROM sessions`
	var args []any
	if statusFilter != "" {
		query += ` WHERE status = ?`
		args = append(args, statusFilter)
	}
	query += ` ORDER BY updated_at_unix_ms DESC, session_id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.readerDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sessions := make([]Session, 0)
	for rows.Next() {
		var sess Session
		var activeTurn sql.NullString
		var userCfgOnly int
		if err := rows.Scan(
			&sess.SessionID,
			&sess.Title,
			&sess.WorkspaceRoot,
			&sess.ProviderProfile,
			&sess.Model,
			&sess.Mode,
			&sess.ApprovalPolicy,
			&userCfgOnly,
			&sess.Status,
			&activeTurn,
			&sess.LastSeq,
			&sess.CreatedAtUnixMs,
			&sess.UpdatedAtUnixMs,
		); err != nil {
			return nil, err
		}
		sess.UserConfigOnly = userCfgOnly != 0
		if activeTurn.Valid {
			v := activeTurn.String
			sess.ActiveTurnID = &v
		}
		sessions = append(sessions, sess)
	}
	return sessions, rows.Err()
}

// AppendEvent atomically assigns the next monotonic seq for the session, persists the
// event to SQLite, optionally updates session status/active_turn_id, and fans out
// non-blockingly to subscribed clients.
func (s *Store) AppendEvent(ctx context.Context, in AppendEventInput) (Event, error) {
	if in.SessionID == "" {
		return Event{}, errors.New("sessionId must not be empty")
	}
	if in.Type == "" {
		return Event{}, errors.New("event type must not be empty")
	}

	var rawPayload json.RawMessage
	switch v := in.Payload.(type) {
	case nil:
		rawPayload = json.RawMessage(`{}`)
	case json.RawMessage:
		if len(v) == 0 {
			rawPayload = json.RawMessage(`{}`)
		} else {
			rawPayload = v
		}
	case []byte:
		if len(v) == 0 {
			rawPayload = json.RawMessage(`{}`)
		} else {
			rawPayload = json.RawMessage(v)
		}
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return Event{}, fmt.Errorf("marshal event payload: %w", err)
		}
		rawPayload = b
	}

	now := time.Now().UnixMilli()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var lastSeq int64
	var curStatus string
	var curActiveTurn sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT last_seq, status, active_turn_id FROM sessions WHERE session_id = ?`,
		in.SessionID,
	).Scan(&lastSeq, &curStatus, &curActiveTurn)
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, ErrSessionNotFound
	}
	if err != nil {
		return Event{}, err
	}

	nextSeq := lastSeq + 1
	var turnNull, opNull sql.NullString
	if in.TurnID != "" {
		turnNull = sql.NullString{String: in.TurnID, Valid: true}
	}
	if in.OpID != "" {
		opNull = sql.NullString{String: in.OpID, Valid: true}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO events (session_id, seq, turn_id, op_id, type, payload_json, ts_unix_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.SessionID,
		nextSeq,
		turnNull,
		opNull,
		in.Type,
		string(rawPayload),
		now,
	); err != nil {
		return Event{}, fmt.Errorf("insert event: %w", err)
	}

	newStatus := curStatus
	if in.UpdateStatus != nil {
		newStatus = *in.UpdateStatus
	}
	newActiveTurn := curActiveTurn
	if in.ClearTurnID {
		newActiveTurn = sql.NullString{}
	} else if in.ActiveTurnID != nil {
		newActiveTurn = sql.NullString{String: *in.ActiveTurnID, Valid: *in.ActiveTurnID != ""}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET last_seq = ?, status = ?, active_turn_id = ?, updated_at_unix_ms = ?
		WHERE session_id = ?`,
		nextSeq,
		newStatus,
		newActiveTurn,
		now,
		in.SessionID,
	); err != nil {
		return Event{}, fmt.Errorf("update session last_seq: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Event{}, err
	}

	ev := Event{
		SessionID: in.SessionID,
		Seq:       nextSeq,
		TurnID:    in.TurnID,
		OpID:      in.OpID,
		Type:      in.Type,
		Payload:   rawPayload,
		TsUnixMs:  now,
	}

	s.fanOut(ev)
	return ev, nil
}

func (s *Store) fanOut(ev Event) {
	s.subMu.RLock()
	set := s.subs[ev.SessionID]
	if len(set) == 0 {
		s.subMu.RUnlock()
		return
	}
	var overflowed []*Subscription
	for sub := range set {
		if sub.closed.Load() || sub.dropped.Load() {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			sub.markDropped()
			overflowed = append(overflowed, sub)
		}
	}
	s.subMu.RUnlock()

	if len(overflowed) > 0 {
		s.subMu.Lock()
		if curSet := s.subs[ev.SessionID]; curSet != nil {
			for _, sub := range overflowed {
				delete(curSet, sub)
			}
			if len(curSet) == 0 {
				delete(s.subs, ev.SessionID)
			}
		}
		s.subMu.Unlock()
	}
}

func (s *Store) removeSubscriber(sessionID string, sub *Subscription) {
	s.subMu.Lock()
	if set := s.subs[sessionID]; set != nil {
		delete(set, sub)
		if len(set) == 0 {
			delete(s.subs, sessionID)
		}
	}
	s.subMu.Unlock()
}

// ReplayEvents returns persisted events for sessionID with seq > afterSeq in ascending seq order.
func (s *Store) ReplayEvents(ctx context.Context, sessionID string, afterSeq int64) ([]Event, error) {
	if afterSeq < 0 {
		return nil, ErrInvalidCursor
	}
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if afterSeq > sess.LastSeq {
		return nil, ErrInvalidCursor
	}
	return s.queryEventsAfter(ctx, sessionID, afterSeq)
}

func (s *Store) queryEventsAfter(ctx context.Context, sessionID string, afterSeq int64) ([]Event, error) {
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT session_id, seq, turn_id, op_id, type, payload_json, ts_unix_ms
		FROM events
		WHERE session_id = ? AND seq > ?
		ORDER BY seq ASC`,
		sessionID,
		afterSeq,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var ev Event
		var turnID, opID sql.NullString
		var payloadStr string
		if err := rows.Scan(
			&ev.SessionID,
			&ev.Seq,
			&turnID,
			&opID,
			&ev.Type,
			&payloadStr,
			&ev.TsUnixMs,
		); err != nil {
			return nil, err
		}
		if turnID.Valid {
			ev.TurnID = turnID.String
		}
		if opID.Valid {
			ev.OpID = opID.String
		}
		ev.Payload = json.RawMessage(payloadStr)
		events = append(events, ev)
	}
	return events, rows.Err()
}

// Subscribe atomically registers a live subscriber for sessionID and fetches all
// historical events with seq > afterSeq, guaranteeing zero gaps or duplicates.
func (s *Store) Subscribe(ctx context.Context, sessionID string, afterSeq int64) (*Subscription, error) {
	if afterSeq < 0 {
		return nil, ErrInvalidCursor
	}
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if afterSeq > sess.LastSeq {
		return nil, ErrInvalidCursor
	}

	sub := &Subscription{
		store:        s,
		sessionID:    sessionID,
		ch:           make(chan Event, DefaultSubscriberBuffer),
		droppedCh:    make(chan struct{}),
		ReplayMaxSeq: afterSeq,
	}

	// Register subscriber BEFORE reading replay so any event committed concurrently
	// after the reader snapshot is guaranteed to appear on sub.ch.
	s.subMu.Lock()
	set := s.subs[sessionID]
	if set == nil {
		set = make(map[*Subscription]struct{})
		s.subs[sessionID] = set
	}
	set[sub] = struct{}{}
	s.subMu.Unlock()

	replay, err := s.queryEventsAfter(ctx, sessionID, afterSeq)
	if err != nil {
		sub.Close()
		return nil, err
	}
	pending, err := s.ListPendingApprovalsWithSubagents(ctx, sessionID)
	if err != nil {
		sub.Close()
		return nil, err
	}
	sessLatest, err := s.GetSession(ctx, sessionID)
	if err != nil {
		sub.Close()
		return nil, err
	}

	if len(replay) > 0 {
		sub.ReplayMaxSeq = replay[len(replay)-1].Seq
	}
	sub.Session = *sessLatest
	sub.PendingApprovals = pending
	sub.Replay = replay
	return sub, nil
}

// CreateTurn inserts a new turn record.
func (s *Store) CreateTurn(ctx context.Context, turn Turn) error {
	if turn.TurnID == "" {
		return errors.New("turnId must not be empty")
	}
	if turn.CreatedAtUnixMs == 0 {
		turn.CreatedAtUnixMs = time.Now().UnixMilli()
	}
	if turn.Status == "" {
		turn.Status = "queued"
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writerDB.ExecContext(ctx, `
		INSERT INTO turns (
			turn_id, session_id, op_id, prompt, model, status,
			error_code, error_message, started_at_unix_ms, completed_at_unix_ms, created_at_unix_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		turn.TurnID,
		turn.SessionID,
		turn.OpID,
		turn.Prompt,
		turn.Model,
		turn.Status,
		turn.ErrorCode,
		turn.ErrorMessage,
		turn.StartedAtUnixMs,
		turn.CompletedAtUnixMs,
		turn.CreatedAtUnixMs,
	)
	return err
}

// UpdateTurnStatus updates a turn's status and optional timestamps/error details.
func (s *Store) UpdateTurnStatus(ctx context.Context, turnID, status string, startedAt, completedAt *int64, errCode *int, errMsg *string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.writerDB.ExecContext(ctx, `
		UPDATE turns
		SET status = ?,
		    started_at_unix_ms = COALESCE(?, started_at_unix_ms),
		    completed_at_unix_ms = COALESCE(?, completed_at_unix_ms),
		    error_code = COALESCE(?, error_code),
		    error_message = COALESCE(?, error_message)
		WHERE turn_id = ?`,
		status,
		startedAt,
		completedAt,
		errCode,
		errMsg,
		turnID,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrTurnNotFound
	}
	return nil
}

// GetTurn fetches a turn by ID.
func (s *Store) GetTurn(ctx context.Context, turnID string) (*Turn, error) {
	row := s.readerDB.QueryRowContext(ctx, `
		SELECT turn_id, session_id, op_id, prompt, model, status,
		       error_code, error_message, started_at_unix_ms, completed_at_unix_ms, created_at_unix_ms
		FROM turns WHERE turn_id = ?`, turnID)

	var t Turn
	var errCode sql.NullInt64
	var errMsg sql.NullString
	var started, completed sql.NullInt64
	err := row.Scan(
		&t.TurnID, &t.SessionID, &t.OpID, &t.Prompt, &t.Model, &t.Status,
		&errCode, &errMsg, &started, &completed, &t.CreatedAtUnixMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTurnNotFound
	}
	if err != nil {
		return nil, err
	}
	if errCode.Valid {
		v := int(errCode.Int64)
		t.ErrorCode = &v
	}
	if errMsg.Valid {
		v := errMsg.String
		t.ErrorMessage = &v
	}
	if started.Valid {
		v := started.Int64
		t.StartedAtUnixMs = &v
	}
	if completed.Valid {
		v := completed.Int64
		t.CompletedAtUnixMs = &v
	}
	return &t, nil
}

// CreateApproval persists a pending approval request.
func (s *Store) CreateApproval(ctx context.Context, ap Approval) error {
	if ap.ApprovalID == "" {
		return errors.New("approvalId must not be empty")
	}
	if ap.CreatedAtUnixMs == 0 {
		ap.CreatedAtUnixMs = time.Now().UnixMilli()
	}
	if ap.Decision == "" {
		ap.Decision = "pending"
	}
	if len(ap.Args) == 0 {
		ap.Args = json.RawMessage(`{}`)
	}
	var pathsJSON sql.NullString
	if len(ap.Paths) > 0 {
		b, err := json.Marshal(ap.Paths)
		if err != nil {
			return err
		}
		pathsJSON = sql.NullString{String: string(b), Valid: true}
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writerDB.ExecContext(ctx, `
		INSERT INTO approvals (
			approval_id, session_id, turn_id, call_id, tool_name, tier,
			summary, command, paths_json, args_json, decision, scope, note,
			resolved_by, created_at_unix_ms, resolved_at_unix_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ap.ApprovalID,
		ap.SessionID,
		ap.TurnID,
		ap.CallID,
		ap.ToolName,
		ap.Tier,
		ap.Summary,
		ap.Command,
		pathsJSON,
		string(ap.Args),
		ap.Decision,
		ap.Scope,
		ap.Note,
		ap.ResolvedBy,
		ap.CreatedAtUnixMs,
		ap.ResolvedAtUnixMs,
	)
	return err
}

// ResolveApproval records the resolution of a pending approval atomically.
func (s *Store) ResolveApproval(ctx context.Context, approvalID, decision, scope, note, resolvedBy string) (*Approval, error) {
	now := time.Now().UnixMilli()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var currentDecision string
	err = tx.QueryRowContext(ctx, `SELECT decision FROM approvals WHERE approval_id = ?`, approvalID).Scan(&currentDecision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrApprovalNotFound
	}
	if err != nil {
		return nil, err
	}
	if currentDecision != "pending" {
		return nil, ErrApprovalResolved
	}

	var noteNull, scopeNull, resolvedByNull sql.NullString
	if note != "" {
		noteNull = sql.NullString{String: note, Valid: true}
	}
	if scope != "" {
		scopeNull = sql.NullString{String: scope, Valid: true}
	}
	if resolvedBy != "" {
		resolvedByNull = sql.NullString{String: resolvedBy, Valid: true}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE approvals
		SET decision = ?, scope = ?, note = ?, resolved_by = ?, resolved_at_unix_ms = ?
		WHERE approval_id = ?`,
		decision, scopeNull, noteNull, resolvedByNull, now, approvalID,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetApproval(ctx, approvalID)
}

// GetApproval returns a single approval by ID.
func (s *Store) GetApproval(ctx context.Context, approvalID string) (*Approval, error) {
	row := s.readerDB.QueryRowContext(ctx, `
		SELECT approval_id, session_id, turn_id, call_id, tool_name, tier,
		       summary, command, paths_json, args_json, decision, scope, note,
		       resolved_by, created_at_unix_ms, resolved_at_unix_ms
		FROM approvals WHERE approval_id = ?`, approvalID)
	ap, err := scanApproval(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrApprovalNotFound
	}
	if err != nil {
		return nil, err
	}
	return &ap, nil
}

// ListPendingApprovals returns all unresolved approvals for a session ordered by creation time.
func (s *Store) ListPendingApprovals(ctx context.Context, sessionID string) ([]Approval, error) {
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT approval_id, session_id, turn_id, call_id, tool_name, tier,
		       summary, command, paths_json, args_json, decision, scope, note,
		       resolved_by, created_at_unix_ms, resolved_at_unix_ms
		FROM approvals
		WHERE session_id = ? AND decision = 'pending'
		ORDER BY created_at_unix_ms ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]Approval, 0)
	for rows.Next() {
		ap, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, ap)
	}
	return list, rows.Err()
}

// HasSessionAllowGrant reports whether an earlier allow_session grant exists for toolName in sessionID.
func (s *Store) HasSessionAllowGrant(ctx context.Context, sessionID, toolName string) (bool, error) {
	var count int
	err := s.readerDB.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM approvals
		WHERE session_id = ? AND tool_name = ? AND decision = 'allow_session'`,
		sessionID, toolName,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// CancelPendingApprovalsForTurn marks all pending approvals for turnID as denied/cancelled
// and returns the resolved approval records so callers can emit approval.resolved events.
func (s *Store) CancelPendingApprovalsForTurn(ctx context.Context, turnID, scope, note string) ([]Approval, error) {
	if scope == "" {
		scope = "cancelled"
	}
	now := time.Now().UnixMilli()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT approval_id, session_id, turn_id, call_id, tool_name, tier,
		       summary, command, paths_json, args_json, decision, scope, note,
		       resolved_by, created_at_unix_ms, resolved_at_unix_ms
		FROM approvals
		WHERE turn_id = ? AND decision = 'pending'`, turnID)
	if err != nil {
		return nil, err
	}
	var cancelled []Approval
	for rows.Next() {
		ap, serr := scanApproval(rows)
		if serr != nil {
			_ = rows.Close()
			return nil, serr
		}
		cancelled = append(cancelled, ap)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(cancelled) == 0 {
		return nil, nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE approvals
		SET decision = 'deny', scope = ?, note = ?, resolved_by = 'daemon', resolved_at_unix_ms = ?
		WHERE turn_id = ? AND decision = 'pending'`,
		scope, note, now, turnID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	for i := range cancelled {
		cancelled[i].Decision = "deny"
		sc := scope
		cancelled[i].Scope = &sc
		nt := note
		cancelled[i].Note = &nt
		rb := "daemon"
		cancelled[i].ResolvedBy = &rb
		cancelled[i].ResolvedAtUnixMs = &now
	}
	return cancelled, nil
}

// RecoverInterruptedState reconciles any sessions, turns, and pending approvals left
// active from an unclean daemon termination so clients reattach to a consistent idle state.
func (s *Store) RecoverInterruptedState(ctx context.Context) (int, error) {
	now := time.Now().UnixMilli()

	// Find sessions that were active prior to restart.
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT session_id, status, active_turn_id
		FROM sessions
		WHERE status IN ('running', 'awaiting_approval')`)
	if err != nil {
		return 0, err
	}
	type staleSession struct {
		id           string
		status       string
		activeTurnID string
	}
	var stale []staleSession
	for rows.Next() {
		var item staleSession
		var turnNull sql.NullString
		if err := rows.Scan(&item.id, &item.status, &turnNull); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if turnNull.Valid {
			item.activeTurnID = turnNull.String
		}
		stale = append(stale, item)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	for _, st := range stale {
		if st.activeTurnID != "" {
			cancelled, err := s.CancelPendingApprovalsForTurn(ctx, st.activeTurnID, "daemon_restart", "daemon restarted while awaiting approval")
			if err != nil {
				return 0, err
			}
			for _, ap := range cancelled {
				_, _ = s.AppendEvent(ctx, AppendEventInput{
					SessionID: st.id,
					TurnID:    st.activeTurnID,
					Type:      "approval.resolved",
					Payload: map[string]any{
						"approvalId": ap.ApprovalID,
						"decision":   ap.Decision,
						"resolvedBy": "daemon",
					},
				})
			}

			errCode := -32603
			errMsg := "daemon restarted while turn was active"
			_ = s.UpdateTurnStatus(ctx, st.activeTurnID, "failed", nil, &now, &errCode, &errMsg)
			_, _ = s.AppendEvent(ctx, AppendEventInput{
				SessionID: st.id,
				TurnID:    st.activeTurnID,
				Type:      "turn.failed",
				Payload: map[string]any{
					"code":      errCode,
					"message":   errMsg,
					"retryable": true,
				},
			})
		}

		idle := "idle"
		if _, err := s.AppendEvent(ctx, AppendEventInput{
			SessionID:    st.id,
			TurnID:       st.activeTurnID,
			Type:         "session.state_changed",
			UpdateStatus: &idle,
			ClearTurnID:  true,
			Payload: map[string]any{
				"from":   st.status,
				"to":     "idle",
				"reason": "daemon_restart",
			},
		}); err != nil {
			return 0, err
		}
	}

	// Clean up any leftover non-terminal turns or pending approvals from prior crash.
	s.writeMu.Lock()
	_, err1 := s.writerDB.ExecContext(ctx, `
		UPDATE turns
		SET status = 'failed',
		    error_code = COALESCE(error_code, -32603),
		    error_message = COALESCE(error_message, 'daemon restarted while turn was active'),
		    completed_at_unix_ms = COALESCE(completed_at_unix_ms, ?)
		WHERE status IN ('queued', 'running', 'awaiting_approval')`, now)
	_, err2 := s.writerDB.ExecContext(ctx, `
		UPDATE approvals
		SET decision = 'deny',
		    scope = 'daemon_restart',
		    note = 'daemon restarted',
		    resolved_by = 'daemon',
		    resolved_at_unix_ms = ?
		WHERE decision = 'pending'`, now)
	s.writeMu.Unlock()
	if err := errors.Join(err1, err2); err != nil {
		return len(stale), err
	}
	if err := s.recoverInterruptedSubagents(ctx, now); err != nil {
		return len(stale), err
	}
	return len(stale), nil
}

type scannable interface {
	Scan(dest ...any) error
}

func scanApproval(row scannable) (Approval, error) {
	var ap Approval
	var cmd, pathsJSON, scope, note, resolvedBy sql.NullString
	var argsStr string
	var resolvedAt sql.NullInt64
	if err := row.Scan(
		&ap.ApprovalID,
		&ap.SessionID,
		&ap.TurnID,
		&ap.CallID,
		&ap.ToolName,
		&ap.Tier,
		&ap.Summary,
		&cmd,
		&pathsJSON,
		&argsStr,
		&ap.Decision,
		&scope,
		&note,
		&resolvedBy,
		&ap.CreatedAtUnixMs,
		&resolvedAt,
	); err != nil {
		return Approval{}, err
	}
	if cmd.Valid {
		v := cmd.String
		ap.Command = &v
	}
	if pathsJSON.Valid && pathsJSON.String != "" {
		_ = json.Unmarshal([]byte(pathsJSON.String), &ap.Paths)
	}
	ap.Args = json.RawMessage(argsStr)
	if scope.Valid {
		v := scope.String
		ap.Scope = &v
	}
	if note.Valid {
		v := note.String
		ap.Note = &v
	}
	if resolvedBy.Valid {
		v := resolvedBy.String
		ap.ResolvedBy = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.Int64
		ap.ResolvedAtUnixMs = &v
	}
	return ap, nil
}

// TurnFileSnapshot records the pre-patch and post-patch state of a workspace file
// within a single turn so /diff and /rewind can inspect or revert edits atomically.
type TurnFileSnapshot struct {
	ID              int64   `json:"id"`
	SessionID       string  `json:"sessionId"`
	TurnID          string  `json:"turnId"`
	SeqOrder        int64   `json:"seqOrder"`
	Path            string  `json:"path"`
	ExistedBefore   bool    `json:"existedBefore"`
	BeforeSHA256    *string `json:"beforeSha256,omitempty"`
	BeforeContent   *string `json:"beforeContent,omitempty"`
	AfterExisted    bool    `json:"afterExisted"`
	AfterSHA256     *string `json:"afterSha256,omitempty"`
	Rewound         bool    `json:"rewound"`
	CreatedAtUnixMs int64   `json:"createdAtUnixMs"`
}

// RecordTurnFileSnapshot persists the first pre-mutation snapshot for (sessionID, turnID, path)
// and updates the latest post-mutation state if the same file is patched again in the same turn.
func (s *Store) RecordTurnFileSnapshot(ctx context.Context, snap TurnFileSnapshot) error {
	if snap.SessionID == "" || snap.TurnID == "" || snap.Path == "" {
		return errors.New("sessionId, turnId, and path are required for turn file snapshot")
	}
	if snap.CreatedAtUnixMs == 0 {
		snap.CreatedAtUnixMs = time.Now().UnixMilli()
	}
	existedBefore := 0
	if snap.ExistedBefore {
		existedBefore = 1
	}
	afterExisted := 0
	if snap.AfterExisted {
		afterExisted = 1
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writerDB.ExecContext(ctx, `
		INSERT INTO turn_file_snapshots (
			session_id, turn_id, seq_order, path,
			existed_before, before_sha256, before_content,
			after_existed, after_sha256, rewound, created_at_unix_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)
		ON CONFLICT(session_id, turn_id, path) DO UPDATE SET
			after_existed = excluded.after_existed,
			after_sha256 = excluded.after_sha256`,
		snap.SessionID,
		snap.TurnID,
		snap.SeqOrder,
		snap.Path,
		existedBefore,
		snap.BeforeSHA256,
		snap.BeforeContent,
		afterExisted,
		snap.AfterSHA256,
		snap.CreatedAtUnixMs,
	)
	return err
}

// ListActiveTurnFileSnapshots returns all non-rewound file snapshots for sessionID in chronological order.
func (s *Store) ListActiveTurnFileSnapshots(ctx context.Context, sessionID string) ([]TurnFileSnapshot, error) {
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT id, session_id, turn_id, seq_order, path,
		       existed_before, before_sha256, before_content,
		       after_existed, after_sha256, rewound, created_at_unix_ms
		FROM turn_file_snapshots
		WHERE session_id = ? AND rewound = 0
		ORDER BY id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTurnFileSnapshots(rows)
}

// ListTurnFileSnapshotsForTurns returns non-rewound snapshots for the specified turnIDs in chronological order.
func (s *Store) ListTurnFileSnapshotsForTurns(ctx context.Context, sessionID string, turnIDs []string) ([]TurnFileSnapshot, error) {
	if len(turnIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(turnIDs))
	args := make([]any, 0, len(turnIDs)+1)
	args = append(args, sessionID)
	for i, tid := range turnIDs {
		placeholders[i] = "?"
		args = append(args, tid)
	}
	query := fmt.Sprintf(`
		SELECT id, session_id, turn_id, seq_order, path,
		       existed_before, before_sha256, before_content,
		       after_existed, after_sha256, rewound, created_at_unix_ms
		FROM turn_file_snapshots
		WHERE session_id = ? AND rewound = 0 AND turn_id IN (%s)
		ORDER BY id ASC`, strings.Join(placeholders, ","))
	rows, err := s.readerDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTurnFileSnapshots(rows)
}

// MarkTurnFileSnapshotsRewound marks snapshots for the given turnIDs as rewound without deleting audit rows.
func (s *Store) MarkTurnFileSnapshotsRewound(ctx context.Context, sessionID string, turnIDs []string) error {
	return s.MarkSnapshotsRewound(ctx, sessionID, turnIDs, "")
}

// MarkSnapshotsRewound retains all other paths when restoring a single file.
func (s *Store) MarkSnapshotsRewound(ctx context.Context, sessionID string, turnIDs []string, file string) error {
	if len(turnIDs) == 0 {
		return nil
	}
	placeholders := make([]string, len(turnIDs))
	args := make([]any, 0, len(turnIDs)+1)
	args = append(args, sessionID)
	for i, tid := range turnIDs {
		placeholders[i] = "?"
		args = append(args, tid)
	}
	query := fmt.Sprintf(`
		UPDATE turn_file_snapshots
		SET rewound = 1
 WHERE session_id = ? AND rewound = 0 AND turn_id IN (%s)`, strings.Join(placeholders, ","))
	if file != "" {
		query += " AND path = ?"
		args = append(args, file)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.writerDB.ExecContext(ctx, query, args...)
	return err
}

func scanTurnFileSnapshots(rows *sql.Rows) ([]TurnFileSnapshot, error) {
	var out []TurnFileSnapshot
	for rows.Next() {
		var s TurnFileSnapshot
		var existedBefore, afterExisted, rewound int
		var beforeSHA, beforeContent, afterSHA sql.NullString
		if err := rows.Scan(
			&s.ID,
			&s.SessionID,
			&s.TurnID,
			&s.SeqOrder,
			&s.Path,
			&existedBefore,
			&beforeSHA,
			&beforeContent,
			&afterExisted,
			&afterSHA,
			&rewound,
			&s.CreatedAtUnixMs,
		); err != nil {
			return nil, err
		}
		s.ExistedBefore = existedBefore != 0
		s.AfterExisted = afterExisted != 0
		s.Rewound = rewound != 0
		if beforeSHA.Valid {
			v := beforeSHA.String
			s.BeforeSHA256 = &v
		}
		if beforeContent.Valid {
			v := beforeContent.String
			s.BeforeContent = &v
		}
		if afterSHA.Valid {
			v := afterSHA.String
			s.AfterSHA256 = &v
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
