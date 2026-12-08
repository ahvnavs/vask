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
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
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

// UpsertUserMCPServer writes or updates a user MCP server block in <configDir>/vask.toml
// while preserving existing configuration entries, per-server customizations, and validating
// the resulting config before replacing the file on disk.
func UpsertUserMCPServer(configDir string, srv MCPServerConfig) (string, error) {
	if strings.TrimSpace(configDir) == "" {
		configDir = DefaultConfigDir()
	}
	name := strings.TrimSpace(srv.Name)
	if name == "" {
		return "", errors.New("mcp server name must not be empty")
	}
	srv.Name = name
	if srv.Transport == "" {
		srv.Transport = MCPTransportStdio
	}
	if strings.TrimSpace(srv.Command) == "" && srv.Transport == MCPTransportStdio {
		return "", fmt.Errorf("mcp server %q requires command", name)
	}
	if strings.TrimSpace(srv.URL) == "" && srv.Transport == MCPTransportStreamableHTTP {
		return "", fmt.Errorf("mcp server %q requires url", name)
	}

	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return "", fmt.Errorf("create config dir: %w", err)
	}

	tomlPath := filepath.Join(configDir, "vask.toml")
	var existing string
	var existingCfg Config
	perm := os.FileMode(0o600)
	if info, err := os.Stat(tomlPath); err == nil {
		perm = info.Mode().Perm()
		if perm == 0 {
			perm = 0o600
		}
		rawBytes, rerr := os.ReadFile(tomlPath)
		if rerr != nil {
			return "", fmt.Errorf("read %s: %w", tomlPath, rerr)
		}
		parsedCfg, perr := validateUserTOMLBytes(rawBytes)
		if perr != nil {
			return "", fmt.Errorf("parse existing %s: %w", tomlPath, perr)
		}
		existingCfg = parsedCfg
		existing = string(rawBytes)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat %s: %w", tomlPath, err)
	}

	if prev, ok := existingCfg.MCPServers[name]; ok {
		srv = mergePreservedMCPFields(srv, prev)
	}
	if srv.TimeoutMs <= 0 {
		srv.TimeoutMs = DefaultMCPTimeoutMs
	}

	updated, err := upsertMCPBlockInTOML(existing, name, srv)
	if err != nil {
		return "", err
	}

	if _, err := validateUserTOMLBytes([]byte(updated)); err != nil {
		return "", fmt.Errorf("generated invalid config for %s: %w", tomlPath, err)
	}

	tmpFile, err := os.CreateTemp(configDir, ".vask.toml.tmp.*")
	if err != nil {
		return "", fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmpFile.WriteString(updated); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("write temp config: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, tomlPath); err != nil {
		return "", fmt.Errorf("replace %s: %w", tomlPath, err)
	}
	cleanup = false

	return tomlPath, nil
}

func mergePreservedMCPFields(incoming, existing MCPServerConfig) MCPServerConfig {
	if incoming.TimeoutMs <= 0 && existing.TimeoutMs > 0 {
		incoming.TimeoutMs = existing.TimeoutMs
	}
	if strings.TrimSpace(incoming.Cwd) == "" {
		incoming.Cwd = existing.Cwd
	}
	if strings.TrimSpace(incoming.URL) == "" && incoming.Transport == existing.Transport {
		incoming.URL = existing.URL
	}
	if len(incoming.Env) == 0 && len(existing.Env) > 0 {
		incoming.Env = cloneStringMap(existing.Env)
	}
	if len(incoming.Headers) == 0 && len(existing.Headers) > 0 {
		incoming.Headers = cloneStringMap(existing.Headers)
	}
	if len(incoming.ToolAllowlist) == 0 && len(existing.ToolAllowlist) > 0 {
		incoming.ToolAllowlist = append([]string(nil), existing.ToolAllowlist...)
	}
	if len(incoming.ToolDenylist) == 0 && len(existing.ToolDenylist) > 0 {
		incoming.ToolDenylist = append([]string(nil), existing.ToolDenylist...)
	}
	if strings.TrimSpace(incoming.RequireApproval) == "" {
		incoming.RequireApproval = existing.RequireApproval
	}
	if !incoming.TrustReadOnlyAnnotations && existing.TrustReadOnlyAnnotations {
		incoming.TrustReadOnlyAnnotations = true
	}
	return incoming
}

func renderMCPServerTOML(name string, srv MCPServerConfig, asArrayEntry bool) string {
	var b strings.Builder
	if asArrayEntry {
		b.WriteString("[[mcp_servers]]\n")
		b.WriteString("name = " + strconv.Quote(name) + "\n")
	} else {
		b.WriteString(fmt.Sprintf("[mcp.servers.%s]\n", formatTOMLKey(name)))
	}
	b.WriteString("transport = " + strconv.Quote(srv.Transport) + "\n")
	b.WriteString(fmt.Sprintf("enabled = %v\n", srv.Enabled))
	if srv.Transport == MCPTransportStreamableHTTP {
		b.WriteString("url = " + strconv.Quote(srv.URL) + "\n")
		if len(srv.Headers) > 0 {
			b.WriteString("headers = " + formatTOMLInlineTable(srv.Headers) + "\n")
		}
	} else {
		b.WriteString("command = " + strconv.Quote(srv.Command) + "\n")
		b.WriteString("args = " + formatTOMLStringArray(srv.Args) + "\n")
		if strings.TrimSpace(srv.Cwd) != "" {
			b.WriteString("cwd = " + strconv.Quote(srv.Cwd) + "\n")
		}
		if len(srv.Env) > 0 {
			b.WriteString("env = " + formatTOMLInlineTable(srv.Env) + "\n")
		}
	}
	b.WriteString(fmt.Sprintf("timeout_ms = %d\n", srv.TimeoutMs))
	if len(srv.ToolAllowlist) > 0 {
		b.WriteString("tool_allowlist = " + formatTOMLStringArray(srv.ToolAllowlist) + "\n")
	}
	if len(srv.ToolDenylist) > 0 {
		b.WriteString("tool_denylist = " + formatTOMLStringArray(srv.ToolDenylist) + "\n")
	}
	if strings.TrimSpace(srv.RequireApproval) != "" {
		b.WriteString("require_approval = " + strconv.Quote(strings.TrimSpace(srv.RequireApproval)) + "\n")
	}
	if srv.TrustReadOnlyAnnotations {
		b.WriteString("trust_readonly_annotations = true\n")
	}
	return b.String()
}

func formatTOMLKey(k string) string {
	if k == "" {
		return `""`
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return strconv.Quote(k)
		}
	}
	return k
}

func formatTOMLStringArray(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = strconv.Quote(item)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func formatTOMLInlineTable(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = formatTOMLKey(k) + " = " + strconv.Quote(m[k])
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

type tomlSection struct {
	start   int // byte offset of header line start
	end     int // byte offset of next section start or EOF
	isArray bool
	keys    []string
}

func upsertMCPBlockInTOML(existing, name string, srv MCPServerConfig) (string, error) {
	tableBlock := renderMCPServerTOML(name, srv, false)
	if strings.TrimSpace(existing) == "" {
		return tableBlock, nil
	}
	norm := strings.ReplaceAll(existing, "\r\n", "\n")
	sections := scanTOMLSections(norm)

	// Collect all matching primary sections and any [mcp.servers.<name>.*] child sub-tables.
	var matches []tomlSection
	isArraySection := false
	for _, sec := range sections {
		if !sec.isArray && len(sec.keys) >= 3 && sec.keys[0] == "mcp" && sec.keys[1] == "servers" && sec.keys[2] == name {
			matches = append(matches, sec)
		} else if sec.isArray && len(sec.keys) == 1 && sec.keys[0] == "mcp_servers" {
			sectionText := norm[sec.start:sec.end]
			var probe struct {
				MCPServers []rawMCPServerConfig `toml:"mcp_servers"`
			}
			if _, err := toml.Decode(sectionText, &probe); err == nil && len(probe.MCPServers) == 1 && strings.TrimSpace(probe.MCPServers[0].Name) == name {
				matches = append(matches, sec)
				isArraySection = true
			}
		}
	}

	if len(matches) > 0 {
		// Replace the primary section in place and drop any sub-tables ([mcp.servers.<name>.*])
		// because all preserved fields (env, headers, etc.) are rendered in the primary block.
		replacement := tableBlock
		if isArraySection {
			replacement = renderMCPServerTOML(name, srv, true)
		}
		var b strings.Builder
		cursor := 0
		replacedPrimary := false
		for _, m := range matches {
			if m.start > cursor {
				b.WriteString(norm[cursor:m.start])
			}
			if !replacedPrimary {
				b.WriteString(replacement)
				if m.end < len(norm) && !strings.HasSuffix(replacement, "\n\n") {
					b.WriteByte('\n')
				}
				replacedPrimary = true
			}
			cursor = m.end
		}
		if cursor < len(norm) {
			b.WriteString(norm[cursor:])
		}
		out := b.String()
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		return out, nil
	}

	trimmed := strings.TrimRight(norm, "\n")
	if trimmed == "" {
		return tableBlock, nil
	}
	return trimmed + "\n\n" + tableBlock, nil
}

// scanTOMLSections scans top-level TOML table/array-table headers while tracking multiline
// strings, comments, and bracket nesting so `[` inside values never splits a section.
func scanTOMLSections(src string) []tomlSection {
	var sections []tomlSection
	type strMode int
	const (
		strNone strMode = iota
		strBasic
		strMultiBasic
		strLiteral
		strMultiLiteral
	)

	mode := strNone
	bracketDepth := 0
	braceDepth := 0
	atLineStart := true
	lineStartOffset := 0

	i := 0
	for i < len(src) {
		ch := src[i]
		switch mode {
		case strBasic:
			if ch == '\\' && i+1 < len(src) {
				i += 2
				continue
			}
			if ch == '"' {
				mode = strNone
			} else if ch == '\n' {
				mode = strNone
				atLineStart = true
				lineStartOffset = i + 1
			}
			i++
		case strMultiBasic:
			if ch == '\\' && i+1 < len(src) {
				i += 2
				continue
			}
			if strings.HasPrefix(src[i:], `"""`) {
				mode = strNone
				i += 3
				continue
			}
			i++
		case strLiteral:
			if ch == '\'' {
				mode = strNone
			} else if ch == '\n' {
				mode = strNone
				atLineStart = true
				lineStartOffset = i + 1
			}
			i++
		case strMultiLiteral:
			if strings.HasPrefix(src[i:], `'''`) {
				mode = strNone
				i += 3
				continue
			}
			i++
		case strNone:
			if ch == '\n' {
				atLineStart = true
				lineStartOffset = i + 1
				i++
				continue
			}
			if atLineStart && (ch == ' ' || ch == '\t') {
				i++
				continue
			}
			if ch == '#' {
				for i < len(src) && src[i] != '\n' {
					i++
				}
				continue
			}
			if atLineStart && bracketDepth == 0 && braceDepth == 0 && ch == '[' {
				if isArray, keys, nextLineStart, ok := parseTOMLHeaderLine(src, i); ok {
					if len(sections) > 0 {
						sections[len(sections)-1].end = lineStartOffset
					}
					sections = append(sections, tomlSection{
						start:   lineStartOffset,
						end:     len(src),
						isArray: isArray,
						keys:    keys,
					})
					i = nextLineStart
					atLineStart = true
					lineStartOffset = i
					continue
				}
			}
			atLineStart = false
			if strings.HasPrefix(src[i:], `"""`) {
				mode = strMultiBasic
				i += 3
				continue
			}
			if strings.HasPrefix(src[i:], `'''`) {
				mode = strMultiLiteral
				i += 3
				continue
			}
			switch ch {
			case '"':
				mode = strBasic
			case '\'':
				mode = strLiteral
			case '[':
				bracketDepth++
			case ']':
				if bracketDepth > 0 {
					bracketDepth--
				}
			case '{':
				braceDepth++
			case '}':
				if braceDepth > 0 {
					braceDepth--
				}
			}
			i++
		}
	}
	return sections
}

func parseTOMLHeaderLine(src string, bracketPos int) (isArray bool, keys []string, nextLineStart int, ok bool) {
	lineEnd := strings.IndexByte(src[bracketPos:], '\n')
	var line string
	if lineEnd < 0 {
		line = src[bracketPos:]
		nextLineStart = len(src)
	} else {
		line = src[bracketPos : bracketPos+lineEnd]
		nextLineStart = bracketPos + lineEnd + 1
	}

	pos := 1
	if strings.HasPrefix(line, "[[") {
		isArray = true
		pos = 2
	}

	for pos < len(line) {
		for pos < len(line) && (line[pos] == ' ' || line[pos] == '\t') {
			pos++
		}
		if pos >= len(line) {
			return false, nil, 0, false
		}
		var key string
		switch line[pos] {
		case '"':
			pos++
			var sb strings.Builder
			closed := false
			for pos < len(line) {
				if line[pos] == '\\' && pos+1 < len(line) {
					sb.WriteByte(line[pos+1])
					pos += 2
					continue
				}
				if line[pos] == '"' {
					pos++
					closed = true
					break
				}
				sb.WriteByte(line[pos])
				pos++
			}
			if !closed {
				return false, nil, 0, false
			}
			key = sb.String()
		case '\'':
			pos++
			end := strings.IndexByte(line[pos:], '\'')
			if end < 0 {
				return false, nil, 0, false
			}
			key = line[pos : pos+end]
			pos += end + 1
		default:
			start := pos
			for pos < len(line) {
				c := line[pos]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
					pos++
				} else {
					break
				}
			}
			if pos == start {
				return false, nil, 0, false
			}
			key = line[start:pos]
		}
		keys = append(keys, key)

		for pos < len(line) && (line[pos] == ' ' || line[pos] == '\t') {
			pos++
		}
		if pos < len(line) && line[pos] == '.' {
			pos++
			continue
		}
		if isArray {
			if !strings.HasPrefix(line[pos:], "]]") {
				return false, nil, 0, false
			}
			pos += 2
		} else {
			if pos >= len(line) || line[pos] != ']' {
				return false, nil, 0, false
			}
			pos++
		}
		for pos < len(line) && (line[pos] == ' ' || line[pos] == '\t' || line[pos] == '\r') {
			pos++
		}
		if pos < len(line) && line[pos] != '#' {
			return false, nil, 0, false
		}
		return isArray, keys, nextLineStart, len(keys) > 0
	}
	return false, nil, 0, false
}
