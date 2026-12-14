package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/vask-ai/vask/internal/acp"
	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/theme"
)

func cliHeading(text string) string {
	return theme.Bold(theme.UseColor(os.Stdout), theme.Highlight, text)
}

func runSessionsCmd(opts commonOpts, args []string) int {
	if idx := firstPositionalArg(args); idx >= 0 {
		switch args[idx] {
		case "export":
			rest := append([]string{}, args[:idx]...)
			rest = append(rest, args[idx+1:]...)
			return runSessionsExportCmd(opts, rest)
		case "list":
			rest := append([]string{}, args[:idx]...)
			args = append(rest, args[idx+1:]...)
		}
	}

	fs := flag.NewFlagSet("vask sessions", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	limit := fs.Int("limit", 50, "Maximum number of sessions to display")
	status := fs.String("status", "", "Filter by session status")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if rejectExtraArgs(fs) {
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	res, err := c.SessionList(ctx, ipc.SessionListParams{
		Limit:  *limit,
		Status: *status,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.list failed: %v\n", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}

	if len(res.Sessions) == 0 {
		fmt.Println("No sessions found.")
		return 0
	}

	tw := newTerminalTable(os.Stdout)
	fmt.Fprintln(tw, "ID\tWORKSPACE\tSTATUS\tLAST SEQ\tUPDATED")
	for _, s := range res.Sessions {
		updated := time.UnixMilli(s.UpdatedAt).Local().Format("2006-01-02 15:04:05")
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
			s.SessionID, s.WorkspaceRoot, s.Status, s.LastSeq, updated)
	}
	_ = tw.Flush()
	return 0
}

func runAttachCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask attach", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	afterSeq := fs.Int64("after-seq", 0, "Replay events after sequence number")
	approval := fs.String("approval", "ask", "Approval mode in TUI (ask|auto)")
	withMCP := fs.Bool("with-mcp", false, "Attach configured MCP tool schemas on every turn (bypass lazy core_tools_first scoping)")
	toolScope := fs.String("tool-scope", "", "Tool schema exposure scope: core_tools_first|core|all")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"after-seq": true, "approval": true, "tool-scope": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

	pos := fs.Args()
	var sessID string
	if len(pos) > 1 {
		fmt.Fprintln(os.Stderr, "usage: vask attach [session-id] [--after-seq N]")
		return 2
	}
	if len(pos) == 1 {
		sessID = strings.TrimSpace(pos[0])
	} else {
		resolvedID, rerr := resolveLatestSessionID(opts, resolveWorkspaceFlag(""))
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "cannot attach to latest session: %v\n", rerr)
			return 1
		}
		sessID = resolvedID
	}

	return runInteractiveTUI(opts, interactiveConfig{
		SessionID:    sessID,
		AfterSeq:     *afterSeq,
		Approval:     *approval,
		HasApproval:  opts.setFlags["approval"],
		WithMCP:      *withMCP,
		ToolScope:    *toolScope,
		HasToolScope: opts.setFlags["tool-scope"],
	})
}

// firstPositionalArg returns the index of the first argument that is not a
// flag (or a flag value), or -1 when every argument is a flag. It understands
// the common value flags plus --flag=value form so `vask sessions --socket X
// export <id>` routes to the export subcommand.
func firstPositionalArg(args []string) int {
	valueFlags := map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"limit": true, "status": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return i + 1
			}
			return -1
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] {
				i++
			}
			continue
		}
		return i
	}
	return -1
}

func rejectExtraArgs(fs *flag.FlagSet) bool {
	if fs.NArg() == 0 {
		return false
	}
	fmt.Fprintf(os.Stderr, "%s does not take positional arguments; see %s --help\n", fs.Name(), fs.Name())
	return true
}

func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}

func runDaemonCmd(opts commonOpts, args []string) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: vask daemon <start|stop|status> [flags]")
		if len(args) > 0 && isHelpArg(args[0]) {
			return 0
		}
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("vask daemon "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if rejectExtraArgs(fs) {
		return 2
	}

	sock := opts.SocketPath
	if sock == "" {
		sock = client.DefaultSocketPath()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	switch sub {
	case "start":
		launchOpts := opts.launchOptions()
		launchOpts.NoAutostart = false
		c, err := client.EnsureDaemonRunning(ctx, launchOpts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "daemon start failed: %v\n", err)
			return 1
		}
		initRes, err := c.Initialize(ctx, "vask-cli", appVersion)
		_ = c.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "daemon initialize failed: %v\n", err)
			return 1
		}
		info := client.GetDaemonStatus(ctx, sock)
		fmt.Printf("vaskd running (pid=%d socket=%s version=%s vault=%s/%s runnerReady=%v)\n",
			info.PID, info.SocketPath, initRes.DaemonVersion, initRes.VaultMode,
			lockedLabel(!initRes.VaultUnlocked), initRes.RunnerReady)
		return 0

	case "stop":
		stopped, pid, err := client.StopDaemon(ctx, sock)
		if err != nil {
			fmt.Fprintf(os.Stderr, "daemon stop failed: %v\n", err)
			return 1
		}
		if !stopped {
			fmt.Printf("vaskd is not running (%s)\n", sock)
			return 0
		}
		fmt.Printf("vaskd stopped (pid=%d)\n", pid)
		return 0

	case "status":
		info := client.GetDaemonStatus(ctx, sock)
		if !info.Running {
			fmt.Printf("vaskd: stopped (socket=%s)\n", info.SocketPath)
			return 1
		}
		c, err := client.Dial(ctx, sock)
		if err != nil {
			fmt.Printf("vaskd: running (pid=%d socket=%s uptime=%dms)\n", info.PID, info.SocketPath, info.UptimeMs)
			return 0
		}
		defer c.Close()
		initRes, err := c.Initialize(ctx, "vask-cli", appVersion)
		if err != nil {
			fmt.Printf("vaskd: running (pid=%d socket=%s uptime=%dms)\n", info.PID, info.SocketPath, info.UptimeMs)
			return 0
		}
		fmt.Printf("vaskd: running (pid=%d socket=%s uptime=%dms version=%s vault=%s/%s runnerReady=%v)\n",
			info.PID, info.SocketPath, info.UptimeMs, initRes.DaemonVersion,
			initRes.VaultMode, lockedLabel(!initRes.VaultUnlocked), initRes.RunnerReady)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown daemon subcommand %q (expected start|stop|status)\n", sub)
		return 2
	}
}

func runAuthCmd(opts commonOpts, args []string) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: vask auth <set|status|lock|unlock> [flags]")
		if len(args) > 0 && isHelpArg(args[0]) {
			return 0
		}
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("vask auth "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)

	var (
		withPassphrase bool
		asJSON         bool
	)
	if sub == "lock" {
		fs.BoolVar(&withPassphrase, "passphrase", false, "Convert vault to Argon2id passphrase mode (prompts securely)")
	}
	if sub == "status" {
		fs.BoolVar(&asJSON, "json", false, "Output raw JSON")
	}

	reordered, err := reorderFlagsBeforePositional(args[1:], map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

	switch sub {
	case "set":
		if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask auth set <provider>  (secret is read from hidden TTY prompt or stdin, never CLI flags)")
			return 2
		}
	case "status", "lock", "unlock":
		if rejectExtraArgs(fs) {
			return 2
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown auth command %q; see vask auth --help\n", sub)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	switch sub {
	case "set":
		key := canonicalSecretKey(fs.Arg(0))
		secret, err := readSecretSecure(fmt.Sprintf("Enter secret for %s: ", key))
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to read secret: %v\n", err)
			return 1
		}
		if strings.TrimSpace(secret) == "" {
			fmt.Fprintln(os.Stderr, "secret must not be empty or whitespace-only")
			return 1
		}
		if _, err := c.AuthSet(ctx, key, secret); err != nil {
			fmt.Fprintf(os.Stderr, "auth.set failed: %v\n", err)
			return 1
		}
		fmt.Printf("Stored %s in vault.\n", key)
		return 0

	case "status":
		st, err := c.AuthStatus(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "auth.status failed: %v\n", err)
			return 1
		}
		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(st)
			return 0
		}
		providers := "(none)"
		if len(st.ConfiguredProviders) > 0 {
			providers = strings.Join(st.ConfiguredProviders, ", ")
		}
		fmt.Printf("Vault: %s (mode=%s)\nConfigured keys: %s\n",
			lockedLabel(st.Locked), st.Mode, providers)
		return 0

	case "lock":
		passphrase := ""
		if withPassphrase {
			p1, err := readSecretSecure("Enter new vault passphrase: ")
			if err != nil {
				fmt.Fprintf(os.Stderr, "failed to read passphrase: %v\n", err)
				return 1
			}
			if p1 == "" {
				fmt.Fprintln(os.Stderr, "passphrase must not be empty")
				return 1
			}
			if term.IsTerminal(int(os.Stdin.Fd())) {
				p2, err := readSecretSecure("Confirm vault passphrase: ")
				if err != nil {
					fmt.Fprintf(os.Stderr, "failed to read confirmation: %v\n", err)
					return 1
				}
				if p1 != p2 {
					fmt.Fprintln(os.Stderr, "passphrases do not match")
					return 1
				}
			}
			passphrase = p1
		}
		res, err := c.AuthLock(ctx, passphrase)
		if err != nil {
			fmt.Fprintf(os.Stderr, "auth.lock failed: %v\n", err)
			return 1
		}
		fmt.Printf("Vault %s (mode=%s).\n", lockedLabel(res.Locked), res.Mode)
		return 0

	case "unlock":
		passphrase, err := readSecretSecure("Enter vault passphrase: ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to read passphrase: %v\n", err)
			return 1
		}
		if passphrase == "" {
			fmt.Fprintln(os.Stderr, "passphrase must not be empty")
			return 1
		}
		if _, err := c.AuthUnlock(ctx, passphrase); err != nil {
			fmt.Fprintf(os.Stderr, "auth.unlock failed: %v\n", err)
			return 1
		}
		fmt.Println(theme.Fg(theme.UseColor(os.Stdout), theme.Success, "Vault unlocked."))
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown auth subcommand %q (expected set|status|lock|unlock)\n", sub)
		return 2
	}
}

func canonicalSecretKey(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai", "openai_compat", "openai-compat":
		return "OPENAI_API_KEY"
	case "anthropic", "claude":
		return "ANTHROPIC_API_KEY"
	case "gemini", "google":
		return "GEMINI_API_KEY"
	case "groq":
		return "GROQ_API_KEY"
	case "openrouter":
		return "OPENROUTER_API_KEY"
	case "deepseek":
		return "DEEPSEEK_API_KEY"
	case "mistral":
		return "MISTRAL_API_KEY"
	case "together", "togetherai", "together-ai":
		return "TOGETHER_API_KEY"
	case "fireworks", "fireworksai", "fireworks-ai":
		return "FIREWORKS_API_KEY"
	default:
		return strings.TrimSpace(provider)
	}
}

func readSecretSecure(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, prompt)
		raw, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(raw), "\r\n"), nil
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(raw), "\r\n"), nil
}

func lockedLabel(locked bool) string {
	if locked {
		return "locked"
	}
	return "unlocked"
}

// reorderFlagsBeforePositional moves flags that appear after positional args ahead of them
// so Go's stdlib flag.FlagSet accepts both `vask attach ses_1 --after-seq 5` and
// `vask attach --after-seq 5 ses_1`.
func reorderFlagsBeforePositional(args []string, valueFlags map[string]bool) ([]string, error) {
	var flags []string
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] {
				if i+1 >= len(args) {
					return nil, fmt.Errorf("flag %s requires a value", a)
				}
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...), nil
}

func runModelsCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask models", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	workspace := fs.String("workspace", "", "Workspace root to inspect .vask.toml (defaults to cwd)")
	asJSON := fs.Bool("json", false, "Output raw JSON")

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

	ws := strings.TrimSpace(*workspace)
	if ws == "" {
		if cwd, err := os.Getwd(); err == nil {
			ws = cwd
		}
	}
	if ws != "" {
		if abs, err := filepath.Abs(ws); err == nil {
			ws = abs
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	res, err := c.ModelsList(ctx, ipc.ModelsListParams{WorkspaceRoot: ws})
	if err != nil {
		fmt.Fprintf(os.Stderr, "models.list failed: %v\n", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}

	out := terminalWrapWriter{output: os.Stdout, width: terminalColumns(os.Stdout)}
	fmt.Fprintf(out, "%s %s\n", cliHeading("Default:"), theme.Fg(theme.UseColor(os.Stdout), theme.TextPrimary, res.DefaultProfile+"/"+res.DefaultModel))
	if res.OllamaReachable {
		fmt.Fprintf(out, "Ollama (%s): %s (%d model(s))\n", res.OllamaBaseURL, theme.Fg(theme.UseColor(os.Stdout), theme.Success, "reachable"), len(res.OllamaModels))
	} else {
		fmt.Fprintf(out, "Ollama (%s): %s (%s)\n", res.OllamaBaseURL, theme.Fg(theme.UseColor(os.Stdout), theme.Warning, "unreachable"), res.OllamaError)
	}

	if len(res.LocalEngines) > 0 {
		fmt.Fprintln(out, "\n"+cliHeading("Local Inference Engines:"))
		tw := newTerminalTable(os.Stdout)
		fmt.Fprintln(tw, "ENGINE\tENDPOINT\tSTATUS\tMODELS")
		for _, eng := range res.LocalEngines {
			status := "unreachable"
			modelsDesc := "-"
			if eng.Reachable {
				status = "reachable"
				if len(eng.Models) > 0 {
					modelsDesc = strings.Join(eng.Models, ", ")
					if len(modelsDesc) > 60 {
						modelsDesc = fmt.Sprintf("%d model(s): %s...", len(eng.Models), modelsDesc[:57])
					}
				} else {
					modelsDesc = "(loaded, 0 listed)"
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", eng.Name, eng.BaseURL, status, modelsDesc)
		}
		_ = tw.Flush()
	}

	if len(res.OllamaModels) > 0 {
		fmt.Fprintln(out, "\n"+cliHeading("Local Ollama Models:"))
		tw := newTerminalTable(os.Stdout)
		fmt.Fprintln(tw, "MODEL\tSIZE")
		for _, m := range res.OllamaModels {
			sizeStr := "-"
			if m.Size > 0 {
				sizeStr = fmt.Sprintf("%.1f GiB", float64(m.Size)/(1024*1024*1024))
			}
			fmt.Fprintf(tw, "%s\t%s\n", m.Name, sizeStr)
		}
		_ = tw.Flush()
	}

	if len(res.Profiles) > 0 {
		fmt.Fprintln(out, "\n"+cliHeading("Configured Profiles:"))
		tw := newTerminalTable(os.Stdout)
		fmt.Fprintln(tw, "PROFILE\tPROVIDER\tMODEL\tBASE URL\tLOCAL ONLY")
		for _, p := range res.Profiles {
			name := p.Name
			if p.Default {
				name += " *"
			}
			baseURL := p.BaseURL
			if baseURL == "" {
				baseURL = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\n", name, p.Provider, p.Model, baseURL, p.LocalOnly)
		}
		_ = tw.Flush()
	}
	return 0
}

func runDiffCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask diff", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	stat := fs.Bool("stat", false, "Show file and line counts")
	maxBytes := fs.Int("max-bytes", 65536, "Maximum diff bytes to return")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true, "max-bytes": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	pos := fs.Args()
	if len(pos) > 1 {
		fmt.Fprintln(os.Stderr, "usage: vask diff [session-id] [--stat] [--max-bytes N] [--json]")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	sessID := ""
	if len(pos) == 1 {
		sessID = strings.TrimSpace(pos[0])
	} else {
		resolvedID, rerr := resolveLatestSessionIDWithClient(ctx, c, resolveWorkspaceFlag(""))
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "%v (usage: vask diff <session-id> [--stat] [--max-bytes N] [--json])\n", rerr)
			return 1
		}
		sessID = resolvedID
	}

	res, err := c.SessionDiff(ctx, ipc.SessionDiffParams{
		SessionID: sessID,
		MaxBytes:  *maxBytes,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.diff failed: %v\n", err)
		return 1
	}

	if *stat {
		return printDiffStat(res, *asJSON)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}
	if strings.TrimSpace(res.Diff) == "" {
		fmt.Println("No workspace changes recorded for this session.")
		return 0
	}
	fmt.Print(res.Diff)
	if !strings.HasSuffix(res.Diff, "\n") {
		fmt.Println()
	}
	if res.Truncated {
		fmt.Fprintln(os.Stderr, "(diff output truncated)")
	}
	return 0
}

func runRewindCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask rewind", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	file := fs.String("file", "", "Restore only this workspace-relative file")
	turns := fs.Int("turns", 1, "Number of turns to rewind")
	force := fs.Bool("force", false, "Overwrite externally modified files")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true, "turns": true, "file": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	invalid := *turns < 1
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "file" && strings.TrimSpace(*file) == "" {
			invalid = true
		}
	})
	pos := fs.Args()
	if invalid || len(pos) > 1 {
		fmt.Fprintln(os.Stderr, "usage: vask rewind [session-id] [--file <path>] [--turns N] [--force] [--json]")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	sessID := ""
	if len(pos) == 1 {
		sessID = strings.TrimSpace(pos[0])
	} else {
		resolvedID, rerr := resolveLatestSessionIDWithClient(ctx, c, resolveWorkspaceFlag(""))
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "%v (usage: vask rewind <session-id> [--file <path>] [--turns N] [--force] [--json])\n", rerr)
			return 1
		}
		sessID = resolvedID
	}

	res, err := c.SessionRewind(ctx, ipc.SessionRewindParams{File: *file,
		SessionID: sessID,
		Turns:     *turns,
		Force:     *force,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.rewind failed: %v\n", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}

	if *file != "" {
		fmt.Printf("Restored checkpoint for %q\n", *file)
		return 0
	}
	fmt.Printf("Rewound %d turn(s) to seq %d (restored=%d, deleted=%d)\n",
		res.RewoundTurns, res.RewoundToSeq, len(res.RestoredFiles), len(res.DeletedFiles))
	return 0
}

func resolveWorkspaceFlag(workspace string) string {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		if cwd, err := os.Getwd(); err == nil {
			ws = cwd
		}
	}
	if ws != "" {
		if abs, err := filepath.Abs(ws); err == nil {
			ws = abs
		}
	}
	return ws
}

func resolveLatestSessionID(opts commonOpts, wsRoot string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		return "", err
	}
	defer c.Close()
	return resolveLatestSessionIDWithClient(ctx, c, wsRoot)
}

func resolveLatestSessionIDWithClient(ctx context.Context, c *client.Client, wsRoot string) (string, error) {
	list, err := c.SessionList(ctx, ipc.SessionListParams{Limit: 50})
	if err != nil {
		return "", fmt.Errorf("session.list failed: %w", err)
	}
	if len(list.Sessions) == 0 {
		return "", errors.New("no sessions found")
	}
	canonWS := config.CanonicalWorkspaceRoot(wsRoot)
	for _, s := range list.Sessions {
		if canonWS != "" && config.CanonicalWorkspaceRoot(s.WorkspaceRoot) == canonWS {
			return s.SessionID, nil
		}
	}
	return list.Sessions[0].SessionID, nil
}

func runMCPCmd(opts commonOpts, args []string) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: vask mcp <list|reload|test|inspect|trust|untrust> [flags]")
		if len(args) > 0 && isHelpArg(args[0]) {
			return 0
		}
		return 2
	}
	sub := args[0]
	if sub == "inspect" {
		return runMCPInspectCmd(opts, args[1:])
	}
	fs := flag.NewFlagSet("vask mcp "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	workspace := fs.String("workspace", "", "Workspace root to inspect .vask.toml (defaults to cwd)")
	var (
		asJSON     bool
		allowVault bool
	)
	switch sub {
	case "list", "reload", "test":
		fs.BoolVar(&asJSON, "json", false, "Output raw JSON")
	case "trust":
		fs.BoolVar(&allowVault, "allow-vault", false, "Permit this workspace MCP server to resolve vault:<KEY> references")
	}

	reordered, err := reorderFlagsBeforePositional(args[1:], map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"workspace": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

	if (sub == "list" || sub == "reload") && rejectExtraArgs(fs) {
		return 2
	}

	ws := resolveWorkspaceFlag(*workspace)
	cfgDir := opts.resolvedConfigDir()

	switch sub {
	case "trust":
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask mcp trust <server> [--workspace <dir>] [--allow-vault]")
			return 2
		}
		srv, err := config.TrustWorkspaceMCPServer(cfgDir, ws, pos[0], allowVault)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp trust failed: %v\n", err)
			return 1
		}
		fmt.Printf("Trusted workspace MCP server %q (workspace=%s hash=%s allowVault=%v).\n",
			srv.Name, srv.WorkspaceRoot, srv.ConfigHash, srv.AllowVaultRefs)
		// Best-effort reload if daemon is already reachable.
		sock := opts.SocketPath
		if sock == "" {
			sock = client.DefaultSocketPath()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if c, err := client.Dial(ctx, sock); err == nil {
			if _, ierr := c.Initialize(ctx, "vask-cli", appVersion); ierr == nil {
				_, _ = c.MCPReload(ctx, ipc.MCPReloadParams{WorkspaceRoot: ws})
			}
			_ = c.Close()
		}
		cancel()
		return 0

	case "untrust":
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask mcp untrust <server> [--workspace <dir>]")
			return 2
		}
		removed, err := config.UntrustWorkspaceMCPServer(cfgDir, ws, pos[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp untrust failed: %v\n", err)
			return 1
		}
		if !removed {
			fmt.Printf("MCP server %q was not in trust store for %s.\n", pos[0], config.CanonicalWorkspaceRoot(ws))
			return 0
		}
		fmt.Printf("Removed trust for workspace MCP server %q.\n", pos[0])
		sock := opts.SocketPath
		if sock == "" {
			sock = client.DefaultSocketPath()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if c, err := client.Dial(ctx, sock); err == nil {
			if _, ierr := c.Initialize(ctx, "vask-cli", appVersion); ierr == nil {
				_, _ = c.MCPReload(ctx, ipc.MCPReloadParams{WorkspaceRoot: ws})
			}
			_ = c.Close()
		}
		cancel()
		return 0

	case "list":
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, _, err := connectAndInit(ctx, opts, "vask-cli")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		defer c.Close()

		res, err := c.MCPList(ctx, ipc.MCPListParams{WorkspaceRoot: ws})
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp.list failed: %v\n", err)
			return 1
		}
		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		printMCPServersTable(res.Servers, res.Warnings)
		return 0

	case "reload":
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, _, err := connectAndInit(ctx, opts, "vask-cli")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		defer c.Close()

		res, err := c.MCPReload(ctx, ipc.MCPReloadParams{WorkspaceRoot: ws})
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp.reload failed: %v\n", err)
			return 1
		}
		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		fmt.Println(theme.Fg(theme.UseColor(os.Stdout), theme.Success, "MCP servers reloaded."))
		printMCPServersTable(res.Servers, res.Warnings)
		return 0

	case "test":
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask mcp test <server> [--workspace <dir>] [--json]")
			return 2
		}
		target := strings.TrimSpace(pos[0])

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, _, err := connectAndInit(ctx, opts, "vask-cli")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		defer c.Close()

		res, err := c.MCPReload(ctx, ipc.MCPReloadParams{WorkspaceRoot: ws})
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp.reload failed: %v\n", err)
			return 1
		}
		var found *ipc.MCPServerInfo
		for i := range res.Servers {
			if res.Servers[i].Name == target {
				found = &res.Servers[i]
				break
			}
		}
		if found == nil {
			fmt.Fprintf(os.Stderr, "MCP server %q not found in config.\n", target)
			return 1
		}
		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(found)
			if found.Status != "connected" {
				return 1
			}
			return 0
		}
		fmt.Printf("Server: %s (transport=%s source=%s trusted=%v status=%s)\n",
			found.Name, found.Transport, found.Source, found.Trusted, found.Status)
		if found.ProtocolVersion != "" {
			fmt.Printf("Protocol: %s\n", found.ProtocolVersion)
		}
		if found.LastError != "" {
			fmt.Fprintf(os.Stderr, "Error: %s\n", found.LastError)
		}
		if found.Status != "connected" {
			return 1
		}
		if len(found.Tools) == 0 {
			fmt.Println("No tools discovered.")
			return 0
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "TOOL\tTIER\tDESCRIPTION")
		for _, t := range found.Tools {
			desc := strings.ReplaceAll(strings.TrimSpace(t.Description), "\n", " ")
			if len(desc) > 80 {
				desc = desc[:77] + "..."
			}
			fmt.Fprintf(tw, "%s\tT%d\t%s\n", t.Name, t.Tier, desc)
		}
		_ = tw.Flush()
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown mcp subcommand %q (expected list|reload|test|inspect|trust|untrust)\n", sub)
		return 2
	}
}

func printMCPServersTable(servers []ipc.MCPServerInfo, warnings []string) {
	if len(servers) == 0 {
		fmt.Println("No MCP servers configured.")
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "SERVER\tTRANSPORT\tSOURCE\tTRUSTED\tSTATUS\tTOOLS\tNOTE")
		for _, s := range servers {
			note := s.LastError
			if note == "" {
				note = s.UntrustedReason
			}
			if len(note) > 60 {
				note = note[:57] + "..."
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%v\t%s\t%d\t%s\n",
				s.Name, s.Transport, s.Source, s.Trusted, s.Status, len(s.Tools), note)
		}
		_ = tw.Flush()
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "%s %s\n", theme.Bold(theme.UseColor(os.Stderr), theme.Warning, "warning:"), w)
	}
}

func runWebCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask web", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	addr := fs.String("addr", "", "Local HTTP/WebSocket address (default from web_addr or 127.0.0.1:8787)")
	asJSON := fs.Bool("json", false, "Output raw JSON")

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

	_, _ = config.BootstrapFirstRun(context.Background(), opts.resolvedConfigDir(), opts.OllamaBaseURL, nil)
	targetAddr := strings.TrimSpace(*addr)
	if targetAddr == "" {
		if cfg, err := config.Load(opts.resolvedConfigDir(), "", config.CLIOverrides{}); err == nil && strings.TrimSpace(cfg.WebAddr) != "" {
			targetAddr = strings.TrimSpace(cfg.WebAddr)
		}
	}
	if targetAddr == "" {
		targetAddr = "127.0.0.1:8787"
	}

	launchOpts := opts.launchOptions()
	launchOpts.WebAddr = targetAddr

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c, err := client.EnsureDaemonRunning(ctx, launchOpts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	if _, err := c.Initialize(ctx, "vask-cli", appVersion); err != nil {
		fmt.Fprintf(os.Stderr, "initialize failed: %v\n", err)
		return 1
	}

	res, err := c.WebEnsure(ctx, ipc.WebEnsureParams{
		Addr:           targetAddr,
		IssueLoginCode: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "web.ensure failed: %v\n", err)
		return 1
	}

	loginURL := res.URL
	if res.LoginCode != "" {
		loginURL = strings.TrimRight(res.URL, "/") + "/?login_code=" + res.LoginCode
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"enabled":   res.Enabled,
			"addr":      res.Addr,
			"url":       res.URL,
			"loginUrl":  loginURL,
			"tokenPath": res.TokenPath,
		})
		return 0
	}

	fmt.Printf("Web UI URL:     %s\n", res.URL)
	fmt.Printf("One-time login: %s\n", loginURL)
	fmt.Printf("Token file:     %s (mode 0600)\n", res.TokenPath)
	return 0
}

func runACPCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask acp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	provider := fs.String("provider", "", "Default provider or profile")
	model := fs.String("model", "", "Default model override")
	approval := fs.String("approval", "ask", "Default approval policy: ask|auto")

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

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}

	if _, err := config.BootstrapFirstRun(context.Background(), opts.resolvedConfigDir(), opts.OllamaBaseURL, nil); err != nil {
		fmt.Fprintf(os.Stderr, "first-run setup failed: %v\n", err)
		return 1
	}

	effProvider := *provider
	effModel := *model
	effApproval := *approval
	wsCfg, cfgErr := opts.loadConfig(cwd, *provider, opts.setFlags["provider"], *model, opts.setFlags["model"], *approval, opts.setFlags["approval"])
	if cfgErr != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", cfgErr)
		return 2
	}
	if !opts.setFlags["provider"] {
		effProvider = wsCfg.Provider
	}
	if !opts.setFlags["approval"] {
		effApproval = wsCfg.ApprovalMode
	}
	profile, resolvedModel := resolveProviderAndModel(effProvider, effModel)
	approvalPolicy, ok := normalizeCLIApproval(effApproval)
	if !ok {
		fmt.Fprintf(os.Stderr, "invalid --approval %q (expected ask or auto)\n", effApproval)
		return 2
	}

	srv, err := acp.NewServer(os.Stdin, os.Stdout, acp.Config{
		Connect: func(ctx context.Context) (acp.DaemonClient, error) {
			return client.EnsureDaemonRunning(ctx, opts.launchOptions())
		},
		DefaultCwd:   cwd,
		AgentVersion: appVersion,
		Provider:     profile,
		Model:        resolvedModel,
		ApprovalMode: approvalPolicy,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "acp init error: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := srv.Serve(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "acp server error: %v\n", err)
		return 1
	}
	return 0
}

func runAgentsCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask agents", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	sessionID := fs.String("session", "", "Filter subagents by parent session ID")
	limit := fs.Int("limit", 50, "Maximum number of subagents to display")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if rejectExtraArgs(fs) {
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	res, err := c.SubagentList(ctx, ipc.SubagentListParams{
		SessionID: strings.TrimSpace(*sessionID),
		Limit:     *limit,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "subagent.list failed: %v\n", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}

	if len(res.Subagents) == 0 {
		fmt.Println("No subagents found.")
		return 0
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tPARENT\tCHILD\tROLE\tSTATUS\tSEQ\tGOAL")
	for _, sa := range res.Subagents {
		goal := strings.ReplaceAll(strings.TrimSpace(sa.Goal), "\n", " ")
		if len(goal) > 60 {
			goal = goal[:57] + "..."
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			sa.ID, sa.ParentSessionID, sa.ChildSessionID, sa.Role, sa.Status, sa.LastSeq, goal)
	}
	_ = tw.Flush()
	return 0
}

func runScheduleCmd(opts commonOpts, args []string) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: vask schedule <add|list|enable|disable|delete|run> [flags]")
		if len(args) > 0 && isHelpArg(args[0]) {
			return 0
		}
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("vask schedule "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	asJSON := fs.Bool("json", false, "Output raw JSON")

	var (
		name      *string
		cronExpr  *string
		workspace *string
		prompt    *string
		profile   *string
		model     *string
		approval  *string
	)
	if sub == "add" {
		name = fs.String("name", "", "Schedule name")
		cronExpr = fs.String("cron", "", "Cron expression (min hour dom mon dow) or @every <dur>/@hourly/@daily")
		workspace = fs.String("workspace", "", "Workspace directory path (defaults to cwd)")
		prompt = fs.String("prompt", "", "Prompt to submit on trigger")
		profile = fs.String("profile", "", "Provider profile")
		model = fs.String("model", "", "Model override")
		approval = fs.String("approval", "ask", "Approval mode (ask|auto)")
	}

	reordered, err := reorderFlagsBeforePositional(args[1:], map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"name": true, "cron": true, "workspace": true, "prompt": true,
		"profile": true, "model": true, "approval": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	switch sub {
	case "add":
		if rejectExtraArgs(fs) {
			return 2
		}
		if strings.TrimSpace(*name) == "" || strings.TrimSpace(*cronExpr) == "" || strings.TrimSpace(*prompt) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask schedule add --name <name> --cron \"<expr>\" --workspace <dir> --prompt \"<prompt>\" [--approval ask|auto]")
			return 2
		}
	case "list":
		if rejectExtraArgs(fs) {
			return 2
		}
	case "enable", "disable", "delete", "run":
		if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
			fmt.Fprintf(os.Stderr, "usage: vask schedule %s <schedule-id> [--json]\n", sub)
			return 2
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown schedule command %q; see vask schedule --help\n", sub)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	switch sub {
	case "add":
		ws := resolveWorkspaceFlag(*workspace)
		res, err := c.ScheduleCreate(ctx, ipc.ScheduleCreateParams{
			Name:          strings.TrimSpace(*name),
			WorkspaceRoot: ws,
			CronExpr:      strings.TrimSpace(*cronExpr),
			Prompt:        *prompt,
			Profile:       strings.TrimSpace(*profile),
			Model:         strings.TrimSpace(*model),
			ApprovalMode:  strings.TrimSpace(*approval),
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "schedule.create failed: %v\n", err)
			return 1
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		nextAt := time.UnixMilli(res.Schedule.NextRunAt).Local().Format("2006-01-02 15:04:05")
		fmt.Printf("Created schedule %s (%s, cron=%q, approval=%s, next=%s)\n",
			res.Schedule.ID, res.Schedule.Name, res.Schedule.CronExpr, res.Schedule.ApprovalMode, nextAt)
		return 0

	case "list":
		res, err := c.ScheduleList(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "schedule.list failed: %v\n", err)
			return 1
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		if len(res.Schedules) == 0 {
			fmt.Println("No schedules configured.")
			return 0
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tCRON\tENABLED\tAPPROVAL\tLAST STATUS\tNEXT RUN\tWORKSPACE")
		for _, s := range res.Schedules {
			lastSt := "-"
			if s.LastStatus != nil && *s.LastStatus != "" {
				lastSt = *s.LastStatus
			}
			nextAt := time.UnixMilli(s.NextRunAt).Local().Format("2006-01-02 15:04:05")
			fmt.Fprintf(tw, "%s\t%s\t%s\t%v\t%s\t%s\t%s\t%s\n",
				s.ID, s.Name, s.CronExpr, s.Enabled, s.ApprovalMode, lastSt, nextAt, s.WorkspaceRoot)
		}
		_ = tw.Flush()
		return 0

	case "enable", "disable":
		enabled := sub == "enable"
		res, err := c.ScheduleToggle(ctx, ipc.ScheduleToggleParams{
			ID:      strings.TrimSpace(fs.Arg(0)),
			Enabled: enabled,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "schedule.toggle failed: %v\n", err)
			return 1
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		fmt.Printf("Schedule %s (%s) enabled=%v\n", res.Schedule.ID, res.Schedule.Name, res.Schedule.Enabled)
		return 0

	case "delete":
		res, err := c.ScheduleDelete(ctx, strings.TrimSpace(fs.Arg(0)))
		if err != nil {
			fmt.Fprintf(os.Stderr, "schedule.delete failed: %v\n", err)
			return 1
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		fmt.Printf("Deleted schedule %s.\n", res.ID)
		return 0

	case "run":
		res, err := c.ScheduleRunNow(ctx, strings.TrimSpace(fs.Arg(0)))
		if err != nil {
			fmt.Fprintf(os.Stderr, "schedule.run_now failed: %v\n", err)
			return 1
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		fmt.Printf("Triggered schedule %s -> session %s (turn %s)\n", res.ScheduleID, res.SessionID, res.TurnID)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown schedule subcommand %q (expected add|list|enable|disable|delete|run)\n", sub)
		return 2
	}
}

type winBridgeStatusInfo struct {
	WSLDetected      bool     `json:"wslDetected"`
	WSLDistro        string   `json:"wslDistro,omitempty"`
	WSLInterop       bool     `json:"wslInterop"`
	SourceBinary     string   `json:"sourceBinary,omitempty"`
	SourceFound      bool     `json:"sourceFound"`
	TargetDirWSL     string   `json:"targetDirWsl,omitempty"`
	TargetDirWin     string   `json:"targetDirWin,omitempty"`
	InstalledBinary  string   `json:"installedBinary,omitempty"`
	Installed        bool     `json:"installed"`
	InstalledBytes   int64    `json:"installedBytes,omitempty"`
	ConfigPath       string   `json:"configPath"`
	ConfigError      string   `json:"configError,omitempty"`
	MCPRegistered    bool     `json:"mcpRegistered"`
	MCPEnabled       bool     `json:"mcpEnabled"`
	MCPCommand       string   `json:"mcpCommand,omitempty"`
	MCPArgs          []string `json:"mcpArgs,omitempty"`
	DaemonStatus     string   `json:"daemonStatus,omitempty"`
	DaemonToolsCount int      `json:"daemonToolsCount,omitempty"`
	BuildHint        string   `json:"buildHint,omitempty"`
}

const winBridgeBuildInstructions = `vask-win-bridge.exe not found.
Cross-compile on Linux/WSL2 using either:
  rustup target add x86_64-pc-windows-gnu && sudo apt-get install -y mingw-w64 && make build-win-bridge
or using cargo-xwin:
  cargo install cargo-xwin && rustup target add x86_64-pc-windows-msvc && make build-win-bridge
or build natively on Windows:
  cargo build --release --manifest-path runner/Cargo.toml --bin vask-win-bridge`

func runWinBridgeCmd(opts commonOpts, args []string) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: vask win-bridge <status|install> [flags]")
		if len(args) > 0 && isHelpArg(args[0]) {
			return 0
		}
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("vask win-bridge "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)

	source := fs.String("source", "", "Path to compiled vask-win-bridge.exe")
	targetDir := fs.String("target-dir", "", "Override Windows target directory (default %LOCALAPPDATA%\\vask via /mnt/c/...)")
	allowProcs := fs.String("allow-processes", "", "Comma-separated Windows process allowlist passed to vask-win-bridge.exe")
	force := fs.Bool("force", false, "Allow staging even when WSL2 is not detected")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	reordered, err := reorderFlagsBeforePositional(args[1:], map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"source": true, "target-dir": true, "allow-processes": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if rejectExtraArgs(fs) {
		return 2
	}

	cfgDir := opts.resolvedConfigDir()
	switch sub {
	case "status":
		st := collectWinBridgeStatus(opts, cfgDir, *source, *targetDir)
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(st)
			return 0
		}
		fmt.Printf("WSL2 detected:    %v", st.WSLDetected)
		if st.WSLDistro != "" {
			fmt.Printf(" (distro=%s, interop=%v)", st.WSLDistro, st.WSLInterop)
		} else {
			fmt.Printf(" (interop=%v)", st.WSLInterop)
		}
		fmt.Println()
		if st.SourceFound {
			fmt.Printf("Source binary:    %s\n", st.SourceBinary)
		} else {
			fmt.Println("Source binary:    not found")
		}
		if st.TargetDirWSL != "" {
			fmt.Printf("Windows profile:  %s (%s)\n", st.TargetDirWin, st.TargetDirWSL)
		}
		if st.Installed {
			fmt.Printf("Installed binary: %s (%d bytes)\n", st.InstalledBinary, st.InstalledBytes)
		} else {
			fmt.Println("Installed binary: not installed")
		}
		fmt.Printf("Config file:      %s\n", st.ConfigPath)
		if st.ConfigError != "" {
			fmt.Printf("Config error:     %s\n", st.ConfigError)
		}
		if st.MCPRegistered {
			fmt.Printf("MCP win_bridge:   registered (enabled=%v command=%s args=%v)\n",
				st.MCPEnabled, st.MCPCommand, st.MCPArgs)
		} else {
			fmt.Println("MCP win_bridge:   not registered")
		}
		if st.DaemonStatus != "" {
			fmt.Printf("Daemon MCP state: %s (tools=%d)\n", st.DaemonStatus, st.DaemonToolsCount)
		}
		if !st.SourceFound && !st.Installed {
			fmt.Fprintf(os.Stderr, "\n%s\n", winBridgeBuildInstructions)
		}
		return 0

	case "install":
		isWSL, _, _ := detectWSL2()
		if !isWSL && !*force {
			fmt.Fprintln(os.Stderr, "error: WSL2 environment not detected (/proc/sys/fs/binfmt_misc/WSLInterop or WSL_DISTRO_NAME missing); pass --force to stage anyway")
			return 1
		}

		srcPath, ok := findWinBridgeSourceBinary(*source)
		if !ok {
			fmt.Fprintln(os.Stderr, winBridgeBuildInstructions)
			return 1
		}

		wslDir, winDir, err := resolveWinBridgeTargetDir(*targetDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error resolving Windows %%LOCALAPPDATA%%\\vask directory: %v\n", err)
			return 1
		}
		if err := os.MkdirAll(wslDir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "error creating target directory %s: %v\n", wslDir, err)
			return 1
		}

		destPath := filepath.Join(wslDir, "vask-win-bridge.exe")
		copiedBytes, err := copyExecutableFile(srcPath, destPath)
		if err != nil {
			if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.ETXTBSY) {
				fmt.Fprintf(os.Stderr, "error installing %s -> %s: %v (if vaskd currently has vask-win-bridge.exe running, stop vaskd with `vask daemon stop` and retry)\n", srcPath, destPath, err)
			} else {
				fmt.Fprintf(os.Stderr, "error installing %s -> %s: %v\n", srcPath, destPath, err)
			}
			return 1
		}

		var mcpArgs []string
		if strings.TrimSpace(*allowProcs) != "" {
			mcpArgs = []string{"--allow-processes", strings.TrimSpace(*allowProcs)}
		}
		tomlPath, err := config.UpsertUserMCPServer(cfgDir, config.MCPServerConfig{
			Name:      "win_bridge",
			Transport: config.MCPTransportStdio,
			Enabled:   true,
			TimeoutMs: config.DefaultMCPTimeoutMs,
			Command:   destPath,
			Args:      mcpArgs,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "error updating %s: %v\n", filepath.Join(cfgDir, "vask.toml"), err)
			return 1
		}

		// Best-effort reload if vaskd is already running.
		sock := opts.SocketPath
		if sock == "" {
			sock = client.DefaultSocketPath()
		}
		reloaded := false
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if c, derr := client.Dial(ctx, sock); derr == nil {
			if _, ierr := c.Initialize(ctx, "vask-cli", appVersion); ierr == nil {
				if ws, werr := os.Getwd(); werr == nil {
					if _, rerr := c.MCPReload(ctx, ipc.MCPReloadParams{WorkspaceRoot: ws}); rerr == nil {
						reloaded = true
					}
				}
			}
			_ = c.Close()
		}
		cancel()

		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{
				"installed":       true,
				"sourceBinary":    srcPath,
				"installedBinary": destPath,
				"windowsPath":     strings.TrimRight(winDir, `\/`) + `\vask-win-bridge.exe`,
				"bytes":           copiedBytes,
				"configPath":      tomlPath,
				"mcpServer":       "win_bridge",
				"args":            mcpArgs,
				"daemonReloaded":  reloaded,
			})
			return 0
		}

		fmt.Printf("Installed vask-win-bridge.exe (%d bytes):\n", copiedBytes)
		fmt.Printf("  Source:  %s\n", srcPath)
		fmt.Printf("  Target:  %s (%s\\vask-win-bridge.exe)\n", destPath, winDir)
		fmt.Printf("  Config:  %s ([mcp.servers.win_bridge])\n", tomlPath)
		if reloaded {
			fmt.Println("  Daemon:  reloaded active vaskd MCP servers")
		} else {
			fmt.Println("  Daemon:  vaskd will connect automatically on next start or `vask mcp reload`")
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown win-bridge subcommand %q (expected status|install)\n", sub)
		return 2
	}
}

func collectWinBridgeStatus(opts commonOpts, cfgDir, explicitSource, explicitTargetDir string) winBridgeStatusInfo {
	isWSL, distro, interop := detectWSL2()
	src, srcFound := findWinBridgeSourceBinary(explicitSource)
	wslDir, winDir, _ := resolveWinBridgeTargetDir(explicitTargetDir)

	st := winBridgeStatusInfo{
		WSLDetected:  isWSL,
		WSLDistro:    distro,
		WSLInterop:   interop,
		SourceBinary: src,
		SourceFound:  srcFound,
		TargetDirWSL: wslDir,
		TargetDirWin: winDir,
		ConfigPath:   filepath.Join(cfgDir, "vask.toml"),
	}
	if !srcFound {
		st.BuildHint = winBridgeBuildInstructions
	}
	if wslDir != "" {
		cand := filepath.Join(wslDir, "vask-win-bridge.exe")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			st.Installed = true
			st.InstalledBinary = cand
			st.InstalledBytes = info.Size()
		}
	}
	if cfg, err := config.Load(cfgDir, "", config.CLIOverrides{}); err == nil {
		if srv, ok := cfg.MCPServers["win_bridge"]; ok {
			st.MCPRegistered = true
			st.MCPEnabled = srv.Enabled
			st.MCPCommand = srv.Command
			st.MCPArgs = srv.Args
		}
	} else {
		st.ConfigError = err.Error()
	}

	sock := opts.SocketPath
	if sock == "" {
		sock = client.DefaultSocketPath()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := client.Dial(ctx, sock); err == nil {
		defer c.Close()
		if _, ierr := c.Initialize(ctx, "vask-cli", appVersion); ierr == nil {
			if list, lerr := c.MCPList(ctx, ipc.MCPListParams{}); lerr == nil {
				for _, s := range list.Servers {
					if s.Name == "win_bridge" {
						st.DaemonStatus = s.Status
						st.DaemonToolsCount = len(s.Tools)
						break
					}
				}
			}
		}
	}
	return st
}

func detectWSL2() (isWSL bool, distro string, interop bool) {
	distro = strings.TrimSpace(os.Getenv("WSL_DISTRO_NAME"))
	for _, p := range []string{
		"/proc/sys/fs/binfmt_misc/WSLInterop",
		"/proc/sys/fs/binfmt_misc/WSLInterop-late",
	} {
		if _, err := os.Stat(p); err == nil {
			interop = true
			break
		}
	}
	hasEnvInterop := strings.TrimSpace(os.Getenv("WSL_INTEROP")) != ""
	if hasEnvInterop {
		interop = true
	}
	isWSL = distro != "" || interop
	return isWSL, distro, interop
}

func findWinBridgeSourceBinary(explicit string) (string, bool) {
	if strings.TrimSpace(explicit) != "" {
		abs, err := filepath.Abs(strings.TrimSpace(explicit))
		if err != nil {
			abs = strings.TrimSpace(explicit)
		}
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			return abs, true
		}
		return "", false
	}

	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "vask-win-bridge.exe"))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(cwd, "bin", "vask-win-bridge.exe"),
			filepath.Join(cwd, "runner", "target", "x86_64-pc-windows-gnu", "release", "vask-win-bridge.exe"),
			filepath.Join(cwd, "runner", "target", "x86_64-pc-windows-msvc", "release", "vask-win-bridge.exe"),
			filepath.Join(cwd, "runner", "target", "x86_64-pc-windows-gnu", "debug", "vask-win-bridge.exe"),
			filepath.Join(cwd, "runner", "target", "x86_64-pc-windows-msvc", "debug", "vask-win-bridge.exe"),
			filepath.Join(cwd, "runner", "target", "debug", "vask-win-bridge.exe"),
		)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local", "bin", "vask-win-bridge.exe"),
			filepath.Join(home, ".local", "share", "vask", "vask-win-bridge.exe"),
		)
	}
	for _, cand := range candidates {
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand, true
		}
	}
	if p, err := exec.LookPath("vask-win-bridge.exe"); err == nil {
		return p, true
	}
	return "", false
}

func resolveWinBridgeTargetDir(explicitTargetDir string) (wslDir, winDir string, err error) {
	if strings.TrimSpace(explicitTargetDir) != "" {
		abs, aerr := filepath.Abs(strings.TrimSpace(explicitTargetDir))
		if aerr != nil {
			abs = strings.TrimSpace(explicitTargetDir)
		}
		return abs, wslPathToWindows(abs), nil
	}

	// Prefer querying %LOCALAPPDATA% directly via Windows cmd.exe when WSL interop is active.
	if _, _, interop := detectWSL2(); interop {
		if _, lerr := exec.LookPath("cmd.exe"); lerr == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			cmd := exec.CommandContext(ctx, "cmd.exe", "/C", "echo", "%LOCALAPPDATA%")
			var stdout bytes.Buffer
			cmd.Stdout = &stdout
			runErr := cmd.Run()
			cancel()
			if runErr == nil {
				raw := strings.TrimSpace(stdout.String())
				if raw != "" && raw != "%LOCALAPPDATA%" {
					winTarget := strings.TrimRight(raw, `\/`) + `\vask`
					if wsl := winPathToWSL(winTarget); wsl != "" {
						return wsl, winTarget, nil
					}
				}
			}
		}
	}

	// Fallback: inspect /mnt/c/Users/<user>/AppData/Local.
	const usersRoot = "/mnt/c/Users"
	entries, rerr := os.ReadDir(usersRoot)
	if rerr != nil {
		return "", "", fmt.Errorf("cannot access %s and cmd.exe %%LOCALAPPDATA%% lookup unavailable: %w", usersRoot, rerr)
	}
	curUser := strings.TrimSpace(os.Getenv("USER"))
	var candidates []string
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		switch strings.ToLower(name) {
		case "public", "default", "default user", "all users":
			continue
		}
		localApp := filepath.Join(usersRoot, name, "AppData", "Local")
		if info, serr := os.Stat(localApp); serr == nil && info.IsDir() {
			if curUser != "" && strings.EqualFold(name, curUser) {
				return filepath.Join(localApp, "vask"), fmt.Sprintf(`C:\Users\%s\AppData\Local\vask`, name), nil
			}
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 1 {
		name := candidates[0]
		return filepath.Join(usersRoot, name, "AppData", "Local", "vask"), fmt.Sprintf(`C:\Users\%s\AppData\Local\vask`, name), nil
	}
	return "", "", errors.New("unable to determine Windows user profile under /mnt/c/Users; pass --target-dir explicitly")
}

func winPathToWSL(winPath string) string {
	trimmed := strings.TrimSpace(winPath)
	if len(trimmed) < 3 || trimmed[1] != ':' || (trimmed[2] != '\\' && trimmed[2] != '/') {
		return ""
	}
	drive := strings.ToLower(string(trimmed[0]))
	if drive < "a" || drive > "z" {
		return ""
	}
	rest := strings.ReplaceAll(trimmed[3:], `\`, "/")
	rest = strings.TrimLeft(rest, "/")
	return filepath.ToSlash(filepath.Join("/mnt", drive, rest))
}

func wslPathToWindows(wslPath string) string {
	slash := strings.TrimRight(filepath.ToSlash(wslPath), "/")
	if strings.HasPrefix(slash, "/mnt/") && len(slash) >= 6 {
		drive := strings.ToUpper(string(slash[5]))
		if drive >= "A" && drive <= "Z" {
			if len(slash) == 6 {
				return drive + `:\`
			}
			if slash[6] == '/' {
				return drive + `:\` + strings.ReplaceAll(slash[7:], "/", `\`)
			}
		}
	}
	return wslPath
}

func copyExecutableFile(srcPath, destPath string) (int64, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer in.Close()

	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, ".vask-win-bridge-*.tmp")
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	n, err := io.Copy(tmp, in)
	if err != nil {
		_ = tmp.Close()
		return 0, err
	}
	_ = tmp.Chmod(0o755)
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return 0, err
	}
	cleanup = false
	return n, nil
}
