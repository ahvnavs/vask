package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/theme"
	"github.com/vask-ai/vask/internal/version"
)

type doctorReport struct {
	Client   doctorClientInfo   `json:"client"`
	Daemon   doctorDaemonInfo   `json:"daemon"`
	Runner   doctorRunnerInfo   `json:"runner"`
	Provider doctorProviderInfo `json:"provider"`
	MCP      doctorMCPInfo      `json:"mcp"`
	Hints    []string           `json:"hints,omitempty"`
}

type doctorClientInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	BuildDate string `json:"buildDate,omitempty"`
}

type doctorDaemonInfo struct {
	Running       bool   `json:"running"`
	PID           int    `json:"pid,omitempty"`
	SocketPath    string `json:"socketPath"`
	Version       string `json:"version,omitempty"`
	Commit        string `json:"commit,omitempty"`
	VaultMode     string `json:"vaultMode,omitempty"`
	VaultUnlocked bool   `json:"vaultUnlocked,omitempty"`
	RunnerReady   bool   `json:"runnerReady,omitempty"`
	UptimeMs      int64  `json:"uptimeMs,omitempty"`
	Error         string `json:"error,omitempty"`
}

type doctorRunnerInfo struct {
	Binary               string `json:"binary"`
	OK                   bool   `json:"ok"`
	Version              string `json:"version,omitempty"`
	Commit               string `json:"commit,omitempty"`
	IPCVersion           string `json:"ipcVersion,omitempty"`
	LandlockABI          int    `json:"landlockAbi"`
	Seccomp              bool   `json:"seccomp"`
	GitReadOnlyProtected bool   `json:"gitReadOnlyProtected"`
	NetNamespace         bool   `json:"netNamespace"`
	Raw                  string `json:"raw,omitempty"`
	Error                string `json:"error,omitempty"`
}

type doctorProviderInfo struct {
	DefaultProfile  string                  `json:"defaultProfile"`
	DefaultProvider string                  `json:"defaultProvider"`
	DefaultModel    string                  `json:"defaultModel"`
	OllamaBaseURL   string                  `json:"ollamaBaseUrl"`
	OllamaReachable bool                    `json:"ollamaReachable"`
	OllamaError     string                  `json:"ollamaError,omitempty"`
	OllamaModels    []string                `json:"ollamaModels,omitempty"`
	LocalEngines    []llm.LocalEngineStatus `json:"localEngines,omitempty"`
	SmallLocalModel bool                    `json:"smallLocalModel"`
	CPUOnly         bool                    `json:"cpuOnly"`
}

type doctorMCPServer struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Source    string `json:"source"`
	Enabled   bool   `json:"enabled"`
	Trusted   bool   `json:"trusted"`
	Status    string `json:"status"`
	ToolCount int    `json:"toolCount"`
	LastError string `json:"lastError,omitempty"`
}

type doctorMCPInfo struct {
	Servers  []doctorMCPServer `json:"servers"`
	Warnings []string          `json:"warnings,omitempty"`
	Error    string            `json:"error,omitempty"`
}

func runDoctorCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	workspace := fs.String("workspace", "", "Workspace root to inspect .vask.toml (defaults to cwd)")
	asJSON := fs.Bool("json", false, "Output raw JSON")
	fix := fs.Bool("fix", false, "Safely remediate supported issues (seed starter commands, remove stale socket)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if rejectExtraArgs(fs) {
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

	ws := resolveWorkspaceFlag(*workspace)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	report := collectDoctorReport(ctx, opts, ws)
	if *fix {
		applyDoctorFixes(ctx, opts, &report)
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
		return 0
	}

	printDoctorReport(report)
	return 0
}

func collectDoctorReport(ctx context.Context, opts commonOpts, ws string) doctorReport {
	sock := opts.SocketPath
	if sock == "" {
		sock = client.DefaultSocketPath()
	}

	var report doctorReport
	report.Client = doctorClientInfo{
		Version:   version.Version,
		Commit:    version.Commit,
		BuildDate: version.BuildDate,
	}
	report.Daemon = doctorDaemonInfo{SocketPath: sock}

	wsCfg, cfgErr := opts.loadConfig(ws, "", false, "", false, "", false)

	var daemonClient *client.Client
	dStatus := client.GetDaemonStatus(ctx, sock)
	if dStatus.Running {
		report.Daemon.Running = true
		report.Daemon.PID = dStatus.PID
		report.Daemon.UptimeMs = dStatus.UptimeMs
		c, err := client.Dial(ctx, sock)
		if err != nil {
			report.Daemon.Error = err.Error()
		} else {
			initRes, err := c.Initialize(ctx, "vask-doctor", appVersion)
			if err != nil {
				report.Daemon.Error = err.Error()
				_ = c.Close()
			} else {
				daemonClient = c
				report.Daemon.Version = initRes.DaemonVersion
				report.Daemon.Commit = initRes.DaemonCommit
				report.Daemon.VaultMode = initRes.VaultMode
				report.Daemon.VaultUnlocked = initRes.VaultUnlocked
				report.Daemon.RunnerReady = initRes.RunnerReady
			}
		}
	}
	if daemonClient != nil {
		defer daemonClient.Close()
	}

	report.Runner = checkRunnerHealth(ctx, opts.RunnerBin)

	// Provider & local engine diagnostics.
	var ollamaURL string
	var defaultProfile, defaultModel, defaultProvider, defaultBaseURL string
	var modelNames []string
	var localEngines []llm.LocalEngineStatus
	var ollamaReachable bool
	var ollamaErr string

	if daemonClient != nil {
		if mRes, err := daemonClient.ModelsList(ctx, ipc.ModelsListParams{WorkspaceRoot: ws}); err == nil {
			defaultProfile = mRes.DefaultProfile
			defaultModel = mRes.DefaultModel
			ollamaURL = mRes.OllamaBaseURL
			ollamaReachable = mRes.OllamaReachable
			ollamaErr = mRes.OllamaError
			for _, p := range mRes.Profiles {
				if p.Name == defaultProfile {
					defaultProvider = p.Provider
					defaultBaseURL = p.BaseURL
					break
				}
			}
			for _, m := range mRes.OllamaModels {
				modelNames = append(modelNames, m.Name)
			}
			for _, eng := range mRes.LocalEngines {
				localEngines = append(localEngines, llm.LocalEngineStatus{
					Name:        eng.Name,
					DisplayName: eng.DisplayName,
					BaseURL:     eng.BaseURL,
					Reachable:   eng.Reachable,
					Models:      eng.Models,
					Error:       eng.Error,
				})
			}
		}
	}
	if ollamaURL == "" && cfgErr == nil {
		rawOllama := strings.TrimSpace(wsCfg.OllamaBaseURL)
		if (rawOllama == "" || rawOllama == "http://127.0.0.1:11434") && wsCfg.Profiles != nil {
			if p, ok := wsCfg.Profiles["ollama"]; ok && strings.TrimSpace(p.BaseURL) != "" {
				rawOllama = strings.TrimSpace(p.BaseURL)
			}
		}
		ollamaURL = llm.NormalizeOllamaBaseURL(rawOllama)
	}
	if defaultProfile == "" && cfgErr == nil {
		defaultProfile = wsCfg.Provider
		if p, ok := wsCfg.Profiles[defaultProfile]; ok {
			defaultProvider = p.Provider
			defaultBaseURL = p.BaseURL
			if defaultModel == "" {
				defaultModel = p.Model
			}
		}
		if defaultBaseURL == "" {
			defaultBaseURL = wsCfg.EffectiveOpenAIBaseURL()
		}
		if strings.TrimSpace(wsCfg.Model) != "" {
			defaultModel = wsCfg.Model
		}
	}

	isLocalOllamaProfile := (defaultProvider == "" || defaultProvider == string(llm.ProviderOpenAICompat)) &&
		!llm.IsCloudBaseURL(defaultBaseURL) &&
		isLocalOllamaEndpoint(defaultBaseURL, ollamaURL)

	var tagModels []llm.OllamaModel
	if ollamaURL != "" {
		if discovered, ok, err := llm.DiscoverOllamaModels(ctx, ollamaURL, nil); ok {
			ollamaReachable = true
			ollamaErr = ""
			tagModels = discovered
			if len(modelNames) == 0 {
				for _, m := range discovered {
					modelNames = append(modelNames, m.Name)
				}
			}
			if isLocalOllamaProfile && (defaultModel == "" || (daemonClient == nil && !wsCfg.HasExplicitModelForProfile(defaultProfile))) {
				if sel := llm.SelectFallbackOllamaModel(discovered, defaultModel); sel != "" {
					defaultModel = sel
				}
			}
		} else if err != nil && !ollamaReachable {
			ollamaErr = err.Error()
		}
	}
	if len(localEngines) == 0 {
		localEngines = llm.DiscoverLocalEngines(ctx, ollamaURL, nil)
	}

	var runningModels []llm.OllamaRunningModel
	if ollamaReachable {
		runningModels, _, _ = llm.DiscoverOllamaRunning(ctx, ollamaURL, nil)
	}

	smallLocal := isLocalOllamaProfile && isSmallLocalModel(defaultModel, tagModels, runningModels)
	cpuOnly := isLocalOllamaProfile && ollamaReachable && detectCPUOnlyInference(ctx, runningModels)

	report.Provider = doctorProviderInfo{
		DefaultProfile:  defaultProfile,
		DefaultProvider: defaultProvider,
		DefaultModel:    defaultModel,
		OllamaBaseURL:   ollamaURL,
		OllamaReachable: ollamaReachable,
		OllamaError:     ollamaErr,
		OllamaModels:    modelNames,
		LocalEngines:    localEngines,
		SmallLocalModel: smallLocal,
		CPUOnly:         cpuOnly,
	}

	// MCP diagnostics.
	if daemonClient != nil {
		mcpRes, err := daemonClient.MCPList(ctx, ipc.MCPListParams{WorkspaceRoot: ws})
		if err != nil {
			report.MCP.Error = err.Error()
		} else {
			report.MCP.Warnings = mcpRes.Warnings
			for _, s := range mcpRes.Servers {
				report.MCP.Servers = append(report.MCP.Servers, doctorMCPServer{
					Name:      s.Name,
					Transport: s.Transport,
					Source:    s.Source,
					Enabled:   s.Enabled,
					Trusted:   s.Trusted,
					Status:    s.Status,
					ToolCount: len(s.Tools),
					LastError: s.LastError,
				})
			}
		}
	} else if cfgErr == nil {
		report.MCP.Warnings = wsCfg.MCPWarnings
		for _, s := range wsCfg.MCPServers {
			status := "daemon_stopped"
			if !s.Enabled {
				status = "disabled"
			} else if !s.Trusted {
				status = "untrusted"
			}
			report.MCP.Servers = append(report.MCP.Servers, doctorMCPServer{
				Name:      s.Name,
				Transport: s.Transport,
				Source:    s.Source,
				Enabled:   s.Enabled,
				Trusted:   s.Trusted,
				Status:    status,
			})
		}
	}

	// Build concise actionable hints.
	if !report.Daemon.Running {
		report.Hints = append(report.Hints, "vaskd is not running; start it with `vask daemon start`.")
	}
	if !report.Runner.OK {
		report.Hints = append(report.Hints, "vask-runner --health failed; rebuild and install with `make install`.")
	} else if report.Runner.LandlockABI == 0 || !report.Runner.Seccomp {
		report.Hints = append(report.Hints, "Linux Landlock or seccomp-bpf is unavailable on this kernel; sandboxed exec requires `--allow-degraded-sandbox`.")
	}
	if smallLocal || cpuOnly {
		var reason []string
		if smallLocal {
			reason = append(reason, fmt.Sprintf("small local model %q (<=3B)", defaultModel))
		}
		if cpuOnly {
			reason = append(reason, "CPU-only Ollama inference")
		}
		report.Hints = append(report.Hints, fmt.Sprintf(
			"Detected %s. Tool calls may be slow or unreliable. Choose a cloud provider with `vask init` or try `ollama pull qwen2.5-coder:7b` on a GPU.",
			strings.Join(reason, " with "),
		))
	}
	return report
}

func resolveDoctorRunnerBin(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if env := strings.TrimSpace(os.Getenv("VASK_RUNNER_BIN")); env != "" {
		return env
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "vask-runner")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return "vask-runner"
}

func checkRunnerHealth(ctx context.Context, explicitBin string) doctorRunnerInfo {
	bin := resolveDoctorRunnerBin(explicitBin)
	info := doctorRunnerInfo{Binary: bin}

	runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, "--health")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		info.Error = errMsg
		return info
	}

	raw := strings.TrimSpace(stdout.String())
	info.Raw = raw
	fields := strings.Fields(raw)
	if len(fields) == 0 || fields[0] != "ok" {
		info.Error = fmt.Sprintf("unexpected health output: %q", raw)
		return info
	}
	info.OK = true
	for _, f := range fields[1:] {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch k {
		case "vask-runner":
			info.Version = v
		case "commit":
			info.Commit = v
		case "ipc":
			info.IPCVersion = v
		case "landlockAbi":
			info.LandlockABI, _ = strconv.Atoi(v)
		case "seccomp":
			info.Seccomp = v == "true"
		case "gitReadOnlyProtected":
			info.GitReadOnlyProtected = v == "true"
		case "netNamespace":
			info.NetNamespace = v == "true"
		}
	}
	return info
}

func isSmallLocalModel(modelName string, tagModels []llm.OllamaModel, runningModels []llm.OllamaRunningModel) bool {
	target := strings.TrimSpace(modelName)
	if target == "" {
		return false
	}
	for _, rm := range runningModels {
		if rm.Name == target || strings.TrimSuffix(rm.Name, ":latest") == strings.TrimSuffix(target, ":latest") {
			if isSmallParamSize(rm.Details.ParameterSize) {
				return true
			}
		}
	}
	for _, tm := range tagModels {
		if tm.Name == target || strings.TrimSuffix(tm.Name, ":latest") == strings.TrimSuffix(target, ":latest") {
			if isSmallParamSize(tm.Details.ParameterSize) {
				return true
			}
			if tm.Size > 0 && tm.Size < 2600*1024*1024 {
				return true
			}
		}
	}
	lower := strings.ToLower(target)
	for _, pat := range []string{":0.5b", ":1b", ":1.5b", ":2b", ":3b", "llama3.2:latest", "llama3.2:3b", "llama3.2:1b"} {
		if lower == pat || strings.HasSuffix(lower, pat) {
			return true
		}
	}
	return false
}

func isSmallParamSize(paramSize string) bool {
	s := strings.ToUpper(strings.TrimSpace(paramSize))
	if !strings.HasSuffix(s, "B") {
		return false
	}
	val, err := strconv.ParseFloat(strings.TrimSuffix(s, "B"), 64)
	if err != nil {
		return false
	}
	return val > 0 && val <= 3.5
}

func isLocalOllamaEndpoint(profileBaseURL, ollamaBaseURL string) bool {
	trimmed := strings.TrimSpace(profileBaseURL)
	if trimmed == "" {
		return true
	}
	normProfile := llm.NormalizeOllamaBaseURL(trimmed)
	normOllama := llm.NormalizeOllamaBaseURL(ollamaBaseURL)
	if strings.EqualFold(normProfile, normOllama) {
		return true
	}
	lower := strings.ToLower(normProfile)
	return strings.HasPrefix(lower, "http://127.0.0.1:") ||
		strings.HasPrefix(lower, "http://localhost:") ||
		strings.HasPrefix(lower, "http://[::1]:")
}

func detectCPUOnlyInference(ctx context.Context, runningModels []llm.OllamaRunningModel) bool {
	if len(runningModels) > 0 {
		allCPU := true
		for _, rm := range runningModels {
			if rm.SizeVRAM > 0 {
				allCPU = false
				break
			}
		}
		if allCPU {
			return true
		}
		return false
	}
	// If no model is currently loaded in /api/ps, check if nvidia-smi reports a GPU.
	smiPath, err := exec.LookPath("nvidia-smi")
	if err != nil || smiPath == "" {
		return true
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, smiPath, "-L").Output()
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return true
	}
	return false
}

func printDoctorReport(r doctorReport) {
	c := theme.UseColor(os.Stdout)
	out := terminalWrapWriter{output: os.Stdout, width: terminalColumns(os.Stdout)}
	lbl := func(s string) string { return theme.Fg(c, theme.ArchitecturalAsh, s) }
	val := func(s string) string { return theme.Fg(c, theme.AlabasterSilk, s) }
	okBadge, errBadge := "ok", "error"
	if c {
		okBadge = theme.Badge(c, theme.VerdigrisMint, theme.SuccessFill, "( ok )")
		errBadge = theme.Bold(c, theme.CrimsonRose, "( error )")
	}

	fmt.Fprintf(out, "%s %s\n", lbl("vask:       "), val(fmt.Sprintf("%s (commit=%s built=%s)", r.Client.Version, r.Client.Commit, r.Client.BuildDate)))
	if r.Daemon.Running {
		commitPart := ""
		if r.Daemon.Commit != "" {
			commitPart = " commit=" + r.Daemon.Commit
		}
		fmt.Fprintf(out, "%s %s\n", lbl("vaskd:      "),
			theme.Bold(c, theme.Success, "running")+val(fmt.Sprintf(" (pid=%d version=%s%s vault=%s/%s runnerReady=%v socket=%s)",
				r.Daemon.PID, r.Daemon.Version, commitPart, r.Daemon.VaultMode, lockedLabel(!r.Daemon.VaultUnlocked),
				r.Daemon.RunnerReady, r.Daemon.SocketPath)))
		if r.Daemon.Error != "" {
			fmt.Fprintf(out, "  %s     %s\n", errBadge, theme.Fg(c, theme.CrimsonRose, r.Daemon.Error))
		}
	} else {
		fmt.Fprintf(out, "%s %s\n", lbl("vaskd:      "), theme.Fg(c, theme.CrimsonRose, "stopped")+val(fmt.Sprintf(" (socket=%s)", r.Daemon.SocketPath)))
	}

	if r.Runner.OK {
		commitPart := ""
		if r.Runner.Commit != "" {
			commitPart = " commit=" + r.Runner.Commit
		}
		fmt.Fprintf(out, "%s %s %s\n", lbl("vask-runner:"), okBadge,
			val(fmt.Sprintf("(version=%s%s landlockAbi=%d seccomp=%v gitReadOnlyProtected=%v netNamespace=%v)",
				r.Runner.Version, commitPart, r.Runner.LandlockABI, r.Runner.Seccomp, r.Runner.GitReadOnlyProtected, r.Runner.NetNamespace)))
	} else {
		fmt.Fprintf(out, "%s %s (%s)\n", lbl("vask-runner:"), errBadge, theme.Fg(c, theme.CrimsonRose, r.Runner.Error))
	}

	fmt.Fprintf(out, "%s %s\n", lbl("Provider:   "),
		val(fmt.Sprintf("profile=%s provider=%s model=%s", r.Provider.DefaultProfile, r.Provider.DefaultProvider, r.Provider.DefaultModel)))
	if r.Provider.OllamaReachable {
		placement := "gpu/unknown"
		if r.Provider.CPUOnly {
			placement = "CPU-only"
		}
		fmt.Fprintf(out, "%s %s\n", lbl("Ollama:     "),
			val(fmt.Sprintf("reachable at %s (%d model(s), inference=%s)", r.Provider.OllamaBaseURL, len(r.Provider.OllamaModels), placement)))
	} else {
		fmt.Fprintf(out, "%s %s\n", lbl("Ollama:     "),
			theme.Fg(c, theme.CrimsonRose, fmt.Sprintf("unreachable at %s (%s)", r.Provider.OllamaBaseURL, r.Provider.OllamaError)))
	}
	if len(r.Provider.LocalEngines) > 0 {
		var engineSummaries []string
		for _, eng := range r.Provider.LocalEngines {
			if eng.Reachable {
				engineSummaries = append(engineSummaries, fmt.Sprintf("%s=up(%d)", eng.Name, len(eng.Models)))
			} else {
				engineSummaries = append(engineSummaries, fmt.Sprintf("%s=down", eng.Name))
			}
		}
		fmt.Fprintf(out, "%s     %s\n", cliHeading("Engines:"), val(strings.Join(engineSummaries, " ")))
	}

	if len(r.MCP.Servers) == 0 {
		fmt.Fprintln(out, "MCP servers: (none)")
	} else {
		fmt.Fprintln(out, cliHeading("MCP servers:"))
		for _, s := range r.MCP.Servers {
			line := fmt.Sprintf("  - %s: status=%s tools=%d transport=%s source=%s trusted=%v",
				s.Name, s.Status, s.ToolCount, s.Transport, s.Source, s.Trusted)
			if s.LastError != "" {
				line += fmt.Sprintf(" error=%q", s.LastError)
			}
			fmt.Fprintln(out, line)
		}
	}
	for _, w := range r.MCP.Warnings {
		fmt.Fprintf(out, "%s %s\n", theme.Bold(c, theme.Warning, "MCP warning:"), w)
	}
	for _, h := range r.Hints {
		fmt.Fprintf(out, "Hint:        %s\n", h)
	}
}

func applyDoctorFixes(ctx context.Context, opts commonOpts, report *doctorReport) {
	cfgDir := opts.resolvedConfigDir()
	if seeded, err := config.SeedStarterCommands(cfgDir); err != nil {
		report.Hints = append(report.Hints, "fix: could not seed starter commands: "+err.Error())
	} else if seeded > 0 {
		report.Hints = append(report.Hints, fmt.Sprintf("fix: seeded %d starter command(s) into %s/commands", seeded, cfgDir))
	}

	sockPath := report.Daemon.SocketPath
	if sockPath != "" && !report.Daemon.Running && report.Daemon.PID == 0 {
		if removed, err := client.RemoveStaleDaemonSocket(ctx, sockPath); err != nil {
			report.Hints = append(report.Hints, "fix: could not remove stale socket: "+err.Error())
		} else if removed {
			report.Hints = append(report.Hints, fmt.Sprintf("fix: removed stale socket %s", sockPath))
		}
	}

	if report.Provider.DefaultProvider == "" && !report.Provider.OllamaReachable {
		report.Hints = append(report.Hints, "remediate provider: run `vask init --provider gemini` or `vask auth set GEMINI_API_KEY`")
	}
	if report.Runner.OK && report.Runner.LandlockABI == 0 {
		report.Hints = append(report.Hints, "remediate kernel: upgrade to Linux 5.13+ with Landlock LSM enabled (sandbox defaults remain strict)")
	}
}
