package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/term"

	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/tui"
	"github.com/vask-ai/vask/internal/version"
)

var appVersion = version.Version

type commonOpts struct {
	SocketPath           string
	DataDir              string
	ConfigDir            string
	RunnerBin            string
	AllowDegradedSandbox bool
	AllowEnvFallback     bool
	OllamaBaseURL        string
	OpenAIBaseURL        string
	GeminiBaseURL        string
	NoAutostart          bool

	setFlags map[string]bool
}

func defaultCommonOpts() commonOpts {
	return commonOpts{
		AllowEnvFallback: config.HasAnyProviderEnvVar(),
		OllamaBaseURL:    os.Getenv("VASK_OLLAMA_BASE_URL"),
		OpenAIBaseURL:    os.Getenv("VASK_OPENAI_BASE_URL"),
		GeminiBaseURL:    os.Getenv("VASK_GEMINI_BASE_URL"),
		setFlags:         make(map[string]bool),
	}
}

func bindCommonFlags(fs *flag.FlagSet, o *commonOpts) {
	fs.StringVar(&o.SocketPath, "socket", o.SocketPath, "vaskd Unix domain socket path")
	fs.StringVar(&o.DataDir, "data-dir", o.DataDir, "vaskd SQLite data directory (for autostart/daemon)")
	fs.StringVar(&o.ConfigDir, "config-dir", o.ConfigDir, "vaskd vault config directory (for autostart/daemon)")
	fs.StringVar(&o.RunnerBin, "runner-bin", o.RunnerBin, "Path to vask-runner binary (for autostart/daemon)")
	fs.BoolVar(&o.AllowDegradedSandbox, "allow-degraded-sandbox", o.AllowDegradedSandbox, "Allow degraded sandbox if kernel lacks Landlock/seccomp")
	fs.BoolVar(&o.AllowEnvFallback, "allow-env-fallback", o.AllowEnvFallback, "Allow supported provider API keys from the environment in vaskd")
	fs.StringVar(&o.OllamaBaseURL, "ollama-base-url", o.OllamaBaseURL, "Base URL for local Ollama model discovery/API")
	fs.StringVar(&o.OpenAIBaseURL, "openai-base-url", o.OpenAIBaseURL, "Base URL for OpenAI-compatible provider")
	fs.StringVar(&o.GeminiBaseURL, "gemini-base-url", o.GeminiBaseURL, "Base URL for native Gemini provider")
	fs.BoolVar(&o.NoAutostart, "no-autostart", o.NoAutostart, "Fail instead of automatically starting vaskd")
}

func (o commonOpts) launchOptions() client.DaemonLaunchOptions {
	return client.DaemonLaunchOptions{
		SocketPath:           o.SocketPath,
		DataDir:              o.DataDir,
		ConfigDir:            o.ConfigDir,
		RunnerBin:            o.RunnerBin,
		AllowDegradedSandbox: o.AllowDegradedSandbox,
		AllowEnvFallback:     o.AllowEnvFallback,
		OllamaBaseURL:        o.OllamaBaseURL,
		OpenAIBaseURL:        o.OpenAIBaseURL,
		GeminiBaseURL:        o.GeminiBaseURL,
		NoAutostart:          o.NoAutostart,
	}
}

func (o commonOpts) resolvedConfigDir() string {
	if strings.TrimSpace(o.ConfigDir) != "" {
		return o.ConfigDir
	}
	if strings.TrimSpace(o.DataDir) != "" {
		return filepath.Join(o.DataDir, "config")
	}
	return config.DefaultConfigDir()
}

func (o commonOpts) loadConfig(wsRoot string, provider string, hasProvider bool, model string, hasModel bool, approval string, hasApproval bool) (config.Config, error) {
	return config.Load(o.resolvedConfigDir(), wsRoot, config.CLIOverrides{
		Provider:         provider,
		HasProvider:      hasProvider,
		Model:            model,
		HasModel:         model != "" && hasModel,
		ApprovalMode:     approval,
		HasApprovalMode:  hasApproval,
		OllamaBaseURL:    o.OllamaBaseURL,
		HasOllamaBaseURL: o.setFlags["ollama-base-url"],
		OpenAIBaseURL:    o.OpenAIBaseURL,
		HasOpenAIBaseURL: o.setFlags["openai-base-url"],
		GeminiBaseURL:    o.GeminiBaseURL,
		HasGeminiBaseURL: o.setFlags["gemini-base-url"],
	})
}

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	opts := defaultCommonOpts()

	rootFS := flag.NewFlagSet("vask", flag.ContinueOnError)
	rootFS.SetOutput(os.Stderr)
	bindCommonFlags(rootFS, &opts)

	showVersion := rootFS.Bool("version", false, "Print vask version and exit")
	showHealth := rootFS.Bool("health", false, "Print vask client health status and exit")
	prompt := rootFS.String("p", "", "Headless mode: submit a single prompt and exit")
	promptLong := rootFS.String("prompt", "", "Headless mode: submit a single prompt and exit")
	outputFormat := rootFS.String("output-format", "text", "Headless output format: text|json|ndjson")
	sessionID := rootFS.String("session", "", "Attach to an existing session ID")
	afterSeq := rootFS.Int64("after-seq", 0, "Replay events after sequence number when attaching")
	provider := rootFS.String("provider", "", "Provider preset or configured profile (see vask models)")
	model := rootFS.String("model", "", "Model name override")
	mode := rootFS.String("mode", "", "Execution mode: code|plan|architect|ask")
	approval := rootFS.String("approval", "ask", "Approval mode: ask|auto")
	withMCP := rootFS.Bool("with-mcp", false, "Attach configured MCP tool schemas on every turn (bypass lazy core_tools_first scoping)")
	toolScope := rootFS.String("tool-scope", "", "Tool schema exposure scope: core_tools_first|core|all")
	title := rootFS.String("title", "", "Optional title when creating a new session")
	quiet := rootFS.Bool("quiet", false, "Suppress headless progress messages on stderr")

	rootFS.Usage = printRootUsage

	if err := rootFS.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	rootFS.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

	if *showVersion {
		fmt.Println(version.FormatBinary("vask", ipc.ProtocolVersion))
		return 0
	}
	if *showHealth {
		fmt.Printf("ok vask=%s commit=%s ipc=%s\n", version.Version, version.Commit, ipc.ProtocolVersion)
		return 0
	}

	rest := rootFS.Args()
	if len(rest) > 0 {
		switch rest[0] {
		case "init":
			return runInitCmd(opts, rest[1:])
		case "bench":
			return runBenchCmd(opts, rest[1:])
		case "sessions":
			return runSessionsCmd(opts, rest[1:])
		case "attach":
			return runAttachCmd(opts, rest[1:])
		case "daemon":
			return runDaemonCmd(opts, rest[1:])
		case "auth":
			return runAuthCmd(opts, rest[1:])
		case "models":
			return runModelsCmd(opts, rest[1:])
		case "mcp":
			return runMCPCmd(opts, rest[1:])
		case "pack":
			return runPackCmd(opts, rest[1:])
		case "run":
			return runRunCmd(opts, rest[1:])
		case "index":
			return runIndexCmd(opts, rest[1:])
		case "diff":
			return runDiffCmd(opts, rest[1:])
		case "rewind":
			return runRewindCmd(opts, rest[1:])
		case "web":
			return runWebCmd(opts, rest[1:])
		case "acp":
			return runACPCmd(opts, rest[1:])
		case "agents":
			return runAgentsCmd(opts, rest[1:])
		case "schedule":
			return runScheduleCmd(opts, rest[1:])
		case "win-bridge":
			return runWinBridgeCmd(opts, rest[1:])
		case "doctor":
			return runDoctorCmd(opts, rest[1:])
		case "completion":
			return runCompletionCmd(opts, rest[1:])
		case "help":
			if len(rest) > 1 {
				return runCLI(append(rest[1:], "--help"))
			}
			printRootUsage()
			return 0
		default:
			fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", rest[0])
			printRootUsage()
			return 2
		}
	}

	headlessPrompt := *prompt
	if headlessPrompt == "" {
		headlessPrompt = *promptLong
	}

	if opts.setFlags["p"] || opts.setFlags["prompt"] {
		if opts.setFlags["after-seq"] {
			fmt.Fprintln(os.Stderr, "--after-seq applies only when attaching interactively")
			return 2
		}
		return runHeadless(opts, headlessConfig{
			Prompt:       headlessPrompt,
			OutputFormat: *outputFormat,
			SessionID:    *sessionID,
			Provider:     *provider,
			HasProvider:  opts.setFlags["provider"],
			Model:        *model,
			HasModel:     opts.setFlags["model"],
			Mode:         *mode,
			HasMode:      opts.setFlags["mode"],
			Approval:     *approval,
			HasApproval:  opts.setFlags["approval"],
			WithMCP:      *withMCP,
			ToolScope:    *toolScope,
			HasToolScope: opts.setFlags["tool-scope"],
			Title:        *title,
			Quiet:        *quiet,
		})
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		if opts.setFlags["after-seq"] {
			fmt.Fprintln(os.Stderr, "--after-seq applies only when attaching interactively")
			return 2
		}
		stdinText, truncated, serr := readBoundedStdinUTF8(os.Stdin, maxHeadlessStdinBytes)
		if serr != nil {
			fmt.Fprintf(os.Stderr, "failed to read stdin: %v\n", serr)
			return 1
		}
		if strings.TrimSpace(stdinText) != "" {
			if truncated {
				stdinText += "\n\n[stdin truncated at 256 KiB]"
			}
			return runHeadless(opts, headlessConfig{
				Prompt:       "",
				StdinData:    stdinText,
				StdinLoaded:  true,
				OutputFormat: *outputFormat,
				SessionID:    *sessionID,
				Provider:     *provider,
				HasProvider:  opts.setFlags["provider"],
				Model:        *model,
				HasModel:     opts.setFlags["model"],
				Mode:         *mode,
				HasMode:      opts.setFlags["mode"],
				Approval:     *approval,
				HasApproval:  opts.setFlags["approval"],
				WithMCP:      *withMCP,
				ToolScope:    *toolScope,
				HasToolScope: opts.setFlags["tool-scope"],
				Title:        *title,
				Quiet:        *quiet,
			})
		}
	}

	if opts.setFlags["output-format"] {
		fmt.Fprintln(os.Stderr, "--output-format requires a prompt or non-empty piped stdin")
		return 2
	}
	return runInteractiveTUI(opts, interactiveConfig{
		SessionID:    *sessionID,
		AfterSeq:     *afterSeq,
		Provider:     *provider,
		HasProvider:  opts.setFlags["provider"],
		Model:        *model,
		HasModel:     opts.setFlags["model"],
		Mode:         *mode,
		HasMode:      opts.setFlags["mode"],
		Approval:     *approval,
		HasApproval:  opts.setFlags["approval"],
		WithMCP:      *withMCP,
		ToolScope:    *toolScope,
		HasToolScope: opts.setFlags["tool-scope"],
		Title:        *title,
	})
}

type interactiveConfig struct {
	SessionID    string
	AfterSeq     int64
	Provider     string
	HasProvider  bool
	Model        string
	HasModel     bool
	Mode         string
	HasMode      bool
	Approval     string
	HasApproval  bool
	WithMCP      bool
	ToolScope    string
	HasToolScope bool
	Title        string
}

func runInteractiveTUI(opts commonOpts, cfg interactiveConfig) int {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		fmt.Fprintln(os.Stderr, "Interactive mode requires a terminal. Use vask -p or pipe a prompt into vask.")
		return 2
	}
	if cfg.AfterSeq < 0 || (cfg.AfterSeq > 0 && cfg.SessionID == "") {
		fmt.Fprintln(os.Stderr, "--after-seq must be non-negative and requires an existing session")
		return 2
	}

	wsRoot, err := os.Getwd()
	if err != nil {
		wsRoot = "."
	}
	if abs, err := filepath.Abs(wsRoot); err == nil {
		wsRoot = abs
	}

	bootRes, err := config.BootstrapFirstRun(context.Background(), opts.resolvedConfigDir(), opts.OllamaBaseURL, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "first-run setup failed: %v\n", err)
		return 1
	}

	var initialNotice string
	if bootRes.Bootstrapped {
		srcDesc := "local engine"
		if bootRes.Detected.Source == "env" {
			srcDesc = bootRes.Detected.EnvVar
		}
		initialNotice = fmt.Sprintf("First-run setup complete: configured %s (%s) from %s.", bootRes.Detected.Profile, bootRes.Detected.Model, srcDesc)
		if bootRes.CommandsSeeded > 0 {
			initialNotice += " Seeded starter commands: /review, /fix, /test, /commit, /explain."
		}
	}

	if !bootRes.ConfigExists && !bootRes.Bootstrapped && !cfg.HasProvider && !cfg.HasModel && cfg.SessionID == "" {
		if handled, exitCode := maybeRunFirstRunOnboarding(opts); handled {
			if exitCode != 0 {
				return exitCode
			}
			initialNotice = "Setup complete. Paste a task below or press /help to explore commands."
		}
	}

	wsCfg, err := opts.loadConfig(wsRoot, cfg.Provider, cfg.HasProvider, cfg.Model, cfg.HasModel, cfg.Approval, cfg.HasApproval)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 2
	}

	if cfg.HasMode {
		wsCfg.Mode = cfg.Mode
	}
	effMode, ok := config.NormalizeMode(wsCfg.Mode)
	if !ok {
		fmt.Fprintf(os.Stderr, "invalid --mode %q (expected code, plan, architect, or ask)\n", wsCfg.Mode)
		return 2
	}

	approvalArg := cfg.Approval
	if !cfg.HasApproval {
		approvalArg = wsCfg.ApprovalMode
	}
	approvalPolicy, ok := normalizeCLIApproval(approvalArg)
	if !ok {
		fmt.Fprintf(os.Stderr, "invalid --approval %q (expected ask or auto)\n", approvalArg)
		return 2
	}
	var toolScopeOverride string
	if cfg.HasToolScope {
		normScope, ok := config.NormalizeToolScope(cfg.ToolScope)
		if !ok {
			fmt.Fprintf(os.Stderr, "invalid --tool-scope %q (expected core_tools_first, core, or all)\n", cfg.ToolScope)
			return 2
		}
		toolScopeOverride = normScope
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	c, initRes, err := connectAndInit(ctx, opts, "vask-tui")
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	effProvider := cfg.Provider
	if !cfg.HasProvider {
		effProvider = wsCfg.Provider
	}
	profile, modelName := resolveProviderAndModel(effProvider, cfg.Model)

	sessID := cfg.SessionID
	var createdRes *ipc.SessionCreateResult
	if sessID == "" {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		created, err := c.SessionCreate(cctx, ipc.SessionCreateParams{
			WorkspaceRoot:   wsRoot,
			ProviderProfile: profile,
			Model:           modelName,
			Mode:            effMode,
			ApprovalPolicy:  approvalPolicy,
			Title:           cfg.Title,
		})
		ccancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "session.create failed: %v\n", err)
			return 1
		}
		createdRes = created
		sessID = created.SessionID
	} else {
		// Look up workspace root metadata for an existing session when attaching.
		lctx, lcancel := context.WithTimeout(context.Background(), 10*time.Second)
		if list, err := c.SessionList(lctx, ipc.SessionListParams{Limit: 200}); err == nil {
			for _, s := range list.Sessions {
				if s.SessionID == sessID {
					wsRoot = s.WorkspaceRoot
					break
				}
			}
		}
		lcancel()
	}

	sub := true
	actx, acancel := context.WithTimeout(context.Background(), 10*time.Second)
	attachRes, err := c.SessionAttach(actx, ipc.SessionAttachParams{
		SessionID: sessID,
		AfterSeq:  cfg.AfterSeq,
		Subscribe: &sub,
	})
	acancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.attach failed: %v\n", err)
		return 1
	}

	displayModel := modelName
	displayProfile := profile
	if createdRes != nil {
		if createdRes.Model != "" {
			displayModel = createdRes.Model
		}
		if createdRes.ProviderProfile != "" {
			displayProfile = createdRes.ProviderProfile
		}
	}
	if cfg.SessionID != "" {
		if attachRes.Model != "" {
			displayModel = attachRes.Model
		}
		if !cfg.HasProvider {
			displayProfile = attachRes.ProviderProfile
		}
		if !cfg.HasMode && attachRes.Mode != "" {
			effMode = attachRes.Mode
		}
		if attachRes.ApprovalPolicy != "" {
			storedApproval, ok := normalizeCLIApproval(attachRes.ApprovalPolicy)
			if ok && cfg.HasApproval && storedApproval != approvalPolicy {
				fmt.Fprintf(os.Stderr, "session uses approval policy %s; start a new session to use --approval %s\n", storedApproval, approvalPolicy)
				return 2
			}
			approvalPolicy = attachRes.ApprovalPolicy
		}
	}
	if displayModel == "" && cfg.SessionID == "" {
		displayModel = profileDefaultModel(displayProfile)
	}

	m := tui.NewModel(tui.Options{
		Backend:         tui.NewClientBackend(c),
		SessionID:       sessID,
		WorkspaceRoot:   wsRoot,
		ConfigDir:       opts.resolvedConfigDir(),
		ProviderProfile: displayProfile,
		Model:           displayModel,
		Mode:            effMode,
		ApprovalMode:    approvalPolicy,
		WithMCP:         cfg.WithMCP,
		ToolScope:       toolScopeOverride,
		RunnerReady:     initRes.RunnerReady,
		LandlockABI:     ipc.ProbeLandlockABI(),
		InitialStatus:   attachRes.Status,
		InitialLastSeq:  attachRes.LastSeq,
		AfterSeq:        cfg.AfterSeq,
		InitialPending:  attachRes.PendingApprovals,
		InitialNotice:   initialNotice,
	})

	prog := tea.NewProgram(m)
	if _, err := prog.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "tui error: %v\n", err)
		return 1
	}
	return 0
}

func connectAndInit(ctx context.Context, opts commonOpts, clientName string) (*client.Client, *ipc.InitializeClientResult, error) {
	c, err := client.EnsureDaemonRunning(ctx, opts.launchOptions())
	if err != nil {
		return nil, nil, err
	}
	res, err := c.Initialize(ctx, clientName, appVersion)
	if err != nil {
		_ = c.Close()
		return nil, nil, fmt.Errorf("initialize failed: %w", err)
	}
	return c, res, nil
}

func normalizeCLIApproval(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "ask", "tiered-default":
		return "ask", true
	case "auto", "workspace-write":
		return "auto", true
	default:
		return "", false
	}
}

func resolveProviderAndModel(provider, model string) (profile, resolvedModel string) {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.TrimSpace(model)

	switch p {
	case "", "coding":
		profile = "coding"
	case "fast", "reasoning", "local-only":
		profile = p
	default:
		if preset, ok := llm.LookupPreset(p); ok {
			profile = preset.Name
		} else {
			profile = strings.TrimSpace(provider)
		}
	}

	for _, prefix := range []string{"gemini/", "openai/", "openai_compat/"} {
		if strings.HasPrefix(m, prefix) {
			prov := strings.TrimSuffix(prefix, "/")
			rest := strings.TrimPrefix(m, prefix)
			m = prov + ":" + rest
			break
		}
	}

	return profile, m
}

func profileDefaultModel(profile string) string {
	switch profile {
	case "fast":
		return "gemini-3.8-flash"
	case "reasoning":
		return "gemini-3.8-pro"
	default:
		if preset, ok := llm.LookupPreset(profile); ok && preset.DefaultModel != "" {
			return preset.DefaultModel
		}
		return "qwen2.5-coder:32b"
	}
}

func maybeRunFirstRunOnboarding(opts commonOpts) (handled bool, exitCode int) {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return false, 0
	}

	// If the user already stored a key in the encrypted vault via `vask auth set`, skip setup prompt.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	c, _, err := connectAndInit(ctx, opts, "vask-onboarding")
	if err == nil {
		st, serr := c.AuthStatus(ctx)
		_ = c.Close()
		cancel()
		if serr == nil && len(st.ConfiguredProviders) > 0 {
			return false, 0
		}
	} else {
		cancel()
	}

	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "Welcome to vask — a local-first, kernel-sandboxed AI coding agent.")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "No provider API key or local inference engine (Ollama, LM Studio, llama.cpp, vLLM)")
	fmt.Fprintln(os.Stderr, "was detected yet. Vask can set up a free-tier cloud preset (Groq or Google Gemini)")
	fmt.Fprintln(os.Stderr, "or a local engine in ~10 seconds.")
	fmt.Fprintln(os.Stderr)
	fmt.Fprint(os.Stderr, "Run quick setup now? [Y/n]: ")

	reader := bufio.NewReader(os.Stdin)
	line, rerr := reader.ReadString('\n')
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return true, 1
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "n" || ans == "no" {
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "To configure vask at any time:")
		fmt.Fprintln(os.Stderr, "  1) Guided setup:     vask init")
		fmt.Fprintln(os.Stderr, "  2) Cloud env key:    export GROQ_API_KEY=...  (or GEMINI_API_KEY=...)")
		fmt.Fprintln(os.Stderr, "  3) Local inference:  ollama serve")
		return true, 0
	}

	code := runInitCmd(opts, nil)
	return true, code
}

func printRootUsage() {
	fmt.Fprint(os.Stderr, `vask — local-first, kernel-sandboxed AI coding agent

Vask separates a Go control plane (vaskd) from an isolated Rust sandbox runner
(vask-runner) so every file edit and command stays contained and auditable.

Usage:
  vask [flags]                         Launch interactive terminal workspace
  vask -p "<prompt>" [flags]           Run a single headless turn (reads piped stdin automatically)
  vask run <command> [args...]         Run a reusable markdown command (/review, /fix, /test, ...)
  vask index [flags]                   Build or search the local SQLite FTS5 workspace index
  vask init [flags]                    Configure a cloud or local provider in ~10 seconds
  vask bench [flags]                   Measure TTFT, tool round-trip latency, and tok/s
  vask sessions [flags]                List persisted sessions
  vask sessions export <session-id> [--format md|json]  Export a session transcript as Markdown or JSON
  vask attach [session-id] [flags]     Attach TUI to an existing (or latest) session
  vask models [flags]                  List configured profiles and discovered local engines
  vask mcp <list|reload|test|inspect|trust>  Manage, inspect, and trust MCP servers
  vask pack <list|info|install>        Browse and install curated MCP + command packs
  vask diff [session-id] [flags]       Show unified diff of session workspace edits
  vask rewind [session-id] [flags]     Revert session workspace edits back N turns
  vask daemon <start|stop|status>      Manage the background vaskd daemon
  vask agents [--session <id>]         List durable background subagents
  vask schedule <add|list|enable|disable|delete|run>  Manage persistent SQLite cron jobs
  vask win-bridge <status|install>     Inspect or install the WSL2 Windows GUI MCP bridge
  vask doctor [flags]                  Check daemon, sandbox, provider, and MCP health
  vask web [flags]                     Start the localhost Web UI and print a one-time login link
  vask acp [flags]                     Run the stdio Agent Client Protocol (ACP) bridge
  vask auth <set|status|lock|unlock>   Manage encrypted provider credentials
  vask completion <bash|zsh|fish>     Print a shell completion script

Common Flags:
  --socket <path>             vaskd Unix domain socket path
  --ollama-base-url <url>     Base URL for local Ollama discovery and inference
  --openai-base-url <url>     Base URL for an OpenAI-compatible provider
  --gemini-base-url <url>     Base URL for the native Google Gemini API
  --provider <name>           Provider preset or configured profile (see vask models)
  --model <name>              Model name override
  --mode <mode>               Agent mode: code|plan|architect|ask (default: code)
  --approval <ask|auto>       Approval policy (default: ask; Elevated actions always prompt)
  --with-mcp                  Attach configured MCP tool schemas on every turn
  --tool-scope <mode>         Tool schema scope: core_tools_first|core|all
  --session <id>              Attach to an existing session ID
  --after-seq <N>             Replay events after sequence number N
  --output-format <fmt>       Headless output format: text|json|ndjson
  --quiet                     Suppress progress messages on stderr in text mode
  --no-autostart              Fail instead of auto-starting vaskd
  --allow-degraded-sandbox    Allow degraded execution when kernel Landlock/seccomp is absent
  --version                   Print version and exit
  --health                    Print health status and exit
`)
}
