package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/vault"
	"github.com/vask-ai/vask/internal/version"
)

const (
	StatusConnected    = "connected"
	StatusDisconnected = "disconnected"
	StatusError        = "error"
	StatusUntrusted    = "untrusted"
	StatusDisabled     = "disabled"

	defaultCloseWait = 2 * time.Second
	maxStderrBytes   = 8 * 1024
)

// ManagerConfig configures the daemon's MCP client Manager.
type ManagerConfig struct {
	Vault             *vault.Vault
	Redactor          *vault.Redactor
	DaemonVersion     string
	HTTPClient        *http.Client
	TerminateDuration time.Duration
}

// DiscoveredTool describes a single MCP tool discovered from a connected server.
type DiscoveredTool struct {
	FullName        string
	ServerName      string
	ToolName        string
	Title           string
	Description     string
	InputSchema     json.RawMessage
	Annotations     *mcp.ToolAnnotations
	TrustReadOnly   bool
	RequireApproval string
	Source          string
}

// ServerCapabilitiesSnapshot summarizes negotiated MCP server capabilities.
type ServerCapabilitiesSnapshot struct {
	Tools     bool `json:"tools,omitempty"`
	Resources bool `json:"resources,omitempty"`
	Prompts   bool `json:"prompts,omitempty"`
	Logging   bool `json:"logging,omitempty"`
}

// ServerStatus is a point-in-time snapshot of a configured MCP server.
type ServerStatus struct {
	Name            string
	Transport       string
	Source          string
	WorkspaceRoot   string
	Enabled         bool
	Trusted         bool
	Status          string
	ProtocolVersion string
	ServerTitle     string
	ServerVersion   string
	Capabilities    *ServerCapabilitiesSnapshot
	LastError       string
	UntrustedReason string
	Tools           []DiscoveredTool
}

// CallResult captures the redacted, bounded result of an MCP tool call.
type CallResult struct {
	OutputJSON json.RawMessage
	IsError    bool
	Summary    string
	Cancelled  bool
}

type managedServer struct {
	scopeKey        string // "" for user-level, canonical workspaceRoot for workspace-level
	cfg             config.MCPServerConfig
	status          string
	protocolVersion string
	serverTitle     string
	serverVersion   string
	capabilities    *ServerCapabilitiesSnapshot
	lastError       string
	session         *mcp.ClientSession
	pgid            int
	stderrBuf       *boundedBuffer
	tools           []DiscoveredTool
}

// Manager owns active MCP client connections, tool discovery, namespacing, and redaction.
type Manager struct {
	vault         *vault.Vault
	redactor      *vault.Redactor
	daemonVersion string
	httpClient    *http.Client
	terminateWait time.Duration

	syncMu sync.Mutex // serializes SyncConfig / Reload / Close

	mu           sync.RWMutex
	servers      map[string]*managedServer         // key: scopeKey + "\x00" + name
	toolsByScope map[string]map[string]toolBinding // outer key: scopeKey ("" for user, canonWS for workspace)
}

type toolBinding struct {
	scopeKey string
	server   *managedServer
	tool     DiscoveredTool
}

// NewManager constructs an MCP client Manager.
func NewManager(cfg ManagerConfig) *Manager {
	termWait := cfg.TerminateDuration
	if termWait <= 0 {
		termWait = defaultCloseWait
	}
	ver := strings.TrimSpace(cfg.DaemonVersion)
	if ver == "" {
		ver = version.Version
	}
	return &Manager{
		vault:         cfg.Vault,
		redactor:      cfg.Redactor,
		daemonVersion: ver,
		httpClient:    cfg.HTTPClient,
		terminateWait: termWait,
		servers:       make(map[string]*managedServer),
		toolsByScope:  make(map[string]map[string]toolBinding),
	}
}

func serverMapKey(scopeKey, name string) string {
	return scopeKey + "\x00" + name
}

func scopeForServer(srv config.MCPServerConfig) string {
	if srv.Source == config.MCPSourceWorkspace {
		return config.CanonicalWorkspaceRoot(srv.WorkspaceRoot)
	}
	return ""
}

// SyncConfig reconciles active connections with the provided config servers for user scope
// and (when workspaceRoot != "") the specified workspace scope. Unchanged servers remain connected.
func (m *Manager) SyncConfig(ctx context.Context, workspaceRoot string, servers map[string]config.MCPServerConfig) {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.reconcileLocked(ctx, workspaceRoot, servers, false)
}

// Reload disconnects and reconnects configured servers for user scope and (when workspaceRoot != "")
// the specified workspace scope.
func (m *Manager) Reload(ctx context.Context, workspaceRoot string, servers map[string]config.MCPServerConfig) {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.reconcileLocked(ctx, workspaceRoot, servers, true)
}

func (m *Manager) reconcileLocked(ctx context.Context, workspaceRoot string, servers map[string]config.MCPServerConfig, forceReconnect bool) {
	canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)

	// Build desired map keyed by scopeKey + "\x00" + name.
	desired := make(map[string]config.MCPServerConfig, len(servers))
	for _, srv := range servers {
		sk := scopeForServer(srv)
		desired[serverMapKey(sk, srv.Name)] = srv
	}

	m.mu.RLock()
	existing := make(map[string]*managedServer, len(m.servers))
	for k, v := range m.servers {
		existing[k] = v
	}
	m.mu.RUnlock()

	var toClose []*managedServer
	nextScopeServers := make(map[string]*managedServer)

	// Keep untouched servers from OTHER workspaces intact.
	for k, prev := range existing {
		inManagedScope := prev.scopeKey == "" || (canonWS != "" && prev.scopeKey == canonWS)
		if !inManagedScope {
			nextScopeServers[k] = prev
			continue
		}
		if _, stillPresent := desired[k]; !stillPresent {
			toClose = append(toClose, prev)
		}
	}

	// Sort keys for deterministic connection order.
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Connect uncached/changed servers concurrently so one slow server cannot starve others.
	type connectJob struct {
		key string
		srv config.MCPServerConfig
		res *managedServer
	}
	var jobs []connectJob
	for _, k := range keys {
		srv := desired[k]
		prev := existing[k]
		if !forceReconnect && prev != nil && canReuseServer(prev, srv) {
			nextScopeServers[k] = prev
			continue
		}
		if prev != nil {
			toClose = append(toClose, prev)
		}
		jobs = append(jobs, connectJob{key: k, srv: srv})
	}

	// Close replaced/removed servers before spawning replacements (e.g. same port or lock).
	for _, ms := range toClose {
		m.closeServer(ms)
	}

	if len(jobs) > 0 {
		var wg sync.WaitGroup
		wg.Add(len(jobs))
		for i := range jobs {
			go func(idx int) {
				defer wg.Done()
				jobs[idx].res = m.connectOne(ctx, jobs[idx].srv)
			}(i)
		}
		wg.Wait()
		for _, j := range jobs {
			nextScopeServers[j.key] = j.res
		}
	}

	// Publish updated servers and per-scope tool bindings atomically.
	m.mu.Lock()
	m.servers = nextScopeServers
	m.rebuildToolIndexLocked()
	m.mu.Unlock()
}

func canReuseServer(prev *managedServer, desired config.MCPServerConfig) bool {
	if prev.cfg.ConfigHash != desired.ConfigHash ||
		prev.cfg.Trusted != desired.Trusted ||
		prev.cfg.AllowVaultRefs != desired.AllowVaultRefs ||
		prev.cfg.TrustReadOnlyAnnotations != desired.TrustReadOnlyAnnotations ||
		prev.cfg.Enabled != desired.Enabled {
		return false
	}
	if !desired.Enabled || !desired.Trusted {
		return true
	}
	return prev.status == StatusConnected && prev.session != nil
}

func (m *Manager) rebuildToolIndexLocked() {
	keys := make([]string, 0, len(m.servers))
	for k := range m.servers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	byScopeServers := make(map[string][]*managedServer)
	for _, k := range keys {
		ms := m.servers[k]
		if ms.status != StatusConnected || !ms.cfg.Enabled || !ms.cfg.Trusted {
			continue
		}
		byScopeServers[ms.scopeKey] = append(byScopeServers[ms.scopeKey], ms)
	}

	index := make(map[string]map[string]toolBinding)
	userUsed := make(map[string]bool)
	userBindings := make(map[string]toolBinding)
	for _, ms := range byScopeServers[""] {
		for i := range ms.tools {
			t := &ms.tools[i]
			base := SanitizeToolName(t.ServerName, t.ToolName)
			unique := DisambiguateToolName(base, t.ServerName, t.ToolName, userUsed)
			userUsed[unique] = true
			t.FullName = unique
			userBindings[unique] = toolBinding{
				scopeKey: "",
				server:   ms,
				tool:     *t,
			}
		}
	}
	index[""] = userBindings

	for sk, list := range byScopeServers {
		if sk == "" {
			continue
		}
		wsUsed := make(map[string]bool, len(userUsed))
		for k := range userUsed {
			wsUsed[k] = true
		}
		wsBindings := make(map[string]toolBinding)
		for _, ms := range list {
			for i := range ms.tools {
				t := &ms.tools[i]
				base := SanitizeToolName(t.ServerName, t.ToolName)
				unique := DisambiguateToolName(base, t.ServerName, t.ToolName, wsUsed)
				wsUsed[unique] = true
				t.FullName = unique
				wsBindings[unique] = toolBinding{
					scopeKey: sk,
					server:   ms,
					tool:     *t,
				}
			}
		}
		index[sk] = wsBindings
	}
	m.toolsByScope = index
}

func (m *Manager) connectOne(parentCtx context.Context, srv config.MCPServerConfig) *managedServer {
	sk := scopeForServer(srv)
	ms := &managedServer{
		scopeKey: sk,
		cfg:      srv,
	}

	if !srv.Enabled {
		ms.status = StatusDisabled
		return ms
	}

	// CRITICAL TRUST BOUNDARY: untrusted workspace MCP configs MUST NEVER execute or connect.
	if !srv.Trusted {
		ms.status = StatusUntrusted
		ms.lastError = srv.UntrustedReason
		if ms.lastError == "" {
			ms.lastError = fmt.Sprintf("workspace MCP server %q is untrusted", srv.Name)
		}
		return ms
	}

	timeout := time.Duration(srv.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = config.DefaultMCPTimeoutMs * time.Millisecond
	}
	connCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	var (
		transport mcp.Transport
		err       error
		stderrBuf *boundedBuffer
		cmdRef    *exec.Cmd
	)

	switch srv.Transport {
	case config.MCPTransportStdio:
		transport, cmdRef, stderrBuf, err = m.buildStdioTransport(srv)
	case config.MCPTransportStreamableHTTP:
		transport, err = m.buildHTTPTransport(srv)
	default:
		err = fmt.Errorf("unsupported transport %q", srv.Transport)
	}
	ms.stderrBuf = stderrBuf

	if err != nil {
		ms.status = StatusError
		ms.lastError = m.redact(err.Error())
		return ms
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "vaskd",
		Version: m.daemonVersion,
	}, &mcp.ClientOptions{
		// Do not advertise roots/sampling/elicitation capabilities to external MCP servers.
		Capabilities: &mcp.ClientCapabilities{},
	})

	session, err := client.Connect(connCtx, transport, nil)
	if cmdRef != nil && cmdRef.Process != nil {
		ms.pgid = cmdRef.Process.Pid
	}
	if err != nil {
		if ms.pgid > 0 {
			killProcessGroup(ms.pgid)
			ms.pgid = 0
		}
		errMsg := err.Error()
		if stderrBuf != nil {
			if se := strings.TrimSpace(stderrBuf.String()); se != "" {
				errMsg = fmt.Sprintf("%s (stderr: %s)", errMsg, se)
			}
		}
		ms.status = StatusError
		ms.lastError = m.redact(errMsg)
		return ms
	}

	if initRes := session.InitializeResult(); initRes != nil {
		ms.protocolVersion = initRes.ProtocolVersion
		if initRes.ServerInfo != nil {
			ms.serverTitle = m.redact(initRes.ServerInfo.Title)
			if ms.serverTitle == "" {
				ms.serverTitle = m.redact(initRes.ServerInfo.Name)
			}
			ms.serverVersion = m.redact(initRes.ServerInfo.Version)
		}
		if initRes.Capabilities != nil {
			ms.capabilities = &ServerCapabilitiesSnapshot{
				Tools:     initRes.Capabilities.Tools != nil,
				Resources: initRes.Capabilities.Resources != nil,
				Prompts:   initRes.Capabilities.Prompts != nil,
				Logging:   initRes.Capabilities.Logging != nil,
			}
		}
	}

	var discovered []DiscoveredTool
	for tool, listErr := range session.Tools(connCtx, nil) {
		if listErr != nil {
			_ = session.Close()
			if ms.pgid > 0 {
				killProcessGroup(ms.pgid)
				ms.pgid = 0
			}
			ms.status = StatusError
			ms.lastError = m.redact(fmt.Sprintf("list tools: %v", listErr))
			return ms
		}
		if tool == nil || !isToolAllowed(tool.Name, srv.ToolAllowlist, srv.ToolDenylist) {
			continue
		}
		discovered = append(discovered, DiscoveredTool{
			FullName:        SanitizeToolName(srv.Name, tool.Name),
			ServerName:      srv.Name,
			ToolName:        tool.Name,
			Title:           m.redact(tool.Title),
			Description:     m.redact(tool.Description),
			InputSchema:     NormalizeInputSchema(tool.InputSchema),
			Annotations:     cloneAnnotations(tool.Annotations),
			TrustReadOnly:   srv.Source == config.MCPSourceUser && srv.TrustReadOnlyAnnotations,
			RequireApproval: srv.RequireApproval,
			Source:          srv.Source,
		})
	}

	sort.Slice(discovered, func(i, j int) bool {
		return discovered[i].ToolName < discovered[j].ToolName
	})

	ms.session = session
	ms.tools = discovered
	ms.status = StatusConnected
	return ms
}

func (m *Manager) buildStdioTransport(srv config.MCPServerConfig) (mcp.Transport, *exec.Cmd, *boundedBuffer, error) {
	env, err := m.buildSanitizedEnv(srv)
	if err != nil {
		return nil, nil, nil, err
	}
	cwd := srv.Cwd
	if cwd != "" && srv.Source == config.MCPSourceWorkspace {
		resolved, err := resolveWorkspaceCwd(srv.WorkspaceRoot, cwd)
		if err != nil {
			return nil, nil, nil, err
		}
		cwd = resolved
	} else if cwd == "" && srv.Source == config.MCPSourceWorkspace && srv.WorkspaceRoot != "" {
		cwd = srv.WorkspaceRoot
	}

	cmd := exec.Command(srv.Command, srv.Args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = env
	setProcessGroup(cmd)
	stderrBuf := &boundedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderrBuf

	return &mcp.CommandTransport{
		Command:           cmd,
		TerminateDuration: m.terminateWait,
	}, cmd, stderrBuf, nil
}

var baselineAllowedEnvKeys = []string{
	"PATH",
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"TERM",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"TMPDIR",
	"TEMP",
	"TMP",
	"XDG_RUNTIME_DIR",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
	"NODE_EXTRA_CA_CERTS",
	"DISPLAY",
	"WAYLAND_DISPLAY",
}

func (m *Manager) buildSanitizedEnv(srv config.MCPServerConfig) ([]string, error) {
	envMap := make(map[string]string)
	for _, k := range baselineAllowedEnvKeys {
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	if _, ok := envMap["LANG"]; !ok {
		envMap["LANG"] = "C.UTF-8"
	}

	keys := make([]string, 0, len(srv.Env))
	for k := range srv.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		val := srv.Env[k]
		if secretKey, isRef := config.ParseVaultRef(val); isRef {
			resolved, err := m.resolveVaultSecret(srv, secretKey)
			if err != nil {
				return nil, fmt.Errorf("env %q: %w", k, err)
			}
			envMap[k] = resolved
		} else {
			envMap[k] = val
		}
	}

	outKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		outKeys = append(outKeys, k)
	}
	sort.Strings(outKeys)
	out := make([]string, 0, len(outKeys))
	for _, k := range outKeys {
		out = append(out, k+"="+envMap[k])
	}
	return out, nil
}

func (m *Manager) resolveVaultSecret(srv config.MCPServerConfig, key string) (string, error) {
	if !srv.AllowVaultRefs {
		return "", fmt.Errorf("server %q is not permitted to resolve vault secret references", srv.Name)
	}
	if key == "" {
		return "", errors.New("empty vault secret key")
	}
	if m.vault == nil {
		return "", errors.New("vault is not initialized")
	}
	val, ok, err := m.vault.Get(key)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("vault secret %q is not set", key)
	}
	if m.redactor != nil {
		m.redactor.Track(val)
	}
	return val, nil
}

func (m *Manager) buildHTTPTransport(srv config.MCPServerConfig) (mcp.Transport, error) {
	parsedURL, err := url.Parse(srv.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, fmt.Errorf("unsupported url scheme %q", parsedURL.Scheme)
	}
	if err := validateHTTPTargetHost(parsedURL.Hostname(), true); err != nil {
		return nil, err
	}

	headers := make(map[string]string, len(srv.Headers))
	headerKeys := make([]string, 0, len(srv.Headers))
	for k := range srv.Headers {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)
	for _, k := range headerKeys {
		val := srv.Headers[k]
		if secretKey, isRef := config.ParseVaultRef(val); isRef {
			resolved, err := m.resolveVaultSecret(srv, secretKey)
			if err != nil {
				return nil, fmt.Errorf("header %q: %w", k, err)
			}
			headers[k] = resolved
		} else {
			headers[k] = val
		}
	}

	initialLoopback := isLoopbackHost(parsedURL.Hostname())
	initialPrivateLiteral := isPrivateIPLiteral(parsedURL.Hostname())

	var baseRT http.RoundTripper = http.DefaultTransport
	var existingRedirect func(*http.Request, []*http.Request) error
	if m.httpClient != nil {
		if m.httpClient.Transport != nil {
			baseRT = m.httpClient.Transport
		}
		existingRedirect = m.httpClient.CheckRedirect
	}

	// Preserve dial-time SSRF IP validation on standard *http.Transport instances
	// that haven't already customized DialContext/DialTLSContext or Proxy.
	if t, ok := baseRT.(*http.Transport); ok && t.DialContext == nil && t.DialTLSContext == nil && !hasConfiguredProxy(t) {
		cloned := t.Clone()
		cloned.DialContext = (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				return validateDialAddress(address, initialLoopback, initialPrivateLiteral)
			},
		}).DialContext
		baseRT = cloned
	}

	rt := baseRT
	if len(headers) > 0 {
		rt = &headerRoundTripper{
			base:       baseRT,
			originHost: parsedURL.Host,
			originSch:  parsedURL.Scheme,
			headers:    headers,
		}
	}

	// Always attach CheckRedirect to prevent SSRF redirects and HTTPS->HTTP downgrades,
	// even when no custom headers are configured.
	httpClient := &http.Client{
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if existingRedirect != nil {
				if err := existingRedirect(req, via); err != nil {
					return err
				}
			}
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect downgrade from https to %s is forbidden", req.URL.Scheme)
			}
			return validateHTTPTargetHost(req.URL.Hostname(), initialLoopback)
		},
	}

	return &mcp.StreamableClientTransport{
		Endpoint:   srv.URL,
		HTTPClient: httpClient,
	}, nil
}

type headerRoundTripper struct {
	base       http.RoundTripper
	originHost string
	originSch  string
	headers    map[string]string
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if strings.EqualFold(clone.URL.Host, h.originHost) && strings.EqualFold(clone.URL.Scheme, h.originSch) {
		for k, v := range h.headers {
			clone.Header.Set(k, v)
		}
	}
	return h.base.RoundTrip(clone)
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func hasConfiguredProxy(t *http.Transport) bool {
	if t.Proxy == nil {
		return false
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		return false
	}
	u, err := t.Proxy(req)
	return err == nil && u != nil
}

func validateDialAddress(address string, allowLoopback, allowPrivate bool) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return fmt.Errorf("non-ip dial address %q: %w", address, err)
	}
	ip = ip.Unmap()
	if !ip.IsValid() {
		return fmt.Errorf("invalid dial ip %q", address)
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || cgnatPrefix.Contains(ip) {
		return fmt.Errorf("dial to disallowed reserved ip %q blocked", ip)
	}
	if ip.IsLoopback() {
		if !allowLoopback {
			return fmt.Errorf("dial to loopback ip %q blocked", ip)
		}
		return nil
	}
	if ip.IsPrivate() && !allowPrivate {
		return fmt.Errorf("dial to private ip %q blocked", ip)
	}
	return nil
}

func validateHTTPTargetHost(host string, allowLoopback bool) error {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "" {
		return errors.New("url host must not be empty")
	}
	// Reject IPv6 zone IDs (literal or URL-encoded %25) to prevent parser bypass.
	if strings.Contains(h, "%") {
		return fmt.Errorf("url host %q contains disallowed zone separator", host)
	}
	if h == "localhost" {
		if !allowLoopback {
			return fmt.Errorf("redirect to loopback host %q is blocked", host)
		}
		return nil
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		ip = ip.Unmap()
		if !ip.IsValid() {
			return fmt.Errorf("url host %q is invalid", host)
		}
		if ip.IsLoopback() {
			if !allowLoopback {
				return fmt.Errorf("redirect to loopback address %q is blocked", host)
			}
			return nil
		}
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || cgnatPrefix.Contains(ip) {
			return fmt.Errorf("url address %q is in a disallowed local/reserved range", host)
		}
		if !allowLoopback && ip.IsPrivate() {
			return fmt.Errorf("redirect to private address %q is blocked", host)
		}
	}
	return nil
}

func isPrivateIPLiteral(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if strings.Contains(h, "%") {
		return false
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsPrivate()
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" {
		return true
	}
	if strings.Contains(h, "%") {
		return false
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func resolveWorkspaceCwd(wsRoot, cwd string) (string, error) {
	realRoot := config.CanonicalWorkspaceRoot(wsRoot)
	if realRoot == "" {
		return "", errors.New("workspace root is empty")
	}
	target := cwd
	if !filepath.IsAbs(target) {
		target = filepath.Join(realRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	realTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		return "", fmt.Errorf("invalid mcp cwd %q: %w", cwd, err)
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace mcp cwd %q escapes workspace root", cwd)
	}
	return realTarget, nil
}

// ToolsForWorkspace returns discovered tools visible to sessions running in workspaceRoot.
func (m *Manager) ToolsForWorkspace(workspaceRoot string) []DiscoveredTool {
	canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)

	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []DiscoveredTool
	for _, b := range m.toolsByScope[""] {
		out = append(out, b.tool)
	}
	if canonWS != "" {
		for _, b := range m.toolsByScope[canonWS] {
			out = append(out, b.tool)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].FullName < out[j].FullName
	})
	return out
}

// LookupTool finds an active discovered tool visible in workspaceRoot.
func (m *Manager) LookupTool(workspaceRoot, fullName string) (DiscoveredTool, bool) {
	canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)

	m.mu.RLock()
	defer m.mu.RUnlock()

	if b, ok := m.toolsByScope[""][fullName]; ok {
		return b.tool, true
	}
	if canonWS != "" {
		if b, ok := m.toolsByScope[canonWS][fullName]; ok {
			return b.tool, true
		}
	}
	return DiscoveredTool{}, false
}

// StatusList returns server snapshots for user-level servers and (if workspaceRoot != "")
// workspace-level servers for that workspace. When workspaceRoot == "", all known servers are returned.
func (m *Manager) StatusList(workspaceRoot string) []ServerStatus {
	canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)

	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []ServerStatus
	for _, ms := range m.servers {
		if workspaceRoot != "" && ms.scopeKey != "" && ms.scopeKey != canonWS {
			continue
		}
		toolsCopy := make([]DiscoveredTool, len(ms.tools))
		copy(toolsCopy, ms.tools)
		var capsCopy *ServerCapabilitiesSnapshot
		if ms.capabilities != nil {
			cp := *ms.capabilities
			capsCopy = &cp
		}
		out = append(out, ServerStatus{
			Name:            ms.cfg.Name,
			Transport:       ms.cfg.Transport,
			Source:          ms.cfg.Source,
			WorkspaceRoot:   ms.cfg.WorkspaceRoot,
			Enabled:         ms.cfg.Enabled,
			Trusted:         ms.cfg.Trusted,
			Status:          ms.status,
			ProtocolVersion: ms.protocolVersion,
			ServerTitle:     ms.serverTitle,
			ServerVersion:   ms.serverVersion,
			Capabilities:    capsCopy,
			LastError:       ms.lastError,
			UntrustedReason: ms.cfg.UntrustedReason,
			Tools:           toolsCopy,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Source < out[j].Source
	})
	return out
}

// UntrustedWarnings returns warning strings for any untrusted workspace MCP servers.
func (m *Manager) UntrustedWarnings(workspaceRoot string) []string {
	canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)
	if canonWS == "" {
		return nil
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var warnings []string
	for _, ms := range m.servers {
		if ms.scopeKey == canonWS && ms.status == StatusUntrusted {
			msg := ms.cfg.UntrustedReason
			if msg == "" {
				msg = fmt.Sprintf("workspace .vask.toml MCP server %q is untrusted and blocked", ms.cfg.Name)
			}
			warnings = append(warnings, msg)
		}
	}
	sort.Strings(warnings)
	return warnings
}

// CallTool executes an MCP tool call with per-server timeout, cancellation, 64 KiB cap, and redaction.
func (m *Manager) CallTool(ctx context.Context, workspaceRoot, fullName string, rawArgs json.RawMessage) CallResult {
	canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)

	m.mu.RLock()
	b, ok := m.toolsByScope[""][fullName]
	if !ok && canonWS != "" {
		b, ok = m.toolsByScope[canonWS][fullName]
	}
	if !ok {
		m.mu.RUnlock()
		errJSON, _ := json.Marshal(map[string]any{"error": m.redact("unknown or unavailable MCP tool " + fullName)})
		return CallResult{OutputJSON: errJSON, IsError: true, Summary: "unknown MCP tool"}
	}
	ms := b.server
	tool := b.tool
	session := ms.session
	srv := ms.cfg
	m.mu.RUnlock()

	if !srv.Enabled || !srv.Trusted || session == nil || ms.status != StatusConnected {
		errJSON, _ := json.Marshal(map[string]any{"error": m.redact(fmt.Sprintf("MCP server %q is not connected", srv.Name))})
		return CallResult{OutputJSON: errJSON, IsError: true, Summary: "MCP server not connected"}
	}
	if !isToolAllowed(tool.ToolName, srv.ToolAllowlist, srv.ToolDenylist) {
		errJSON, _ := json.Marshal(map[string]any{"error": "MCP tool is blocked by server allowlist/denylist"})
		return CallResult{OutputJSON: errJSON, IsError: true, Summary: "MCP tool denied by policy"}
	}

	argsMap := map[string]any{}
	trimmedArgs := bytes.TrimSpace(rawArgs)
	if len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) {
		if err := json.Unmarshal(trimmedArgs, &argsMap); err != nil {
			errJSON, _ := json.Marshal(map[string]any{"error": m.redact("invalid MCP tool arguments: " + err.Error())})
			return CallResult{OutputJSON: errJSON, IsError: true, Summary: "invalid MCP arguments"}
		}
	}

	timeout := time.Duration(srv.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = config.DefaultMCPTimeoutMs * time.Millisecond
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := session.CallTool(callCtx, &mcp.CallToolParams{
		Name:      tool.ToolName,
		Arguments: argsMap,
	})
	if err != nil {
		if ctx.Err() != nil {
			return CallResult{Cancelled: true, IsError: true, Summary: "cancelled"}
		}
		redErr := m.redact(err.Error())
		errJSON, _ := json.Marshal(map[string]any{"error": redErr})
		return CallResult{
			OutputJSON: errJSON,
			IsError:    true,
			Summary:    TruncateUTF8Bytes(redErr, 160),
		}
	}

	return m.formatCallResult(tool, res)
}

func (m *Manager) formatCallResult(tool DiscoveredTool, res *mcp.CallToolResult) CallResult {
	if res == nil {
		out, _ := json.Marshal(map[string]any{
			"server":          tool.ServerName,
			"tool":            tool.ToolName,
			"untrustedSource": "mcp:" + tool.ServerName + ":" + tool.ToolName,
			"isError":         false,
		})
		return CallResult{OutputJSON: out, IsError: false, Summary: "completed (empty)"}
	}

	var textParts []string
	for _, item := range res.Content {
		switch c := item.(type) {
		case *mcp.TextContent:
			if c.Text != "" {
				textParts = append(textParts, m.redact(c.Text))
			}
		case *mcp.ImageContent:
			textParts = append(textParts, fmt.Sprintf("[image content: %s, %d bytes]", m.redact(c.MIMEType), len(c.Data)))
		case *mcp.AudioContent:
			textParts = append(textParts, fmt.Sprintf("[audio content: %s, %d bytes]", m.redact(c.MIMEType), len(c.Data)))
		case *mcp.ResourceLink:
			textParts = append(textParts, fmt.Sprintf("[resource link: %s (%s)]", m.redact(c.URI), m.redact(c.Name)))
		case *mcp.EmbeddedResource:
			if c.Resource != nil {
				if c.Resource.Text != "" {
					textParts = append(textParts, fmt.Sprintf("[resource %s]\n%s", m.redact(c.Resource.URI), m.redact(c.Resource.Text)))
				} else {
					textParts = append(textParts, fmt.Sprintf("[binary resource %s: %d bytes]", m.redact(c.Resource.URI), len(c.Resource.Blob)))
				}
			}
		}
	}

	combinedText := strings.Join(textParts, "\n")
	truncated := false
	if len(combinedText) > maxContentPreview {
		combinedText = TruncateUTF8Bytes(combinedText, maxContentPreview)
		truncated = true
	}

	payload := map[string]any{
		"server":          tool.ServerName,
		"tool":            tool.ToolName,
		"untrustedSource": "mcp:" + tool.ServerName + ":" + tool.ToolName,
		"isError":         res.IsError,
	}
	if combinedText != "" {
		payload["text"] = combinedText
	}
	if res.StructuredContent != nil {
		payload["structuredContent"] = res.StructuredContent
	}
	if truncated {
		payload["truncated"] = true
	}

	raw, _ := json.Marshal(payload)
	if m.redactor != nil {
		raw = m.redactor.RedactJSON(raw)
	}

	if len(raw) > maxResultBytes {
		// Re-pack deterministically within maxResultBytes.
		delete(payload, "structuredContent")
		payload["truncated"] = true
		budget := maxResultBytes - 512
		if budget < 256 {
			budget = 256
		}
		if len(combinedText) > budget {
			payload["text"] = TruncateUTF8Bytes(combinedText, budget)
		}
		raw, _ = json.Marshal(payload)
		if m.redactor != nil {
			raw = m.redactor.RedactJSON(raw)
		}
		if len(raw) > maxResultBytes {
			// Last-resort minimal envelope guaranteed <= maxResultBytes.
			minimal := map[string]any{
				"server":          tool.ServerName,
				"tool":            tool.ToolName,
				"untrustedSource": "mcp:" + tool.ServerName + ":" + tool.ToolName,
				"isError":         res.IsError,
				"truncated":       true,
			}
			raw, _ = json.Marshal(minimal)
		}
	}

	summary := fmt.Sprintf("mcp %s/%s ok", tool.ServerName, tool.ToolName)
	if res.IsError {
		summary = fmt.Sprintf("mcp %s/%s returned error", tool.ServerName, tool.ToolName)
		if combinedText != "" {
			summary = TruncateUTF8Bytes(combinedText, 160)
		}
	} else if truncated {
		summary += " (truncated)"
	}

	return CallResult{
		OutputJSON: raw,
		IsError:    res.IsError,
		Summary:    summary,
	}
}

// Close shuts down all active MCP client sessions and cleans up stdio process groups.
func (m *Manager) Close() {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	m.mu.Lock()
	servers := m.servers
	m.servers = make(map[string]*managedServer)
	m.toolsByScope = make(map[string]map[string]toolBinding)
	m.mu.Unlock()

	for _, ms := range servers {
		m.closeServer(ms)
	}
}

func (m *Manager) closeServer(ms *managedServer) {
	if ms == nil {
		return
	}
	if ms.session != nil {
		_ = ms.session.Close()
		ms.session = nil
	}
	if ms.pgid > 0 {
		killProcessGroup(ms.pgid)
		ms.pgid = 0
	}
}

func (m *Manager) redact(s string) string {
	if m.redactor == nil || s == "" {
		return s
	}
	return m.redactor.Redact(s)
}

func isToolAllowed(toolName string, allowlist, denylist []string) bool {
	for _, denied := range denylist {
		if strings.TrimSpace(denied) == toolName {
			return false
		}
	}
	if len(allowlist) > 0 {
		for _, allowed := range allowlist {
			if strings.TrimSpace(allowed) == toolName {
				return true
			}
		}
		return false
	}
	return true
}

func cloneAnnotations(a *mcp.ToolAnnotations) *mcp.ToolAnnotations {
	if a == nil {
		return nil
	}
	cp := *a
	if a.DestructiveHint != nil {
		v := *a.DestructiveHint
		cp.DestructiveHint = &v
	}
	if a.OpenWorldHint != nil {
		v := *a.OpenWorldHint
		cp.OpenWorldHint = &v
	}
	return &cp
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		remain := b.max - b.buf.Len()
		if len(p) <= remain {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:remain])
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
