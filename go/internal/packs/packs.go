package packs

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/vask-ai/vask/internal/config"
)

// Prerequisite describes a local binary checked when inspecting or installing a pack.
type Prerequisite struct {
	Binary      string `json:"binary"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
	InstallHint string `json:"installHint"`
}

// PrerequisiteStatus reports live availability of a pack prerequisite on PATH.
type PrerequisiteStatus struct {
	Prerequisite
	Found bool   `json:"found"`
	Path  string `json:"path,omitempty"`
}

// CommandTemplate defines a reusable markdown prompt pattern installed into ~/.config/vask/commands/.
type CommandTemplate struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"-"`
}

// Pack defines a curated offline-embedded MCP server + slash-command bundle.
type Pack struct {
	Name          string            `json:"name"`
	Title         string            `json:"title"`
	Category      string            `json:"category"`
	Description   string            `json:"description"`
	Prerequisites []Prerequisite    `json:"prerequisites"`
	MCPServers    []MCPTemplate     `json:"mcpServers"`
	Commands      []CommandTemplate `json:"commands"`
	SetupNotes    []string          `json:"setupNotes,omitempty"`
}

// MCPTemplate describes an MCP server template bundled in a pack.
type MCPTemplate struct {
	PreserveExisting   bool                   `json:"-"`
	Server             config.MCPServerConfig `json:"-"`
	Name               string                 `json:"name"`
	Transport          string                 `json:"transport"`
	RequiresCustomEdit bool                   `json:"requiresCustomEdit,omitempty"`
	RequiredBinary     string                 `json:"requiredBinary,omitempty"`
	RequiredVaultKey   string                 `json:"requiredVaultKey,omitempty"`
}

// InstallOptions controls how a pack is installed into user config.
type InstallOptions struct {
	OverwriteCommands bool
	EnableAllMCP      bool
}

// InstalledServerStatus reports how an MCP server template was written to vask.toml.
type InstalledServerStatus struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"`
}

// InstalledCommandStatus reports how a command markdown file was written.
type InstalledCommandStatus struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Status string `json:"status"` // "installed", "updated", "skipped_existing"
}

// InstallResult summarizes the outcome of `vask pack install <pack>`.
type InstallResult struct {
	Pack          string                   `json:"pack"`
	ConfigDir     string                   `json:"configDir"`
	TOMLPath      string                   `json:"tomlPath,omitempty"`
	Prerequisites []PrerequisiteStatus     `json:"prerequisites"`
	MCPServers    []InstalledServerStatus  `json:"mcpServers"`
	Commands      []InstalledCommandStatus `json:"commands"`
	NextSteps     []string                 `json:"nextSteps,omitempty"`
}

// Catalog returns all curated packs sorted alphabetically by name.
func Catalog() []Pack {
	out := make([]Pack, len(builtinCatalog))
	copy(out, builtinCatalog)
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// Lookup finds a curated pack by name (case-insensitive).
func Lookup(name string) (Pack, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	for _, p := range builtinCatalog {
		if p.Name == key {
			return p, true
		}
	}
	return Pack{}, false
}

// CheckPrerequisites probes each prerequisite binary on PATH.
func CheckPrerequisites(prereqs []Prerequisite) []PrerequisiteStatus {
	out := make([]PrerequisiteStatus, len(prereqs))
	for i, pr := range prereqs {
		st := PrerequisiteStatus{Prerequisite: pr}
		if p, err := exec.LookPath(pr.Binary); err == nil {
			st.Found = true
			st.Path = p
		}
		out[i] = st
	}
	return out
}

// Install installs a curated pack strictly into user-level <configDir>/vask.toml and
// <configDir>/commands/*.md. Untrusted workspace configs can never register or trigger packs.
func Install(configDir, packName string, opts InstallOptions) (*InstallResult, error) {
	if strings.TrimSpace(configDir) == "" {
		configDir = config.DefaultConfigDir()
	}
	pack, ok := Lookup(packName)
	if !ok {
		return nil, fmt.Errorf("unknown pack %q (run `vask pack list` to see available packs)", packName)
	}

	// Serialize read/modify/write of the shared TOML across pack installers.
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return nil, err
	}
	dir, err := os.Open(configDir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	if info, e := os.Lstat(filepath.Join(configDir, "vask.toml")); e == nil && !info.Mode().IsRegular() {
		return nil, errors.New("pack config must be a regular file")
	} else if e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	root, err := os.OpenRoot(configDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if len(pack.Commands) > 0 {
		if err := root.MkdirAll("commands", 0700); err != nil {
			return nil, err
		}
		for _, cmd := range pack.Commands {
			info, e := root.Lstat(filepath.Join("commands", cmd.Name+".md"))
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				return nil, e
			}
			if e == nil && info.IsDir() {
				return nil, errors.New("command path is a directory")
			}
		}
	}
	prereqs := CheckPrerequisites(pack.Prerequisites)
	prereqFound := make(map[string]bool, len(prereqs))
	for _, pr := range prereqs {
		prereqFound[pr.Binary] = pr.Found
	}

	res := &InstallResult{
		Pack:          pack.Name,
		ConfigDir:     configDir,
		Prerequisites: prereqs,
	}

	for _, tmpl := range pack.MCPServers {
		srv := tmpl.Server
		enabled := true
		var disableReasons []string

		if tmpl.PreserveExisting {
			cfg, err := config.Load(configDir, "", config.CLIOverrides{})
			if err != nil {
				return nil, err
			}
			if prev, ok := cfg.MCPServers[srv.Name]; ok {
				res.TOMLPath = filepath.Join(configDir, "vask.toml")
				res.MCPServers = append(res.MCPServers, InstalledServerStatus{Name: srv.Name, Enabled: prev.Enabled, Reason: "preserved existing configuration"})
				continue
			}
		}
		if !opts.EnableAllMCP {
			if tmpl.RequiredBinary != "" && !prereqFound[tmpl.RequiredBinary] {
				enabled = false
				disableReasons = append(disableReasons, fmt.Sprintf("missing %q on PATH", tmpl.RequiredBinary))
			}
			if tmpl.RequiresCustomEdit {
				enabled = false
				disableReasons = append(disableReasons, "template requires endpoint/connection setup")
			}
			if tmpl.RequiredVaultKey != "" {
				enabled = false
				disableReasons = append(disableReasons, fmt.Sprintf("set secret via `vask auth set %s`", tmpl.RequiredVaultKey))
			}
		}
		srv.Enabled = enabled

		// New inspection packs have a single MCP entry and command. Publish
		// their validated config last, rolling back new command files on failure.
		if tmpl.PreserveExisting {
			res.TOMLPath = filepath.Join(configDir, "vask.toml")
			if err := installInspection(root, configDir, srv, pack.Commands[0], opts.OverwriteCommands, res); err != nil {
				return nil, err
			}
			pack.Commands = nil
			res.MCPServers = append(res.MCPServers, InstalledServerStatus{Name: srv.Name, Enabled: enabled, Reason: strings.Join(disableReasons, "; ")})
			continue
		}
		tomlPath, err := config.UpsertUserMCPServer(configDir, srv)
		if err != nil {
			return nil, fmt.Errorf("install MCP server %q: %w", srv.Name, err)
		}
		res.TOMLPath = tomlPath
		res.MCPServers = append(res.MCPServers, InstalledServerStatus{
			Name:    srv.Name,
			Enabled: enabled,
			Reason:  strings.Join(disableReasons, "; "),
		})
	}

	for _, cmd := range pack.Commands {
		dst := filepath.Join("commands", cmd.Name+".md")
		status, err := installCommandTemplate(root, dst, cmd.Content, opts.OverwriteCommands)
		if err != nil {
			return nil, fmt.Errorf("write command %s: %w", dst, err)
		}
		res.Commands = append(res.Commands, InstalledCommandStatus{
			Name:   cmd.Name,
			Path:   filepath.Join(configDir, dst),
			Status: status,
		})
	}

	for _, pr := range prereqs {
		if !pr.Found && pr.InstallHint != "" {
			res.NextSteps = append(res.NextSteps, fmt.Sprintf("Install %s: %s", pr.Binary, pr.InstallHint))
		}
	}
	for _, srv := range pack.MCPServers {
		if srv.RequiredVaultKey != "" {
			res.NextSteps = append(res.NextSteps, fmt.Sprintf("Store secret: vask auth set %s (then enable %q in %s)", srv.RequiredVaultKey, srv.Name, filepath.Join(configDir, "vask.toml")))
		}
	}
	res.NextSteps = append(res.NextSteps, pack.SetupNotes...)
	if len(pack.MCPServers) > 0 {
		res.NextSteps = append(res.NextSteps, "Reload MCP servers: vask mcp reload")
	}

	return res, nil
}

func installInspection(root *os.Root, dir string, server config.MCPServerConfig, cmd CommandTemplate, overwrite bool, res *InstallResult) error {
	// Keep staging on the same filesystem. No command is visible until
	// the complete merged TOML has passed the normal configuration parser.
	stage, err := os.MkdirTemp(dir, ".pack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	original, err := root.ReadFile("vask.toml")
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if exists {
		if err = os.WriteFile(filepath.Join(stage, "vask.toml"), original, 0600); err != nil {
			return err
		}
	}
	if _, err = config.UpsertUserMCPServer(stage, server); err != nil {
		return err
	}
	dst := filepath.Join("commands", cmd.Name+".md")
	backup := filepath.Join(filepath.Base(stage), "original")
	if overwrite {
		if err = root.Link(dst, backup); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	status, err := installCommandTemplate(root, dst, cmd.Content, overwrite)
	if err != nil {
		return err
	}
	staged := filepath.Join(filepath.Base(stage), "vask.toml")
	if exists {
		current, readErr := root.ReadFile("vask.toml")
		if readErr != nil || !bytes.Equal(current, original) {
			err = errors.New("configuration changed during pack install")
		} else {
			err = root.Rename(staged, "vask.toml")
		}
	} else {
		err = root.Link(staged, "vask.toml")
	}
	if err != nil {
		switch status {
		case "installed":
			err = errors.Join(err, root.Remove(dst))
		case "updated":
			err = errors.Join(err, root.Rename(backup, dst))
		}
		return err
	}
	res.Commands = append(res.Commands, InstalledCommandStatus{Name: cmd.Name, Path: filepath.Join(dir, dst), Status: status})
	return nil
}

func installCommandTemplate(root *os.Root, dst, content string, overwrite bool) (string, error) {
	_, statErr := root.Lstat(dst)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	if statErr == nil && !overwrite {
		return "skipped_existing", nil
	}
	tmp := filepath.Join("commands", ".pack-"+rand.Text())
	file, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer root.Remove(tmp)
	_, writeErr := file.WriteString(strings.TrimSpace(content) + "\n")
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", err
	}
	if !overwrite {
		if err := root.Link(tmp, dst); errors.Is(err, os.ErrExist) {
			return "skipped_existing", nil
		} else if err != nil {
			return "", err
		}
		return "installed", nil
	}
	if err := root.Rename(tmp, dst); err != nil {
		return "", err
	}
	if statErr == nil {
		return "updated", nil
	}
	return "installed", nil
}

func inspectionPack(name, title, server, key, command, review string, args, tools []string) Pack {
	template := MCPTemplate{
		Name: name, Transport: config.MCPTransportStdio,
		RequiredBinary: server, RequiredVaultKey: key,
		PreserveExisting: true, RequiresCustomEdit: true,
		Server: config.MCPServerConfig{
			Name: name, Transport: config.MCPTransportStdio,
			Command: server, Args: args,
			Env:             map[string]string{key: "vault:" + key},
			RequireApproval: "always", ToolAllowlist: tools,
		},
	}
	prompt := "---\ndescription: " + review + "\nmode: plan\n---\n" + review + ". Use only supplied material and read-only workspace context. Do not run commands, reveal secrets, or change infrastructure. Cite evidence and suggest the smallest safe fixes.\n\n{{input}}"
	return Pack{
		Name: name, Title: title, Category: "infrastructure", Description: review,
		Prerequisites: []Prerequisite{
			{Binary: name, Description: title + " CLI", InstallHint: "Install the " + title + " CLI for local inspection."},
			{Binary: server, Required: true, Description: "Local MCP server", InstallHint: "Install and verify " + server + " before enabling MCP."},
		},
		MCPServers: []MCPTemplate{template},
		Commands:   []CommandTemplate{{Name: command, Description: review, Content: prompt}},
		SetupNotes: []string{"Use an inspection-only endpoint or read-only credentials. Review the server and tool allowlist before enabling it."},
	}
}

var builtinCatalog = []Pack{
	inspectionPack("docker", "Docker", "mcp-server-docker", "DOCKER_HOST", "dockerfile-review", "Review the Dockerfile for image provenance, exposed secrets, permissions and layer caching", nil, []string{"list_containers", "list_images"}),
	inspectionPack("terraform", "Terraform", "terraform-mcp-server", "TFE_TOKEN", "tf-plan-review", "Review the Terraform plan for replacements, deletions, permission changes and sensitive output", []string{"stdio"}, []string{"search_providers", "get_provider_details", "search_modules", "get_module_details"}),
	{
		Name:        "browser",
		Title:       "Browser Automation & DevTools",
		Category:    "web",
		Description: "Chrome DevTools + Playwright MCP servers and web debugging slash commands",
		Prerequisites: []Prerequisite{
			{Binary: "npx", Required: true, Description: "Node.js package runner for MCP servers", InstallHint: "Install Node.js LTS (https://nodejs.org/)"},
		},
		MCPServers: []MCPTemplate{
			{
				Name:           "chrome-devtools",
				Transport:      config.MCPTransportStdio,
				RequiredBinary: "npx",
				Server: config.MCPServerConfig{
					Name:      "chrome-devtools",
					Transport: config.MCPTransportStdio,
					Command:   "npx",
					Args:      []string{"-y", "chrome-devtools-mcp@latest"},
					TimeoutMs: 30000,
				},
			},
			{
				Name:               "playwright",
				Transport:          config.MCPTransportStdio,
				RequiredBinary:     "npx",
				RequiresCustomEdit: true,
				Server: config.MCPServerConfig{
					Name:      "playwright",
					Transport: config.MCPTransportStdio,
					Command:   "npx",
					Args:      []string{"-y", "@playwright/mcp@latest"},
					TimeoutMs: 30000,
				},
			},
		},
		Commands: []CommandTemplate{
			{
				Name:        "audit-page",
				Description: "Audit a live web page for console errors, accessibility, and LCP bottlenecks",
				Content: `---
description: Audit a live web page for console errors, accessibility, and performance
---
Inspect the target URL or page context using browser MCP tools (or provided logs).
Check:
1. Console errors, uncaught exceptions, and failed network requests (4xx/5xx).
2. Semantic HTML landmarks, missing labels/alt text, and keyboard focus traps.
3. Render-blocking resources, oversized assets, and layout shifts.

Provide concrete fixes mapped to exact source files when inside a repository.

Target / context:
{{input}}`,
			},
			{
				Name:        "debug-console",
				Description: "Diagnose browser console errors, CORS failures, or cookie/auth issues",
				Content: `---
description: Diagnose browser console, network, CORS, and cookie/auth failures
---
Analyze the browser error, stack trace, or network symptoms below. Identify the root cause across frontend code, headers, cookies (SameSite/Secure/HttpOnly), or backend handlers.

Symptoms / input:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Use `vask mcp inspect chrome-devtools` to verify discovered browser tools.",
		},
	},
	{
		Name:        "k8s",
		Title:       "Kubernetes Diagnostics & Manifests",
		Category:    "infra",
		Description: "Kubernetes MCP template + kubectl read/diagnose & manifest review workflows",
		Prerequisites: []Prerequisite{
			{Binary: "kubectl", Required: true, Description: "Kubernetes CLI for cluster access", InstallHint: "Install kubectl (https://kubernetes.io/docs/tasks/tools/)"},
			{Binary: "npx", Required: false, Description: "Node.js runner for kubernetes-mcp-server", InstallHint: "Install Node.js LTS (https://nodejs.org/)"},
		},
		MCPServers: []MCPTemplate{
			{
				Name:           "kubernetes",
				Transport:      config.MCPTransportStdio,
				RequiredBinary: "npx",
				Server: config.MCPServerConfig{
					Name:                     "kubernetes",
					Transport:                config.MCPTransportStdio,
					Command:                  "npx",
					Args:                     []string{"-y", "kubernetes-mcp-server@latest", "--read-only"},
					TimeoutMs:                30000,
					TrustReadOnlyAnnotations: true,
				},
			},
		},
		Commands: []CommandTemplate{
			{
				Name:        "k8s-diagnose",
				Description: "Diagnose CrashLoopBackOff, ImagePullBackOff, OOMKilled, or probe failures",
				Content: `---
description: Diagnose Kubernetes pod, service, ingress, or rollout failures
mode: plan
---
Diagnose the Kubernetes issue below cleanly and methodically:
1. Identify the failing resource (Pod, Deployment, StatefulSet, Service, Ingress, PVC).
2. Correlate events, container exit codes (137 OOMKilled, 143 SIGTERM, etc.), liveness/readiness probes, RBAC, and DNS/network policy.
3. Propose safe read-only verification commands first, followed by exact YAML/Helm fixes.

Input / logs / describe output:
{{input}}`,
			},
			{
				Name:        "k8s-manifests",
				Description: "Review Kubernetes YAML/Helm manifests for security, resource limits, and resilience",
				Content: `---
description: Audit Kubernetes manifests for security context, limits, probes, and HA
mode: architect
---
Review the Kubernetes manifests or Helm chart changes for:
- SecurityContext (` + "`runAsNonRoot`" + `, ` + "`readOnlyRootFilesystem`" + `, dropped capabilities)
- CPU/memory requests & limits, PodDisruptionBudget, topology spread
- Readiness/liveness/startup probes and graceful shutdown (` + "`preStop`" + ` / ` + "`terminationGracePeriodSeconds`" + `)
- Secrets handling and RBAC least privilege

Target:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Note: `kubernetes` MCP is preconfigured with `--read-only` for safe diagnostics.",
		},
	},
	{
		Name:        "mlops",
		Title:       "MLOps & Experiment Workflows",
		Category:    "ml",
		Description: "MLflow, DVC, Ray, and W&B CLI workflows + experiment-inspection slash commands",
		Prerequisites: []Prerequisite{
			{Binary: "python3", Required: true, Description: "Python 3 runtime for ML tooling", InstallHint: "Install Python 3.10+"},
			{Binary: "uvx", Required: false, Description: "uv tool runner for isolated Python CLI/MCP tools", InstallHint: "Install uv: curl -LsSf https://astral.sh/uv/install.sh | sh"},
		},
		Commands: []CommandTemplate{
			{
				Name:        "ml-eval",
				Description: "Analyze training/eval logs, metrics drift, overfitting, or experiment runs",
				Content: `---
description: Analyze ML training metrics, loss curves, eval splits, and regressions
---
Examine the experiment metrics, MLflow/W&B run logs, or evaluation code below:
1. Check for data leakage, train/val split bugs, metric computation errors, or gradient/LR instability.
2. Compare baseline vs candidate runs objectively.
3. Suggest reproducible ablation experiments and deterministic seed/config improvements.

Context / logs:
{{input}}`,
			},
			{
				Name:        "ml-pipeline",
				Description: "Review DVC/Ray/PyTorch pipeline reproducibility, artifact tracking, and resource usage",
				Content: `---
description: Review ML pipeline code (DVC, Ray, MLflow) for reproducibility and bottlenecks
---
Inspect the ML pipeline and configuration for:
- Reproducibility (pinned seeds, dataset versioning via DVC, deterministic transforms)
- DataLoader / GPU / Ray worker memory & I/O bottlenecks
- Clean checkpointing, resume safety, and artifact/metric logging

Target:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Use `/ml-eval` or `/ml-pipeline` in TUI, or pipe training logs: `cat train.log | vask run ml-eval`.",
		},
	},
	{
		Name:        "rag",
		Title:       "Vector & Local SQLite FTS5 RAG",
		Category:    "rag",
		Description: "Qdrant & Chroma MCP server templates + local SQLite FTS5 workspace RAG commands",
		Prerequisites: []Prerequisite{
			{Binary: "uvx", Required: false, Description: "uv tool runner for Qdrant/Chroma MCP servers", InstallHint: "Install uv: curl -LsSf https://astral.sh/uv/install.sh | sh"},
			{Binary: "docker", Required: false, Description: "Container runtime for local Qdrant / pgvector", InstallHint: "Install Docker Engine or Docker Desktop"},
		},
		MCPServers: []MCPTemplate{
			{
				Name:               "qdrant",
				Transport:          config.MCPTransportStdio,
				RequiredBinary:     "uvx",
				RequiresCustomEdit: true,
				Server: config.MCPServerConfig{
					Name:      "qdrant",
					Transport: config.MCPTransportStdio,
					Command:   "uvx",
					Args:      []string{"mcp-server-qdrant"},
					Env: map[string]string{
						"QDRANT_URL":      "http://127.0.0.1:6333",
						"COLLECTION_NAME": "vask-docs",
					},
					TimeoutMs: 30000,
				},
			},
			{
				Name:               "chroma",
				Transport:          config.MCPTransportStdio,
				RequiredBinary:     "uvx",
				RequiresCustomEdit: true,
				Server: config.MCPServerConfig{
					Name:      "chroma",
					Transport: config.MCPTransportStdio,
					Command:   "uvx",
					Args:      []string{"chroma-mcp", "--client-type", "persistent", "--data-dir", "./.chroma"},
					TimeoutMs: 30000,
				},
			},
		},
		Commands: []CommandTemplate{
			{
				Name:        "rag-search",
				Description: "Query the workspace SQLite FTS5 index (fs_rag_search) and synthesize exact citations",
				Content: `---
description: Search the local SQLite FTS5 workspace index and cite exact files and lines
mode: ask
---
Use ` + "`fs_rag_search`" + ` (and ` + "`fs_read`" + ` to verify exact lines) to answer the query below with precise ` + "`path:startLine-endLine`" + ` citations. Do not guess unverified behavior.

Query:
{{input}}`,
			},
			{
				Name:        "rag-summarize",
				Description: "Index-backed architectural summary of a subsystem across code and markdown docs",
				Content: `---
description: Summarize a subsystem across code and docs using fs_rag_search
mode: architect
---
Use ` + "`fs_rag_search`" + ` and ` + "`fs_read`" + ` to locate all implementations, tests, and documentation related to the topic below, then produce a crisp architecture summary with file references.

Topic:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Run `vask index` in any repository to populate the local pure-Go SQLite FTS5 index.",
			"To enable Qdrant or Chroma MCP templates, verify endpoint/data-dir in ~/.config/vask/vask.toml and set `enabled = true`.",
		},
	},
	{
		Name:        "media",
		Title:       "Local Audio, Whisper & ComfyUI Media",
		Category:    "media",
		Description: "Local Whisper / faster-whisper, Piper TTS, and ComfyUI MCP bridge templates",
		Prerequisites: []Prerequisite{
			{Binary: "python3", Required: true, Description: "Python 3 for local Whisper/Piper/ComfyUI bridges", InstallHint: "Install Python 3.10+"},
			{Binary: "uvx", Required: false, Description: "uv tool runner for Python MCP bridges", InstallHint: "Install uv: curl -LsSf https://astral.sh/uv/install.sh | sh"},
		},
		MCPServers: []MCPTemplate{
			{
				Name:               "whisper",
				Transport:          config.MCPTransportStdio,
				RequiredBinary:     "uvx",
				RequiresCustomEdit: true,
				Server: config.MCPServerConfig{
					Name:      "whisper",
					Transport: config.MCPTransportStdio,
					Command:   "uvx",
					Args:      []string{"mcp-server-whisper"},
					TimeoutMs: 60000,
				},
			},
			{
				Name:               "comfyui",
				Transport:          config.MCPTransportStreamableHTTP,
				RequiresCustomEdit: true,
				Server: config.MCPServerConfig{
					Name:      "comfyui",
					Transport: config.MCPTransportStreamableHTTP,
					URL:       "http://127.0.0.1:8188/mcp",
					TimeoutMs: 60000,
				},
			},
		},
		Commands: []CommandTemplate{
			{
				Name:        "transcribe",
				Description: "Draft a local faster-whisper / Whisper transcription pipeline or process transcript text",
				Content: `---
description: Process transcripts or generate a local faster-whisper / Piper CLI workflow
---
Work with the audio/transcript request below. Prefer local-only tools (` + "`faster-whisper`" + `, ` + "`ffmpeg`" + `, ` + "`piper`" + `) with explicit model sizes and clean SRT/VTT/markdown outputs.

Request / transcript:
{{input}}`,
			},
			{
				Name:        "tts-script",
				Description: "Prepare clean narration text and Piper TTS / SSML timing cues",
				Content: `---
description: Prepare narration script and local Piper TTS generation commands
---
Rewrite or structure the input into crisp, natural spoken narration suitable for local Piper TTS, expanding abbreviations and marking pause beats cleanly.

Input:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Edit `whisper` or `comfyui` in ~/.config/vask/vask.toml and set `enabled = true` once your local bridge is running.",
		},
	},
	{
		Name:        "inference",
		Title:       "Local & OpenAI-Compat Inference",
		Category:    "models",
		Description: "Ollama, vLLM, LM Studio, llama.cpp, and Hugging Face model management helpers",
		Prerequisites: []Prerequisite{
			{Binary: "ollama", Required: false, Description: "Local Ollama inference daemon", InstallHint: "Install Ollama (https://ollama.com/download)"},
			{Binary: "python3", Required: false, Description: "Python 3 for vLLM / Hugging Face CLI", InstallHint: "Install Python 3.10+"},
			{Binary: "uvx", Required: false, Description: "uv tool runner for HF MCP server", InstallHint: "Install uv: curl -LsSf https://astral.sh/uv/install.sh | sh"},
		},
		MCPServers: []MCPTemplate{
			{
				Name:               "huggingface",
				Transport:          config.MCPTransportStdio,
				RequiredBinary:     "uvx",
				RequiresCustomEdit: true,
				Server: config.MCPServerConfig{
					Name:      "huggingface",
					Transport: config.MCPTransportStdio,
					Command:   "uvx",
					Args:      []string{"hf-mcp-server"},
					TimeoutMs: 30000,
				},
			},
		},
		Commands: []CommandTemplate{
			{
				Name:        "model-bench",
				Description: "Analyze model TTFT, tok/s, quantization, and KV-cache sizing for local hardware",
				Content: `---
description: Recommend local quantization, context window, and latency tuning for vask
mode: ask
---
Analyze the hardware, latency benchmark (` + "`vask bench`" + `), or model configuration below. Recommend optimal GGUF/quantization, context length, and ` + "`vask.toml`" + ` profile settings (` + "`tool_scope`" + `, ` + "`expose_mcp_tools`" + `).

Benchmark / hardware details:
{{input}}`,
			},
			{
				Name:        "model-select",
				Description: "Compare Ollama, vLLM, LM Studio, and llama.cpp serving setups for coding tasks",
				Content: `---
description: Compare local inference engines and configure vask profiles
---
Help choose and configure the best model and serving backend (Ollama, vLLM, LM Studio, llama.cpp, or cloud preset) for the workload described below.

Workload:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Run `vask models` to auto-probe Ollama (:11434), LM Studio (:1234), vLLM (:8000), and llama.cpp (:8080).",
			"Run `vask bench` to measure TTFT, tool round-trip latency, and tok/s.",
		},
	},
	{
		Name:        "git-dev",
		Title:       "Git & GitHub Developer Pack",
		Category:    "dev",
		Description: "GitHub MCP server + Fabric-style review, commit, changelog, and PR summary commands",
		Prerequisites: []Prerequisite{
			{Binary: "git", Required: true, Description: "Git version control CLI", InstallHint: "Install git via your OS package manager"},
			{Binary: "npx", Required: false, Description: "Node.js runner for @modelcontextprotocol/server-github", InstallHint: "Install Node.js LTS (https://nodejs.org/)"},
			{Binary: "gh", Required: false, Description: "GitHub CLI", InstallHint: "Install gh (https://cli.github.com/)"},
		},
		MCPServers: []MCPTemplate{
			{
				Name:             "github",
				Transport:        config.MCPTransportStdio,
				RequiredBinary:   "npx",
				RequiredVaultKey: "GITHUB_TOKEN",
				Server: config.MCPServerConfig{
					Name:      "github",
					Transport: config.MCPTransportStdio,
					Command:   "npx",
					Args:      []string{"-y", "@modelcontextprotocol/server-github"},
					Env: map[string]string{
						"GITHUB_PERSONAL_ACCESS_TOKEN": "vault:GITHUB_TOKEN",
					},
					TimeoutMs: 30000,
				},
			},
		},
		Commands: []CommandTemplate{
			{
				Name:        "review",
				Description: "Rigorous code review for correctness, security boundaries, concurrency, and tests",
				Content: `---
description: Perform a senior-level code review on a diff, file, or workspace changes
mode: architect
---
Review the provided code or diff for:
1. Correctness bugs, edge cases, and error handling gaps.
2. Security vulnerabilities (path traversal, injection, secret leaks, missing auth/trust checks).
3. Concurrency/resource leaks and missing test coverage.

Cite exact file paths and lines. Be concise and high-signal.

Target / diff:
{{input}}`,
			},
			{
				Name:        "commit",
				Description: "Generate a concise Conventional Commit message from git diff",
				Content: `---
description: Write a crisp Conventional Commit message from staged/unstaged diff
mode: ask
---
Write a single Conventional Commit message (` + "`type(scope): summary`" + ` plus optional concise bullet body if needed) accurately summarizing the diff below. Output only the commit message unless asked otherwise.

Diff:
{{input}}`,
			},
			{
				Name:        "changelog",
				Description: "Generate Keep-a-Changelog release notes from commits or diffs",
				Content: `---
description: Generate concise release changelog notes grouped by Added/Changed/Fixed/Security
mode: ask
---
Summarize the commits or diff below into clean Markdown changelog sections (` + "`Added`" + `, ` + "`Changed`" + `, ` + "`Fixed`" + `, ` + "`Security`" + `). Omit empty sections and cite exact feature names accurately.

Commits / diff:
{{input}}`,
			},
			{
				Name:        "pr-summary",
				Description: "Draft a crisp PR title, summary, and verification checklist",
				Content: `---
description: Draft a pull request description and test checklist from diff
mode: ask
---
Produce a clean Pull Request description with:
- Title
- Summary (3-5 bullets)
- Security & Architecture Notes (if relevant)
- Verification Checklist

Diff / context:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Store your GitHub PAT safely in vaskd's vault: `vask auth set GITHUB_TOKEN`, then set `enabled = true` on `[mcp.servers.github]`.",
			"Try piping diffs: `git diff --staged | vask run commit` or `git diff | vask run review`.",
		},
	},
	{
		Name:        "db",
		Description: "Offline/local database inspection with read-only PostgreSQL & SQLite MCP templates and SQL review commands",
		Prerequisites: []Prerequisite{
			{Binary: "psql", Required: false, Description: "PostgreSQL CLI client for local inspection"},
			{Binary: "sqlite3", Required: false, Description: "SQLite CLI client for local database inspection"},
			{Binary: "npx", Required: false, Description: "Run Node-based MCP servers (PostgreSQL)"},
			{Binary: "uvx", Required: false, Description: "Run Python-based MCP servers (SQLite)"},
		},
		MCPServers: []MCPTemplate{
			{
				Name:             "postgres",
				Transport:        config.MCPTransportStdio,
				RequiredBinary:   "npx",
				RequiredVaultKey: "POSTGRES_URL",
				Server: config.MCPServerConfig{
					Name:      "postgres",
					Transport: config.MCPTransportStdio,
					Command:   "npx",
					Args:      []string{"-y", "@modelcontextprotocol/server-postgres", "vault:POSTGRES_URL"},
					Enabled:   false,
				},
			},
			{
				Name:           "sqlite",
				Transport:      config.MCPTransportStdio,
				RequiredBinary: "uvx",
				Server: config.MCPServerConfig{
					Name:      "sqlite",
					Transport: config.MCPTransportStdio,
					Command:   "uvx",
					Args:      []string{"mcp-server-sqlite", "--db-path", "./local.db"},
					Enabled:   false,
				},
			},
		},
		Commands: []CommandTemplate{
			{
				Name:        "sql-explain",
				Description: "Analyze SQL query plans, indexes, and performance bottlenecks",
				Content: `---
description: Analyze SQL query structure, EXPLAIN plans, and index usage
mode: plan
---
Inspect the SQL query or EXPLAIN ANALYZE output below in read-only mode.
Identify sequential scans, missing indexes, N+1 patterns, or lock risks, and propose minimal, safe improvements.

Query / plan:
{{input}}`,
			},
			{
				Name:        "migration-review",
				Description: "Review database migrations for lock safety, rollbacks, and data integrity",
				Content: `---
description: Review SQL/ORM migrations for downtime, lock contention, and rollback safety
mode: plan
---
Review the database migration below for production safety:
- Table/metadata lock duration (e.g. concurrent index creation, NOT NULL backfills)
- Backward compatibility with running application code
- Rollback / down-migration safety
- Data loss or constraint risks

Migration:
{{input}}`,
			},
		},
		SetupNotes: []string{
			"Store your read-only PostgreSQL connection string in the vault: `vask auth set POSTGRES_URL`, then set `enabled = true` on `[mcp.servers.postgres]`.",
			"For local SQLite, update `--db-path` under `[mcp.servers.sqlite]` and set `enabled = true`.",
		},
	},
}
