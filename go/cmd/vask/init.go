package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/theme"
	"github.com/vask-ai/vask/internal/llm"
)

type initResult struct {
	ConfigPath   string `json:"configPath"`
	Profile      string `json:"profile"`
	ProviderKind string `json:"providerKind"`
	Model        string `json:"model"`
	BaseURL      string `json:"baseUrl,omitempty"`
	ApprovalMode string `json:"approvalMode"`
	SecretKey    string `json:"secretKey,omitempty"`
	SecretStored bool   `json:"secretStored"`
	HealthOK     bool   `json:"healthOk"`
	HealthSkip   bool   `json:"healthSkipped,omitempty"`
	HealthError  string `json:"healthError,omitempty"`
	TTFTMs       int64  `json:"ttftMs,omitempty"`
	TotalMs      int64  `json:"totalMs,omitempty"`
}

func runInitCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask init", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	providerFlag := fs.String("provider", "", "Provider preset (groq|openrouter|openai|gemini|deepseek|ollama|lmstudio|llamacpp|vllm|openai_compat)")
	modelFlag := fs.String("model", "", "Default model name")
	baseURLFlag := fs.String("base-url", "", "Override provider base URL")
	approvalFlag := fs.String("approval", "ask", "Default approval mode: ask|auto")
	skipCheck := fs.Bool("skip-check", false, "Skip live LLM health check and TTFT probe")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

	isTTY := term.IsTerminal(int(os.Stdin.Fd()))
	cfgDir := opts.resolvedConfigDir()
	wsRoot := resolveWorkspaceFlag("")

	var (
		chosenProfile string
		chosenModel   string
		chosenBaseURL string
		chosenAppr    string
		preset        llm.ProviderPreset
		hasPreset     bool
	)

	chosenAppr = strings.TrimSpace(*approvalFlag)
	if normAppr, ok := normalizeCLIApproval(chosenAppr); ok {
		chosenAppr = normAppr
	} else {
		fmt.Fprintf(os.Stderr, "invalid --approval %q (expected ask or auto)\n", chosenAppr)
		return 2
	}

	if strings.TrimSpace(*providerFlag) == "" {
		if !isTTY {
			fmt.Fprintln(os.Stderr, "usage: vask init --provider <groq|openrouter|openai|gemini|deepseek|ollama|lmstudio|llamacpp|vllm|openai_compat> [--model <id>] [--base-url <url>]")
			return 2
		}
		var err error
		chosenProfile, chosenModel, chosenBaseURL, chosenAppr, err = runInteractiveInitPrompts(opts, chosenAppr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "init aborted: %v\n", err)
			return 1
		}
		preset, hasPreset = llm.LookupPreset(chosenProfile)
	} else {
		rawProv := strings.TrimSpace(*providerFlag)
		preset, hasPreset = llm.LookupPreset(rawProv)
		if !hasPreset {
			fmt.Fprintf(os.Stderr, "unknown provider preset %q (expected groq, openrouter, openai, gemini, deepseek, ollama, lmstudio, llamacpp, vllm, or openai_compat)\n", rawProv)
			return 2
		}
		chosenProfile = preset.Name
		chosenModel = strings.TrimSpace(*modelFlag)
		if chosenModel == "" {
			chosenModel = preset.DefaultModel
		}
		chosenBaseURL = strings.TrimRight(strings.TrimSpace(*baseURLFlag), "/")
		if chosenBaseURL == "" {
			chosenBaseURL = preset.BaseURL
		}
		if chosenProfile == "openai_compat" && chosenBaseURL == "" {
			chosenBaseURL = strings.TrimRight(strings.TrimSpace(opts.OpenAIBaseURL), "/")
		}
		if chosenModel == "" {
			fmt.Fprintf(os.Stderr, "--model is required for provider %q\n", chosenProfile)
			return 2
		}
	}

	if !hasPreset {
		preset, hasPreset = llm.LookupPreset(chosenProfile)
	}
	if chosenProfile == "gemini" && opts.GeminiBaseURL != "" && !opts.setFlags["base-url"] && strings.TrimSpace(*baseURLFlag) == "" {
		chosenBaseURL = strings.TrimRight(strings.TrimSpace(opts.GeminiBaseURL), "/")
	}

	// Connect to vaskd so we can store API keys securely in the encrypted vault and run health check.
	connCtx, connCancel := context.WithTimeout(context.Background(), 15*time.Second)
	c, _, err := connectAndInit(connCtx, opts, "vask-init")
	connCancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error connecting to vaskd: %v\n", err)
		return 1
	}
	defer c.Close()

	secretKey := preset.SecretKey
	if secretKey == "" && !preset.Local {
		secretKey = canonicalSecretKey(chosenProfile)
	}
	needsKey := preset.RequireAPIKey || llm.IsCloudBaseURL(chosenBaseURL)

	var secretStored bool
	var usingEnvKeyOnly bool
	if secretKey != "" && (!preset.Local || llm.IsCloudBaseURL(chosenBaseURL)) {
		alreadyInVault := false
		if st, serr := c.AuthStatus(context.Background()); serr == nil {
			for _, k := range st.ConfiguredProviders {
				if k == secretKey {
					alreadyInVault = true
					break
				}
			}
		}

		var enteredSecret string
		if isTTY {
			if alreadyInVault {
				reader := bufio.NewReader(os.Stdin)
				fmt.Fprintf(os.Stderr, "%s is already stored in vault. Replace it? [y/N]: ", secretKey)
				ans, _ := reader.ReadString('\n')
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ans)), "y") {
					enteredSecret, err = readSecretSecure(fmt.Sprintf("Enter API key for %s (%s): ", preset.DisplayName, secretKey))
					if err != nil {
						fmt.Fprintf(os.Stderr, "failed to read API key: %v\n", err)
						return 1
					}
				}
			} else if needsKey {
				enteredSecret, err = readSecretSecure(fmt.Sprintf("Enter API key for %s (%s): ", preset.DisplayName, secretKey))
				if err != nil {
					fmt.Fprintf(os.Stderr, "failed to read API key: %v\n", err)
					return 1
				}
			} else if preset.Name == "openai_compat" {
				enteredSecret, err = readSecretSecure(fmt.Sprintf("Enter API key for %s (%s, optional — press Enter to skip): ", preset.DisplayName, secretKey))
				if err != nil {
					fmt.Fprintf(os.Stderr, "failed to read API key: %v\n", err)
					return 1
				}
			}
		} else {
			// Non-interactive: accept optional secret piped on stdin (matching `vask auth set`).
			raw, rerr := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
			if rerr == nil {
				enteredSecret = strings.TrimRight(string(raw), "\r\n")
			}
		}

		if strings.TrimSpace(enteredSecret) != "" {
			actx, acancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, aerr := c.AuthSet(actx, secretKey, strings.TrimSpace(enteredSecret))
			acancel()
			if aerr != nil {
				fmt.Fprintf(os.Stderr, "auth.set failed: %v\n", aerr)
				return 1
			}
			secretStored = true
		} else if needsKey && !alreadyInVault {
			if preset.EnvVar != "" && strings.TrimSpace(os.Getenv(preset.EnvVar)) != "" {
				usingEnvKeyOnly = true
			} else if !*skipCheck {
				fmt.Fprintf(os.Stderr, "missing API key for %s (%s); pipe key via stdin, run `vask auth set %s`, or pass --skip-check\n",
					preset.DisplayName, secretKey, chosenProfile)
				return 1
			}
		}
	}

	tomlPath, err := config.SaveInitConfig(cfgDir, config.InitConfigParams{
		Profile:      chosenProfile,
		Model:        chosenModel,
		BaseURL:      chosenBaseURL,
		ApprovalMode: chosenAppr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to save config: %v\n", err)
		return 1
	}
	_, _ = config.SeedStarterCommands(cfgDir)

	res := initResult{
		ConfigPath:   tomlPath,
		Profile:      chosenProfile,
		ProviderKind: string(preset.Kind),
		Model:        chosenModel,
		BaseURL:      chosenBaseURL,
		ApprovalMode: chosenAppr,
		SecretKey:    secretKey,
		SecretStored: secretStored,
	}

	if *skipCheck {
		res.HealthSkip = true
	} else {
		hctx, hcancel := context.WithTimeout(context.Background(), 30*time.Second)
		ttft, total, herr := runInitHealthProbe(hctx, c, wsRoot, chosenProfile, chosenModel)
		hcancel()
		if herr != nil {
			res.HealthOK = false
			errMsg := herr.Error()
			if usingEnvKeyOnly && strings.Contains(errMsg, "missing API key") {
				errMsg += fmt.Sprintf(" (client env %s is set, but vaskd requires --allow-env-fallback or storing the key via `vask auth set %s`)", preset.EnvVar, chosenProfile)
			}
			res.HealthError = errMsg
		} else {
			res.HealthOK = true
			res.TTFTMs = ttft.Milliseconds()
			res.TotalMs = total.Milliseconds()
		}
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		if !res.HealthSkip && !res.HealthOK {
			return 1
		}
		return 0
	}

	useColor := theme.UseColor(os.Stdout)
	fmt.Printf("%s %s\n", theme.Bold(useColor, theme.GlacierSlateBlue, "Saved configuration:"), theme.Fg(useColor, theme.WarmAlabaster, res.ConfigPath))
	fmt.Printf("  %s %s (%s)\n", theme.Fg(useColor, theme.MutedSageMist, "Provider:"), res.Profile, res.ProviderKind)
	fmt.Printf("  %s %s\n", theme.Fg(useColor, theme.MutedSageMist, "Model:   "), res.Model)
	if res.BaseURL != "" {
		fmt.Printf("  %s %s\n", theme.Fg(useColor, theme.MutedSageMist, "Base URL:"), res.BaseURL)
	}
	fmt.Printf("  %s %s\n", theme.Fg(useColor, theme.MutedSageMist, "Approval:"), res.ApprovalMode)
	if res.SecretStored {
		fmt.Printf("  %s %s\n", theme.Fg(useColor, theme.MutedSageMist, "Vault:   "), "API key stored in encrypted vault")
	}
	if res.HealthSkip {
		fmt.Printf("  %s %s\n", theme.Fg(useColor, theme.MutedSageMist, "Health:  "), "skipped (--skip-check)")
	} else if res.HealthOK {
		fmt.Printf("  %s %s (ttft=%dms total=%dms)\n", theme.Fg(useColor, theme.MutedSageMist, "Health:  "), theme.Badge(useColor, theme.WarmAlabaster, theme.ForestMoss, "ok"), res.TTFTMs, res.TotalMs)
	} else {
		fmt.Fprintf(os.Stderr, "  Health:   failed (%s)\n", res.HealthError)
		return 1
	}
	fmt.Println("\nNext: run " + theme.Bold(useColor, theme.GlacierSlateBlue, "`vask`") + " to launch the interactive workspace, " + theme.Bold(useColor, theme.GlacierSlateBlue, "`vask run --list`") + " to view starter commands, or " + theme.Bold(useColor, theme.GlacierSlateBlue, "`vask bench`") + " to measure latency.")
	return 0
}

func runInteractiveInitPrompts(opts commonOpts, defaultApproval string) (profile, model, baseURL, approval string, err error) {
	probeCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	engines := llm.DiscoverLocalEngines(probeCtx, opts.OllamaBaseURL, nil)
	cancel()

	engineByName := make(map[string]llm.LocalEngineStatus, len(engines))
	for _, e := range engines {
		engineByName[e.Name] = e
	}

	presets := llm.BuiltinPresets()
	fmt.Fprintln(os.Stderr, "vask setup wizard — choose a fast cloud provider or local inference engine:")
	fmt.Fprintln(os.Stderr)
	for i, p := range presets {
		tag := "cloud"
		if p.Local {
			if eng, ok := engineByName[p.Name]; ok && eng.Reachable {
				tag = fmt.Sprintf("local: running, %d model(s)", len(eng.Models))
			} else {
				tag = "local"
			}
		} else if p.Name == "openai_compat" {
			tag = "custom"
		}
		fmt.Fprintf(os.Stderr, "  %2d) %-14s [%s] — %s\n", i+1, p.DisplayName, tag, p.Description)
	}
	fmt.Fprintln(os.Stderr)

	reader := bufio.NewReader(os.Stdin)
	var chosen llm.ProviderPreset
	for {
		fmt.Fprintf(os.Stderr, "Select provider [1-%d or name, default 1 (Groq)]: ", len(presets))
		line, rerr := reader.ReadString('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return "", "", "", "", rerr
		}
		ans := strings.TrimSpace(line)
		if ans == "" {
			chosen = presets[0]
			break
		}
		if idx, convErr := strconv.Atoi(ans); convErr == nil && idx >= 1 && idx <= len(presets) {
			chosen = presets[idx-1]
			break
		}
		if p, ok := llm.LookupPreset(ans); ok {
			chosen = p
			break
		}
		if errors.Is(rerr, io.EOF) {
			return "", "", "", "", errors.New("eof waiting for provider selection")
		}
		fmt.Fprintf(os.Stderr, "Invalid selection %q.\n", ans)
	}

	baseURL = chosen.BaseURL
	if chosen.Name == "openai_compat" {
		for baseURL == "" {
			fmt.Fprint(os.Stderr, "Enter OpenAI-compatible base URL (e.g. https://api.together.xyz/v1): ")
			line, rerr := reader.ReadString('\n')
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return "", "", "", "", rerr
			}
			baseURL = strings.TrimRight(strings.TrimSpace(line), "/")
			if baseURL == "" && errors.Is(rerr, io.EOF) {
				return "", "", "", "", errors.New("base URL is required for openai_compat")
			}
		}
	} else {
		fmt.Fprintf(os.Stderr, "Base URL [%s]: ", baseURL)
		if line, rerr := reader.ReadString('\n'); rerr == nil || errors.Is(rerr, io.EOF) {
			if custom := strings.TrimRight(strings.TrimSpace(line), "/"); custom != "" {
				baseURL = custom
			}
		}
	}

	defaultModel := chosen.DefaultModel
	if eng, ok := engineByName[chosen.Name]; ok && eng.Reachable && len(eng.Models) > 0 {
		if chosen.Name == "ollama" {
			var om []llm.OllamaModel
			for _, m := range eng.Models {
				om = append(om, llm.OllamaModel{Name: m})
			}
			if sel := llm.SelectFallbackOllamaModel(om, defaultModel); sel != "" {
				defaultModel = sel
			}
		} else {
			defaultModel = eng.Models[0]
		}
	}

	for {
		if defaultModel != "" {
			fmt.Fprintf(os.Stderr, "Model [%s]: ", defaultModel)
		} else {
			fmt.Fprint(os.Stderr, "Model name: ")
		}
		line, rerr := reader.ReadString('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return "", "", "", "", rerr
		}
		m := strings.TrimSpace(line)
		if m == "" {
			m = defaultModel
		}
		if m != "" {
			model = m
			break
		}
		if errors.Is(rerr, io.EOF) {
			return "", "", "", "", errors.New("model is required")
		}
	}

	fmt.Fprintf(os.Stderr, "Default approval mode (ask/auto) [%s]: ", defaultApproval)
	approval = defaultApproval
	if line, rerr := reader.ReadString('\n'); rerr == nil || errors.Is(rerr, io.EOF) {
		if ans := strings.TrimSpace(line); ans != "" {
			if norm, ok := normalizeCLIApproval(ans); ok {
				approval = norm
			}
		}
	}

	return chosen.Name, model, baseURL, approval, nil
}

func runInitHealthProbe(ctx context.Context, c *client.Client, wsRoot, profile, model string) (ttft time.Duration, total time.Duration, err error) {
	created, err := c.SessionCreate(ctx, ipc.SessionCreateParams{
		WorkspaceRoot:   wsRoot,
		ProviderProfile: profile,
		Model:           model,
		ApprovalPolicy:  "ask",
		Title:           "vask init health check",
	})
	if err != nil {
		return 0, 0, fmt.Errorf("session.create: %w", err)
	}

	sub := true
	if _, err := c.SessionAttach(ctx, ipc.SessionAttachParams{
		SessionID: created.SessionID,
		AfterSeq:  created.LastSeq,
		Subscribe: &sub,
	}); err != nil {
		return 0, 0, fmt.Errorf("session.attach: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.SessionDetach(dctx, created.SessionID)
		dcancel()
	}()

	start := time.Now()
	turnRes, err := c.TurnSubmit(ctx, ipc.TurnSubmitParams{
		SessionID: created.SessionID,
		Prompt:    "Reply with OK.",
		ToolScope: config.ToolScopeCore,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("turn.submit: %w", err)
	}

	var firstToken time.Duration
	for {
		select {
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		case ev, ok := <-c.Events():
			if !ok {
				return 0, 0, errors.New("daemon event stream closed during health probe")
			}
			if ev.TurnID != "" && ev.TurnID != turnRes.TurnID {
				continue
			}
			switch ev.Type {
			case "assistant.delta":
				if firstToken == 0 {
					firstToken = time.Since(start)
				}
			case "turn.completed":
				total = time.Since(start)
				if firstToken == 0 {
					firstToken = total
				}
				return firstToken, total, nil
			case "turn.failed":
				var p struct {
					Message string `json:"message"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				msg := strings.TrimSpace(p.Message)
				if msg == "" {
					msg = "health check turn failed"
				}
				return 0, 0, errors.New(msg)
			}
		}
	}
}
