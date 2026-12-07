package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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
)

func runSessionsCmd(opts commonOpts, args []string) int {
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

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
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

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"after-seq": true, "approval": true,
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
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(os.Stderr, "usage: vask attach <session-id> [--after-seq N]")
		return 2
	}

	return runInteractiveTUI(opts, interactiveConfig{
		SessionID:   pos[0],
		AfterSeq:    *afterSeq,
		Approval:    *approval,
		HasApproval: opts.setFlags["approval"],
	})
}

func runDaemonCmd(opts commonOpts, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: vask daemon <start|stop|status> [flags]")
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
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: vask auth <set|status|lock|unlock> [flags]")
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
		pos := fs.Args()
		if len(pos) != 1 {
			fmt.Fprintln(os.Stderr, "usage: vask auth set <provider>  (secret is read from hidden TTY prompt or stdin, never CLI flags)")
			return 2
		}
		key := canonicalSecretKey(pos[0])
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
		fmt.Println("Vault unlocked.")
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
	case "gemini", "google":
		return "GEMINI_API_KEY"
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

	fmt.Printf("Default: %s/%s\n", res.DefaultProfile, res.DefaultModel)
	if res.OllamaReachable {
		fmt.Printf("Ollama (%s): reachable (%d model(s))\n", res.OllamaBaseURL, len(res.OllamaModels))
	} else {
		fmt.Printf("Ollama (%s): unreachable (%s)\n", res.OllamaBaseURL, res.OllamaError)
	}

	if len(res.OllamaModels) > 0 {
		fmt.Println("\nLocal Ollama Models:")
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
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
		fmt.Println("\nConfigured Profiles:")
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "PROFILE\tPROVIDER\tMODEL\tLOCAL ONLY")
		for _, p := range res.Profiles {
			name := p.Name
			if p.Default {
				name += " *"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%v\n", name, p.Provider, p.Model, p.LocalOnly)
		}
		_ = tw.Flush()
	}
	return 0
}

func runDiffCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask diff", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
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
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(os.Stderr, "usage: vask diff <session-id> [--max-bytes N] [--json]")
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

	res, err := c.SessionDiff(ctx, ipc.SessionDiffParams{
		SessionID: pos[0],
		MaxBytes:  *maxBytes,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.diff failed: %v\n", err)
		return 1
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
	turns := fs.Int("turns", 1, "Number of turns to rewind")
	force := fs.Bool("force", false, "Overwrite externally modified files")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true, "turns": true,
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
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(os.Stderr, "usage: vask rewind <session-id> [--turns N] [--force] [--json]")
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

	res, err := c.SessionRewind(ctx, ipc.SessionRewindParams{
		SessionID: pos[0],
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

func runMCPCmd(opts commonOpts, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: vask mcp <list|reload|test|trust|untrust> [flags]")
		return 2
	}
	sub := args[0]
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
		fmt.Println("MCP servers reloaded.")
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
		fmt.Fprintf(os.Stderr, "unknown mcp subcommand %q (expected list|reload|test|trust|untrust)\n", sub)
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
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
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
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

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

	effProvider := *provider
	effModel := *model
	effApproval := *approval
	if wsCfg, cfgErr := opts.loadConfig(cwd, *provider, opts.setFlags["provider"], *model, opts.setFlags["model"], *approval, opts.setFlags["approval"]); cfgErr == nil {
		if !opts.setFlags["provider"] {
			effProvider = wsCfg.Provider
		}
		if !opts.setFlags["approval"] {
			effApproval = wsCfg.ApprovalMode
		}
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
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: vask schedule <add|list|enable|disable|delete|run> [flags]")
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
		if strings.TrimSpace(*name) == "" || strings.TrimSpace(*cronExpr) == "" || strings.TrimSpace(*prompt) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask schedule add --name <name> --cron \"<expr>\" --workspace <dir> --prompt \"<prompt>\" [--approval ask|auto]")
			return 2
		}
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
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintf(os.Stderr, "usage: vask schedule %s <schedule-id> [--json]\n", sub)
			return 2
		}
		enabled := sub == "enable"
		res, err := c.ScheduleToggle(ctx, ipc.ScheduleToggleParams{
			ID:      strings.TrimSpace(pos[0]),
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
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask schedule delete <schedule-id> [--json]")
			return 2
		}
		res, err := c.ScheduleDelete(ctx, strings.TrimSpace(pos[0]))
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
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask schedule run <schedule-id> [--json]")
			return 2
		}
		res, err := c.ScheduleRunNow(ctx, strings.TrimSpace(pos[0]))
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
