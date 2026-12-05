package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/vask-ai/vask/internal/client"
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
		"openai-base-url": true, "gemini-base-url": true, "after-seq": true, "approval": true,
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
		fmt.Fprintln(os.Stderr, "usage: vask attach <session-id> [--after-seq N]")
		return 2
	}

	return runInteractiveTUI(opts, interactiveConfig{
		SessionID: pos[0],
		AfterSeq:  *afterSeq,
		Approval:  *approval,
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
		"openai-base-url": true, "gemini-base-url": true,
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
		if secret == "" {
			fmt.Fprintln(os.Stderr, "secret must not be empty")
			return 1
		}
		if _, err := c.AuthSet(ctx, key, secret); err != nil {
			fmt.Fprintf(os.Stderr, "auth.set failed: %v\n", err)
			return 1
		}
		fmt.Printf("Stored secret for %s in encrypted vault.\n", key)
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
