package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

//go:embed static/*
var staticFS embed.FS

const (
	sessionCookieName   = "vask_session"
	maxJSONBodyBytes    = 1 * 1024 * 1024
	loginCodeTTL        = 5 * time.Minute
	maxActiveLoginCodes = 16
	wsPingInterval      = 20 * time.Second
	DefaultWebAddr      = "127.0.0.1:8787"
)

// StatusInfo describes daemon readiness exposed to authenticated Web UI clients.
type StatusInfo struct {
	DaemonVersion    string                 `json:"daemonVersion"`
	VaultUnlocked    bool                   `json:"vaultUnlocked"`
	VaultMode        string                 `json:"vaultMode"`
	RunnerReady      bool                   `json:"runnerReady"`
	LandlockABI      int                    `json:"landlockAbi,omitempty"`
	DefaultWorkspace string                 `json:"defaultWorkspace"`
	WebAddr          string                 `json:"webAddr"`
	Capabilities     ipc.DaemonCapabilities `json:"capabilities"`
}

// Backend abstracts vaskd operations required by the Web UI HTTP/WebSocket gateway.
type Backend interface {
	Status(ctx context.Context) StatusInfo
	ListSessions(ctx context.Context, params ipc.SessionListParams) (*ipc.SessionListResult, *ipc.RPCError)
	CreateSession(ctx context.Context, params ipc.SessionCreateParams) (*ipc.SessionCreateResult, *ipc.RPCError)
	AttachSessionSnapshot(ctx context.Context, sessionID string, afterSeq int64) (*ipc.SessionAttachResult, *ipc.RPCError)
	SubscribeSession(ctx context.Context, sessionID string, afterSeq int64) (*store.Subscription, *ipc.RPCError)
	SubmitTurn(ctx context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, *ipc.RPCError)
	CancelTurn(ctx context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, *ipc.RPCError)
	DecideApproval(ctx context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, *ipc.RPCError)
	SessionDiff(ctx context.Context, params ipc.SessionDiffParams) (*ipc.SessionDiffResult, *ipc.RPCError)
	SessionCompact(ctx context.Context, params ipc.SessionCompactParams) (*ipc.SessionCompactResult, *ipc.RPCError)
	SessionRewind(ctx context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, *ipc.RPCError)
	ListModels(ctx context.Context, params ipc.ModelsListParams) (*ipc.ModelsListResult, *ipc.RPCError)
	ListMCP(ctx context.Context, params ipc.MCPListParams) (*ipc.MCPListResult, *ipc.RPCError)
	ReloadMCP(ctx context.Context, params ipc.MCPReloadParams) (*ipc.MCPReloadResult, *ipc.RPCError)
	ListSubagents(ctx context.Context, params ipc.SubagentListParams) (*ipc.SubagentListResult, *ipc.RPCError)
	CancelSubagent(ctx context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, *ipc.RPCError)
	ListSchedules(ctx context.Context) (*ipc.ScheduleListResult, *ipc.RPCError)
	CreateSchedule(ctx context.Context, params ipc.ScheduleCreateParams) (*ipc.ScheduleCreateResult, *ipc.RPCError)
	ToggleSchedule(ctx context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, *ipc.RPCError)
	DeleteSchedule(ctx context.Context, params ipc.ScheduleDeleteParams) (*ipc.ScheduleDeleteResult, *ipc.RPCError)
	RunScheduleNow(ctx context.Context, params ipc.ScheduleRunNowParams) (*ipc.ScheduleRunNowResult, *ipc.RPCError)
	TrackSecret(secret string)
	RedactString(s string) string
}

// Config configures the embedded Web UI HTTP/WebSocket server.
type Config struct {
	Addr        string
	AllowRemote bool
	TokenPath   string
}

type loginCodeEntry struct {
	expiresAt time.Time
}

// Server serves the embedded Web UI and authenticated REST/WebSocket APIs.
type Server struct {
	cfg       Config
	backend   Backend
	token     []byte
	tokenPath string
	listener  net.Listener
	boundAddr string
	httpSrv   *http.Server

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	codesMu    sync.Mutex
	loginCodes map[string]loginCodeEntry

	wsMu    sync.Mutex
	wsConns map[*wsConn]struct{}

	closeOnce sync.Once
}

// DefaultWebTokenPath returns $XDG_STATE_HOME/vask/web.token (or ~/.local/state/vask/web.token).
func DefaultWebTokenPath() string {
	if state := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); state != "" {
		return filepath.Join(state, "vask", "web.token")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "vask", "web.token")
}

// ValidateWebAddr ensures addr is a valid host:port and refuses non-loopback hosts unless allowRemote is true.
func ValidateWebAddr(addr string, allowRemote bool) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("web address must not be empty")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid web address %q (expected host:port): %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("invalid web port in %q", addr)
	}
	if !isLoopbackHost(host) && !allowRemote {
		return fmt.Errorf("refusing to bind non-loopback web address %q without --web-allow-remote", addr)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		// Empty host in ":8787" binds all interfaces (0.0.0.0 / ::), which is not loopback.
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// NewServer validates address binding rules, generates and persists the 0600 per-daemon
// bearer token, binds the TCP listener, and starts serving in background goroutines.
func NewServer(parentCtx context.Context, cfg Config, backend Backend) (*Server, error) {
	if backend == nil {
		return nil, errors.New("web backend must not be nil")
	}
	if err := ValidateWebAddr(cfg.Addr, cfg.AllowRemote); err != nil {
		return nil, err
	}

	tokenPath := strings.TrimSpace(cfg.TokenPath)
	if tokenPath == "" {
		tokenPath = DefaultWebTokenPath()
	}

	rawToken := make([]byte, 32)
	if _, err := rand.Read(rawToken); err != nil {
		return nil, fmt.Errorf("generate web token: %w", err)
	}
	tokenStr := hex.EncodeToString(rawToken)
	for i := range rawToken {
		rawToken[i] = 0
	}

	backend.TrackSecret(tokenStr)

	if err := writeTokenFile(tokenPath, tokenStr); err != nil {
		return nil, fmt.Errorf("write web token %q: %w", tokenPath, err)
	}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		_ = os.Remove(tokenPath)
		return nil, fmt.Errorf("listen web %q: %w", cfg.Addr, err)
	}

	ctx, cancel := context.WithCancel(parentCtx)
	s := &Server{
		cfg:        cfg,
		backend:    backend,
		token:      []byte(tokenStr),
		tokenPath:  tokenPath,
		listener:   ln,
		boundAddr:  ln.Addr().String(),
		ctx:        ctx,
		cancel:     cancel,
		loginCodes: make(map[string]loginCodeEntry),
		wsConns:    make(map[*wsConn]struct{}),
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)
	s.httpSrv = &http.Server{
		Handler:           withSecurityHeaders(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_ = s.httpSrv.Serve(ln)
	}()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = s.httpSrv.Shutdown(shutdownCtx)
		shutdownCancel()
	}()

	return s, nil
}

func writeTokenFile(tokenPath, token string) error {
	dir := filepath.Dir(tokenPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-web-token-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.WriteString(tmp, token+"\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, tokenPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Addr returns the bound TCP address (host:port).
func (s *Server) Addr() string {
	return s.boundAddr
}

// URL returns the base HTTP URL for the web UI.
func (s *Server) URL() string {
	return "http://" + s.boundAddr + "/"
}

// TokenPath returns the 0600 file path storing the daemon's bearer token.
func (s *Server) TokenPath() string {
	return s.tokenPath
}

// IssueLoginCode creates a single-use, short-lived login code for one-time URL login.
func (s *Server) IssueLoginCode() (string, error) {
	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	code := hex.EncodeToString(buf[:])
	now := time.Now()

	s.codesMu.Lock()
	for k, v := range s.loginCodes {
		if now.After(v.expiresAt) {
			delete(s.loginCodes, k)
		}
	}
	if len(s.loginCodes) >= maxActiveLoginCodes {
		// Evict oldest expiring entry to keep map bounded.
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.loginCodes {
			if oldestKey == "" || v.expiresAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(s.loginCodes, oldestKey)
		}
	}
	s.loginCodes[code] = loginCodeEntry{expiresAt: now.Add(loginCodeTTL)}
	s.codesMu.Unlock()
	return code, nil
}

func (s *Server) redeemLoginCode(code string) bool {
	code = strings.TrimSpace(code)
	if code == "" {
		return false
	}
	now := time.Now()
	s.codesMu.Lock()
	entry, ok := s.loginCodes[code]
	if ok {
		delete(s.loginCodes, code)
	}
	s.codesMu.Unlock()
	return ok && !now.After(entry.expiresAt)
}

// Close shuts down the HTTP/WebSocket server, active WebSocket connections, and removes web.token.
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		err = s.httpSrv.Shutdown(shutdownCtx)
		shutdownCancel()

		s.wsMu.Lock()
		conns := make([]*wsConn, 0, len(s.wsConns))
		for wc := range s.wsConns {
			conns = append(conns, wc)
		}
		s.wsMu.Unlock()
		for _, wc := range conns {
			_ = wc.CloseWithCode(wsCloseNormal, "server shutting down")
		}

		s.wg.Wait()

		if s.tokenPath != "" {
			_ = os.Remove(s.tokenPath)
		}
		for i := range s.token {
			s.token[i] = 0
		}
	})
	return err
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' ws: wss:; style-src 'self'; script-src 'self'; img-src 'self' data:")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/styles.css", s.serveEmbeddedFile("static/styles.css", "text/css; charset=utf-8"))
	mux.HandleFunc("/app.js", s.serveEmbeddedFile("static/app.js", "application/javascript; charset=utf-8"))

	mux.HandleFunc("/api/auth/login", s.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("/api/auth/session", s.requireAuth(s.handleAuthSession))

	mux.HandleFunc("/api/status", s.requireAuth(s.handleStatus))
	mux.HandleFunc("/api/models", s.requireAuth(s.handleModels))
	mux.HandleFunc("/api/mcp", s.requireAuth(s.handleMCPList))
	mux.HandleFunc("/api/mcp/reload", s.requireAuth(s.handleMCPReload))
	mux.HandleFunc("/api/subagents", s.requireAuth(s.handleSubagentsRoot))
	mux.HandleFunc("/api/subagents/", s.requireAuth(s.handleSubagentPath))
	mux.HandleFunc("/api/schedules", s.requireAuth(s.handleSchedulesRoot))
	mux.HandleFunc("/api/schedules/", s.requireAuth(s.handleSchedulePath))

	mux.HandleFunc("/api/sessions", s.requireAuth(s.handleSessionsRoot))
	mux.HandleFunc("/api/sessions/", s.requireAuth(s.handleSessionPath))

	mux.HandleFunc("/ws", s.handleWebSocket)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if code := r.URL.Query().Get("login_code"); code != "" {
		if s.redeemLoginCode(code) {
			s.setSessionCookie(w, r)
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/?auth_error=invalid_or_expired_code", http.StatusFound)
		return
	}
	s.serveEmbeddedFile("static/index.html", "text/html; charset=utf-8")(w, r)
}

func (s *Server) serveEmbeddedFile(path, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		data, err := fs.ReadFile(staticFS, path)
		if err != nil {
			http.Error(w, "asset not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	}
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    string(s.token),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
}

func (s *Server) authenticateRequest(r *http.Request) (string, bool) {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		const prefix = "Bearer "
		if len(auth) > len(prefix) && strings.EqualFold(auth[:len(prefix)], prefix) {
			tok := strings.TrimSpace(auth[len(prefix):])
			if s.tokenMatches(tok) {
				return "bearer", true
			}
		}
		return "", false
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c != nil {
		if s.tokenMatches(c.Value) {
			return "cookie", true
		}
	}
	return "", false
}

func (s *Server) tokenMatches(candidate string) bool {
	if len(s.token) == 0 || len(candidate) != len(s.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), s.token) == 1
}

func isSameOrigin(r *http.Request, rawOrigin string) bool {
	rawOrigin = strings.TrimSpace(rawOrigin)
	if rawOrigin == "" || strings.EqualFold(rawOrigin, "null") {
		return false
	}
	u, err := url.Parse(rawOrigin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if r.TLS == nil && u.Scheme != "http" {
		if !(u.Scheme == "https" && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
			return false
		}
	}
	if r.TLS != nil && u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (s *Server) requireAuth(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authMethod, ok := s.authenticateRequest(r)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, ipc.CodeUnauthorizedPeer, "authentication required")
			return
		}
		// Enforce non-empty same-origin Origin on state-changing requests when authenticated via browser cookie.
		if authMethod == "cookie" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			origin := r.Header.Get("Origin")
			if origin == "" || !isSameOrigin(r, origin) {
				writeJSONError(w, http.StatusForbidden, ipc.CodeUnauthorizedPeer, "cross-origin or missing Origin request rejected")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !isSameOrigin(r, origin) {
		writeJSONError(w, http.StatusForbidden, ipc.CodeUnauthorizedPeer, "cross-origin login rejected")
		return
	}

	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSONBody(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
		return
	}
	cand := strings.TrimSpace(body.Token)
	if cand == "" {
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			cand = strings.TrimSpace(auth[7:])
		}
	}
	if !s.tokenMatches(cand) {
		writeJSONError(w, http.StatusUnauthorized, ipc.CodeUnauthorizedPeer, "invalid web token")
		return
	}

	s.setSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": true})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	origin := r.Header.Get("Origin")
	if _, err := r.Cookie(sessionCookieName); err == nil {
		if origin == "" || !isSameOrigin(r, origin) {
			writeJSONError(w, http.StatusForbidden, ipc.CodeUnauthorizedPeer, "cross-origin or missing Origin logout rejected")
			return
		}
	} else if origin != "" && !isSameOrigin(r, origin) {
		writeJSONError(w, http.StatusForbidden, ipc.CodeUnauthorizedPeer, "cross-origin logout rejected")
		return
	}
	s.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	st := s.backend.Status(r.Context())
	st.WebAddr = s.boundAddr
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	ws := r.URL.Query().Get("workspaceRoot")
	res, rpcErr := s.backend.ListModels(r.Context(), ipc.ModelsListParams{WorkspaceRoot: ws})
	if rpcErr != nil {
		s.writeRPCError(w, rpcErr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMCPList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	ws := r.URL.Query().Get("workspaceRoot")
	res, rpcErr := s.backend.ListMCP(r.Context(), ipc.MCPListParams{WorkspaceRoot: ws})
	if rpcErr != nil {
		s.writeRPCError(w, rpcErr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMCPReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	var params ipc.MCPReloadParams
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
	}
	res, rpcErr := s.backend.ReloadMCP(r.Context(), params)
	if rpcErr != nil {
		s.writeRPCError(w, rpcErr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSubagentsRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	sessionID := r.URL.Query().Get("sessionId")
	limit := 50
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
			limit = n
		}
	}
	res, rpcErr := s.backend.ListSubagents(r.Context(), ipc.SubagentListParams{
		SessionID: sessionID,
		Limit:     limit,
	})
	if rpcErr != nil {
		s.writeRPCError(w, rpcErr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSubagentPath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/subagents/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "cancel" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
		return
	}
	var params ipc.SubagentCancelParams
	if err := decodeOptionalJSONBody(w, r, &params); err != nil {
		writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
		return
	}
	params.SubagentID = parts[0]
	res, rpcErr := s.backend.CancelSubagent(r.Context(), params)
	if rpcErr != nil {
		s.writeRPCError(w, rpcErr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSchedulesRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		res, rpcErr := s.backend.ListSchedules(r.Context())
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case http.MethodPost:
		var params ipc.ScheduleCreateParams
		if err := decodeJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(params.WorkspaceRoot) == "" {
			params.WorkspaceRoot = s.backend.Status(r.Context()).DefaultWorkspace
		}
		res, rpcErr := s.backend.CreateSchedule(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusCreated, res)

	default:
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
	}
}

func (s *Server) handleSchedulePath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/schedules/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	schedID := parts[0]
	if len(parts) == 1 {
		if r.Method != http.MethodDelete {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		res, rpcErr := s.backend.DeleteSchedule(r.Context(), ipc.ScheduleDeleteParams{ID: schedID})
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "toggle":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		var params ipc.ScheduleToggleParams
		if err := decodeJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		params.ID = schedID
		res, rpcErr := s.backend.ToggleSchedule(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)
	case "run":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		res, rpcErr := s.backend.RunScheduleNow(r.Context(), ipc.ScheduleRunNowParams{ID: schedID})
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleSessionsRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		limit := 50
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
				limit = n
			}
		}
		status := r.URL.Query().Get("status")
		res, rpcErr := s.backend.ListSessions(r.Context(), ipc.SessionListParams{
			Limit:  limit,
			Status: status,
		})
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case http.MethodPost:
		var params ipc.SessionCreateParams
		if err := decodeJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(params.WorkspaceRoot) == "" {
			params.WorkspaceRoot = s.backend.Status(r.Context()).DefaultWorkspace
		}
		if strings.TrimSpace(params.WorkspaceRoot) == "" {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, "workspaceRoot must not be empty")
			return
		}
		res, rpcErr := s.backend.CreateSession(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusCreated, res)

	default:
		writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
	}
}

func (s *Server) handleSessionPath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	sessionID := parts[0]

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		var afterSeq int64
		if rawAfter := r.URL.Query().Get("afterSeq"); rawAfter != "" {
			n, err := strconv.ParseInt(rawAfter, 10, 64)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidCursor, "invalid afterSeq")
				return
			}
			afterSeq = n
		}
		res, rpcErr := s.backend.AttachSessionSnapshot(r.Context(), sessionID, afterSeq)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}

	switch parts[1] {
	case "turns":
		if len(parts) != 2 || r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		var params ipc.TurnSubmitParams
		if err := decodeJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		params.SessionID = sessionID
		if strings.TrimSpace(params.Prompt) == "" {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, "prompt is required")
			return
		}
		res, rpcErr := s.backend.SubmitTurn(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusAccepted, res)

	case "cancel":
		if len(parts) != 2 || r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		var params ipc.TurnCancelParams
		if err := decodeOptionalJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		params.SessionID = sessionID
		res, rpcErr := s.backend.CancelTurn(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "approvals":
		if len(parts) != 3 || parts[2] == "" || r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		var params ipc.ApprovalDecideParams
		if err := decodeJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		params.SessionID = sessionID
		params.ApprovalID = parts[2]
		res, rpcErr := s.backend.DecideApproval(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "diff":
		if len(parts) != 2 || r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		maxBytes := 0
		if rawMax := r.URL.Query().Get("maxBytes"); rawMax != "" {
			if n, err := strconv.Atoi(rawMax); err == nil && n > 0 {
				maxBytes = n
			}
		}
		res, rpcErr := s.backend.SessionDiff(r.Context(), ipc.SessionDiffParams{
			SessionID: sessionID,
			MaxBytes:  maxBytes,
		})
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "compact":
		if len(parts) != 2 || r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		var params ipc.SessionCompactParams
		if err := decodeOptionalJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		params.SessionID = sessionID
		res, rpcErr := s.backend.SessionCompact(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case "rewind":
		if len(parts) != 2 || r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, ipc.CodeInvalidRequest, "method not allowed")
			return
		}
		var params ipc.SessionRewindParams
		if err := decodeOptionalJSONBody(w, r, &params); err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, err.Error())
			return
		}
		params.SessionID = sessionID
		res, rpcErr := s.backend.SessionRewind(r.Context(), params)
		if rpcErr != nil {
			s.writeRPCError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, res)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	authMethod, ok := s.authenticateRequest(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, ipc.CodeUnauthorizedPeer, "authentication required")
		return
	}

	origin := r.Header.Get("Origin")
	if origin != "" {
		if !isSameOrigin(r, origin) {
			writeJSONError(w, http.StatusForbidden, ipc.CodeUnauthorizedPeer, "cross-origin WebSocket upgrade rejected")
			return
		}
	} else if authMethod == "cookie" {
		writeJSONError(w, http.StatusForbidden, ipc.CodeUnauthorizedPeer, "Origin header required for cookie-authenticated WebSocket")
		return
	}

	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidParams, "sessionId query parameter is required")
		return
	}
	var afterSeq int64
	if rawAfter := r.URL.Query().Get("afterSeq"); rawAfter != "" {
		n, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, ipc.CodeInvalidCursor, "invalid afterSeq")
			return
		}
		afterSeq = n
	}

	sub, rpcErr := s.backend.SubscribeSession(s.ctx, sessionID, afterSeq)
	if rpcErr != nil {
		s.writeRPCError(w, rpcErr)
		return
	}

	wc, err := acceptWebSocket(w, r)
	if err != nil {
		sub.Close()
		return
	}

	s.wsMu.Lock()
	if s.ctx.Err() != nil {
		s.wsMu.Unlock()
		sub.Close()
		_ = wc.CloseWithCode(wsCloseNormal, "server shutting down")
		return
	}
	s.wsConns[wc] = struct{}{}
	s.wg.Add(1)
	s.wsMu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.wsMu.Lock()
			delete(s.wsConns, wc)
			s.wsMu.Unlock()
			sub.Close()
			_ = wc.Close()
		}()
		s.serveWebSocketSession(wc, sub)
	}()
}

func (s *Server) serveWebSocketSession(wc *wsConn, sub *store.Subscription) {
	// Drain client frames (pings/pongs/close) concurrently until connection terminates.
	readDone := make(chan struct{})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(readDone)
		for {
			_, _, err := wc.ReadMessage()
			if err != nil {
				return
			}
		}
	}()

	pending := make([]ipc.PendingApprovalSummary, 0, len(sub.PendingApprovals))
	for _, a := range sub.PendingApprovals {
		sum := ipc.PendingApprovalSummary{
			ApprovalID: a.ApprovalID,
			TurnID:     a.TurnID,
			CallID:     a.CallID,
			Tool:       a.ToolName,
			Tier:       a.Tier,
			Summary:    a.Summary,
			Command:    a.Command,
			Paths:      a.Paths,
		}
		if a.SubagentID != "" {
			sum.SessionID = a.SessionID
			sum.SubagentID = a.SubagentID
			sum.SubagentRole = a.SubagentRole
		}
		pending = append(pending, sum)
	}

	snapMsg, err := json.Marshal(map[string]any{
		"type": "session.snapshot",
		"session": map[string]any{
			"sessionId":       sub.Session.SessionID,
			"title":           sub.Session.Title,
			"workspaceRoot":   sub.Session.WorkspaceRoot,
			"providerProfile": sub.Session.ProviderProfile,
			"model":           sub.Session.Model,
			"mode":            sub.Session.Mode,
			"approvalPolicy":  sub.Session.ApprovalPolicy,
			"status":          sub.Session.Status,
			"lastSeq":         sub.Session.LastSeq,
		},
		"pendingApprovals": pending,
	})
	if err != nil || wc.WriteText(snapMsg) != nil {
		return
	}

	emitEvent := func(ev store.Event) bool {
		payload, merr := json.Marshal(map[string]any{
			"type": "event.emitted",
			"event": ipc.EventEmittedParams{
				SessionID: ev.SessionID,
				Seq:       ev.Seq,
				TurnID:    ev.TurnID,
				OpID:      ev.OpID,
				TsUnixMs:  ev.TsUnixMs,
				Type:      ev.Type,
				Payload:   ev.Payload,
			},
		})
		if merr != nil {
			return true
		}
		return wc.WriteText(payload) == nil
	}

	lastSent := sub.ReplayMaxSeq
	for _, ev := range sub.Replay {
		select {
		case <-s.ctx.Done():
			return
		case <-readDone:
			return
		case <-sub.DroppedSignal():
			_ = wc.CloseWithCode(wsClosePolicy, "slow consumer; reconnect with afterSeq")
			return
		default:
		}
		if !emitEvent(ev) {
			return
		}
		if ev.Seq > lastSent {
			lastSent = ev.Seq
		}
	}

	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-readDone:
			return
		case <-wc.Done():
			return
		case <-sub.DroppedSignal():
			_ = wc.CloseWithCode(wsClosePolicy, "slow consumer; reconnect with afterSeq")
			return
		case <-ticker.C:
			if wc.WritePing() != nil {
				return
			}
		case ev := <-sub.Events():
			if ev.Seq <= lastSent {
				continue
			}
			lastSent = ev.Seq
			if !emitEvent(ev) {
				return
			}
		}
	}
}

func hasJSONContentType(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mediaType, _, _ := strings.Cut(ct, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "application/json")
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if !hasJSONContentType(r) {
		return errors.New("Content-Type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("read JSON body: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if !hasJSONContentType(r) {
		return errors.New("Content-Type must be application/json")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"code":-32603,"message":"internal marshal error"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSONError(w http.ResponseWriter, status, code int, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (s *Server) writeRPCError(w http.ResponseWriter, rpcErr *ipc.RPCError) {
	status := http.StatusInternalServerError
	switch rpcErr.Code {
	case ipc.CodeSessionNotFound:
		status = http.StatusNotFound
	case ipc.CodeInvalidParams, ipc.CodeInvalidCursor:
		status = http.StatusBadRequest
	case ipc.CodeUnauthorizedPeer:
		status = http.StatusUnauthorized
	case ipc.CodeVaultLocked:
		status = http.StatusLocked
	case ipc.CodeQueueFull:
		status = http.StatusTooManyRequests
	case ipc.CodePolicyDenied:
		status = http.StatusForbidden
	case ipc.CodePatchConflict:
		status = http.StatusConflict
	case ipc.CodeSandboxUnavailable:
		status = http.StatusServiceUnavailable
	}
	msg := rpcErr.Message
	if s.backend != nil {
		msg = s.backend.RedactString(msg)
	}
	writeJSONError(w, status, rpcErr.Code, msg)
}
