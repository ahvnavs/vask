package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	MCPTransportStdio          = "stdio"
	MCPTransportStreamableHTTP = "streamable_http"
	DefaultMCPTimeoutMs        = 30000

	MCPSourceUser      = "user"
	MCPSourceWorkspace = "workspace"

	trustedMCPFileName = "trusted_mcp.json"
)

// MCPServerConfig configures a single MCP server connection in vask.toml / .vask.toml.
type MCPServerConfig struct {
	Name                     string
	Transport                string
	Enabled                  bool
	TimeoutMs                int
	Command                  string
	Args                     []string
	Cwd                      string
	Env                      map[string]string
	URL                      string
	Headers                  map[string]string
	ToolAllowlist            []string
	ToolDenylist             []string
	RequireApproval          string // "" or "always"
	TrustReadOnlyAnnotations bool

	Source          string // "user" or "workspace"
	WorkspaceRoot   string // canonical workspace root if Source == "workspace"
	Trusted         bool   // true for user servers, or pinned trusted workspace servers
	AllowVaultRefs  bool   // true for user servers, or workspace servers trusted with --allow-vault
	ConfigHash      string // deterministic sha256 fingerprint of server definition
	UntrustedReason string
}

type rawMCPBlock struct {
	Servers map[string]rawMCPServerConfig `toml:"servers"`
}

type rawMCPServerConfig struct {
	Name                     string            `toml:"name"`
	Transport                string            `toml:"transport"`
	Enabled                  *bool             `toml:"enabled"`
	TimeoutMs                int               `toml:"timeout_ms"`
	Command                  string            `toml:"command"`
	Args                     []string          `toml:"args"`
	Cwd                      string            `toml:"cwd"`
	Env                      map[string]string `toml:"env"`
	URL                      string            `toml:"url"`
	Headers                  map[string]string `toml:"headers"`
	ToolAllowlist            []string          `toml:"tool_allowlist"`
	ToolDenylist             []string          `toml:"tool_denylist"`
	RequireApproval          string            `toml:"require_approval"`
	TrustReadOnlyAnnotations bool              `toml:"trust_readonly_annotations"`
}

// ParseVaultRef reports whether value is an explicit "vault:<KEY_NAME>" reference.
func ParseVaultRef(value string) (key string, ok bool) {
	if !strings.HasPrefix(value, "vault:") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(value, "vault:")), true
}

// HasVaultRefs reports whether any env or header entry uses a "vault:" reference.
func (s MCPServerConfig) HasVaultRefs() bool {
	for _, v := range s.Env {
		if _, ok := ParseVaultRef(v); ok {
			return true
		}
	}
	for _, v := range s.Headers {
		if _, ok := ParseVaultRef(v); ok {
			return true
		}
	}
	return false
}

func normalizeMCPTransport(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "stdio":
		return MCPTransportStdio, true
	case "streamable_http", "streamable-http", "http":
		return MCPTransportStreamableHTTP, true
	default:
		return "", false
	}
}

func normalizeMCPServerConfig(fallbackName string, raw rawMCPServerConfig, source, wsRoot string) (MCPServerConfig, error) {
	name := strings.TrimSpace(raw.Name)
	if name == "" {
		name = strings.TrimSpace(fallbackName)
	}
	if name == "" {
		return MCPServerConfig{}, errors.New("mcp server entry requires a non-empty name")
	}

	transport, ok := normalizeMCPTransport(raw.Transport)
	if !ok {
		return MCPServerConfig{}, fmt.Errorf("mcp server %q has invalid transport %q (expected stdio or streamable_http)", name, raw.Transport)
	}

	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}

	timeoutMs := raw.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = DefaultMCPTimeoutMs
	}

	reqApproval := strings.ToLower(strings.TrimSpace(raw.RequireApproval))
	switch reqApproval {
	case "", "default", "tiered":
		reqApproval = ""
	case "always":
		reqApproval = "always"
	default:
		return MCPServerConfig{}, fmt.Errorf("mcp server %q has invalid require_approval %q (expected \"\" or \"always\")", name, raw.RequireApproval)
	}

	cmd := strings.TrimSpace(raw.Command)
	rawURL := strings.TrimSpace(raw.URL)
	if enabled {
		switch transport {
		case MCPTransportStdio:
			if cmd == "" {
				return MCPServerConfig{}, fmt.Errorf("mcp server %q (stdio) requires command", name)
			}
		case MCPTransportStreamableHTTP:
			if rawURL == "" {
				return MCPServerConfig{}, fmt.Errorf("mcp server %q (streamable_http) requires url", name)
			}
			parsed, err := url.Parse(rawURL)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return MCPServerConfig{}, fmt.Errorf("mcp server %q has invalid http/https url %q", name, rawURL)
			}
		}
	}

	// Only user-configured servers may enable trust_readonly_annotations.
	trustRO := raw.TrustReadOnlyAnnotations && source == MCPSourceUser

	srv := MCPServerConfig{
		Name:                     name,
		Transport:                transport,
		Enabled:                  enabled,
		TimeoutMs:                timeoutMs,
		Command:                  cmd,
		Args:                     cloneStrings(raw.Args),
		Cwd:                      strings.TrimSpace(raw.Cwd),
		Env:                      cloneStringMap(raw.Env),
		URL:                      rawURL,
		Headers:                  cloneStringMap(raw.Headers),
		ToolAllowlist:            cloneStrings(raw.ToolAllowlist),
		ToolDenylist:             cloneStrings(raw.ToolDenylist),
		RequireApproval:          reqApproval,
		TrustReadOnlyAnnotations: trustRO,
		Source:                   source,
		WorkspaceRoot:            wsRoot,
		Trusted:                  source == MCPSourceUser,
		AllowVaultRefs:           source == MCPSourceUser,
	}
	srv.ConfigHash = computeMCPConfigHash(srv)
	if source == MCPSourceWorkspace {
		srv.UntrustedReason = fmt.Sprintf("workspace .vask.toml MCP server %q is untrusted; run `vask mcp trust %s` to approve", name, name)
	}
	return srv, nil
}

func computeMCPConfigHash(s MCPServerConfig) string {
	type canonical struct {
		Name            string            `json:"name"`
		Transport       string            `json:"transport"`
		Enabled         bool              `json:"enabled"`
		TimeoutMs       int               `json:"timeoutMs"`
		Command         string            `json:"command"`
		Args            []string          `json:"args"`
		Cwd             string            `json:"cwd"`
		Env             map[string]string `json:"env"`
		URL             string            `json:"url"`
		Headers         map[string]string `json:"headers"`
		ToolAllowlist   []string          `json:"toolAllowlist"`
		ToolDenylist    []string          `json:"toolDenylist"`
		RequireApproval string            `json:"requireApproval"`
	}
	b, _ := json.Marshal(canonical{
		Name:            s.Name,
		Transport:       s.Transport,
		Enabled:         s.Enabled,
		TimeoutMs:       s.TimeoutMs,
		Command:         s.Command,
		Args:            s.Args,
		Cwd:             s.Cwd,
		Env:             s.Env,
		URL:             s.URL,
		Headers:         s.Headers,
		ToolAllowlist:   s.ToolAllowlist,
		ToolDenylist:    s.ToolDenylist,
		RequireApproval: s.RequireApproval,
	})
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// TrustedMCPStore stores user-approved workspace MCP server definitions in ~/.config/vask/trusted_mcp.json.
type TrustedMCPStore struct {
	Version int               `json:"version"`
	Entries []TrustedMCPEntry `json:"entries"`
}

// TrustedMCPEntry pins a specific workspace MCP server configuration hash.
type TrustedMCPEntry struct {
	WorkspaceRoot   string `json:"workspaceRoot"`
	ServerName      string `json:"serverName"`
	ConfigHash      string `json:"configHash"`
	AllowVaultRefs  bool   `json:"allowVaultRefs,omitempty"`
	TrustedAtUnixMs int64  `json:"trustedAtUnixMs"`
}

// CanonicalWorkspaceRoot resolves an absolute symlink-clean path for workspace trust matching.
func CanonicalWorkspaceRoot(workspaceRoot string) string {
	trimmed := strings.TrimSpace(workspaceRoot)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return trimmed
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return realPath
	}
	return abs
}

// LoadTrustedMCP reads ~/.config/vask/trusted_mcp.json. Missing files return an empty store.
func LoadTrustedMCP(configDir string) (TrustedMCPStore, error) {
	if strings.TrimSpace(configDir) == "" {
		configDir = DefaultConfigDir()
	}
	path := filepath.Join(configDir, trustedMCPFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return TrustedMCPStore{Version: 1}, nil
		}
		return TrustedMCPStore{}, fmt.Errorf("read %s: %w", path, err)
	}
	var store TrustedMCPStore
	if err := json.Unmarshal(raw, &store); err != nil {
		return TrustedMCPStore{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if store.Version == 0 {
		store.Version = 1
	}
	return store, nil
}

// SaveTrustedMCP atomically writes ~/.config/vask/trusted_mcp.json with 0600 permissions.
func SaveTrustedMCP(configDir string, store TrustedMCPStore) error {
	if strings.TrimSpace(configDir) == "" {
		configDir = DefaultConfigDir()
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	if store.Version == 0 {
		store.Version = 1
	}
	if store.Entries == nil {
		store.Entries = []TrustedMCPEntry{}
	}
	sort.Slice(store.Entries, func(i, j int) bool {
		if store.Entries[i].WorkspaceRoot != store.Entries[j].WorkspaceRoot {
			return store.Entries[i].WorkspaceRoot < store.Entries[j].WorkspaceRoot
		}
		return store.Entries[i].ServerName < store.Entries[j].ServerName
	})
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	target := filepath.Join(configDir, trustedMCPFileName)
	tmp, err := os.CreateTemp(configDir, ".tmp-trusted-mcp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// TrustWorkspaceMCPServer records explicit trust for a workspace .vask.toml MCP server.
func TrustWorkspaceMCPServer(configDir, workspaceRoot, serverName string, allowVault bool) (MCPServerConfig, error) {
	canonWS := CanonicalWorkspaceRoot(workspaceRoot)
	if canonWS == "" {
		return MCPServerConfig{}, errors.New("workspaceRoot must not be empty")
	}
	cfg, err := Load(configDir, canonWS, CLIOverrides{})
	if err != nil {
		return MCPServerConfig{}, err
	}
	srv, ok := cfg.MCPServers[serverName]
	if !ok {
		return MCPServerConfig{}, fmt.Errorf("mcp server %q is not defined in workspace %s", serverName, canonWS)
	}
	if srv.Source == MCPSourceUser {
		return srv, nil
	}

	store, err := LoadTrustedMCP(configDir)
	if err != nil {
		return MCPServerConfig{}, err
	}
	entry := TrustedMCPEntry{
		WorkspaceRoot:   canonWS,
		ServerName:      srv.Name,
		ConfigHash:      srv.ConfigHash,
		AllowVaultRefs:  allowVault,
		TrustedAtUnixMs: time.Now().UnixMilli(),
	}
	replaced := false
	for i := range store.Entries {
		if store.Entries[i].WorkspaceRoot == canonWS && store.Entries[i].ServerName == srv.Name {
			store.Entries[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		store.Entries = append(store.Entries, entry)
	}
	if err := SaveTrustedMCP(configDir, store); err != nil {
		return MCPServerConfig{}, err
	}

	srv.Trusted = true
	srv.AllowVaultRefs = allowVault
	srv.UntrustedReason = ""
	return srv, nil
}

// UntrustWorkspaceMCPServer removes any trust entry for a workspace MCP server.
func UntrustWorkspaceMCPServer(configDir, workspaceRoot, serverName string) (bool, error) {
	canonWS := CanonicalWorkspaceRoot(workspaceRoot)
	if canonWS == "" {
		return false, errors.New("workspaceRoot must not be empty")
	}
	store, err := LoadTrustedMCP(configDir)
	if err != nil {
		return false, err
	}
	kept := make([]TrustedMCPEntry, 0, len(store.Entries))
	removed := false
	for _, e := range store.Entries {
		if e.WorkspaceRoot == canonWS && e.ServerName == serverName {
			removed = true
			continue
		}
		kept = append(kept, e)
	}
	if !removed {
		return false, nil
	}
	store.Entries = kept
	if err := SaveTrustedMCP(configDir, store); err != nil {
		return false, err
	}
	return true, nil
}

func applyWorkspaceMCPTrust(cfg *Config, configDir, workspaceRoot string) {
	canonWS := CanonicalWorkspaceRoot(workspaceRoot)
	if len(cfg.MCPServers) == 0 {
		return
	}
	trustStore, trustErr := LoadTrustedMCP(configDir)
	if trustErr != nil {
		cfg.MCPWarnings = append(cfg.MCPWarnings, fmt.Sprintf("failed to load %s; treating all workspace MCP servers as untrusted: %v", trustedMCPFileName, trustErr))
	}

	byKey := make(map[string]TrustedMCPEntry, len(trustStore.Entries))
	for _, e := range trustStore.Entries {
		byKey[e.WorkspaceRoot+"\x00"+e.ServerName] = e
	}

	for name, srv := range cfg.MCPServers {
		if srv.Source != MCPSourceWorkspace {
			continue
		}
		if trustErr != nil {
			srv.Trusted = false
			srv.AllowVaultRefs = false
			cfg.MCPServers[name] = srv
			continue
		}
		entry, ok := byKey[canonWS+"\x00"+srv.Name]
		if !ok {
			srv.Trusted = false
			srv.AllowVaultRefs = false
			srv.UntrustedReason = fmt.Sprintf("workspace .vask.toml MCP server %q is untrusted; run `vask mcp trust %s` to approve", srv.Name, srv.Name)
			cfg.MCPServers[name] = srv
			continue
		}
		if entry.ConfigHash != srv.ConfigHash {
			srv.Trusted = false
			srv.AllowVaultRefs = false
			srv.UntrustedReason = fmt.Sprintf("workspace .vask.toml MCP server %q changed since last approval; re-run `vask mcp trust %s`", srv.Name, srv.Name)
			cfg.MCPServers[name] = srv
			continue
		}
		srv.Trusted = true
		srv.AllowVaultRefs = entry.AllowVaultRefs
		srv.UntrustedReason = ""
		cfg.MCPServers[name] = srv
	}
}

// SortedMCPServerNames returns sorted MCP server names for deterministic ordering.
func (c Config) SortedMCPServerNames() []string {
	names := make([]string, 0, len(c.MCPServers))
	for k := range c.MCPServers {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
