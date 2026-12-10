package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
)

const maxHeadlessStdinBytes = 256 * 1024

type headlessConfig struct {
	Prompt       string
	StdinData    string
	StdinLoaded  bool
	OutputFormat string
	SessionID    string
	Provider     string
	HasProvider  bool
	Model        string
	HasModel     bool
	Mode         string
	HasMode      bool
	CommandMode  string
	Approval     string
	HasApproval  bool
	WithMCP      bool
	ToolScope    string
	HasToolScope bool
	Title        string
	Quiet        bool
}

type headlessJSONSummary struct {
	SessionID string                   `json:"sessionId"`
	TurnID    string                   `json:"turnId"`
	Status    string                   `json:"status"`
	FinalText string                   `json:"finalText"`
	Usage     []map[string]any         `json:"usage,omitempty"`
	Events    []ipc.EventEmittedParams `json:"events"`
	Error     *headlessJSONError       `json:"error,omitempty"`
}

type headlessJSONError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func readBoundedStdinUTF8(r io.Reader, maxBytes int) (text string, truncated bool, err error) {
	if r == nil || maxBytes <= 0 {
		return "", false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if err != nil {
		return "", false, err
	}
	if len(raw) > maxBytes {
		truncated = true
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(raw[cut]) {
			cut--
		}
		raw = raw[:cut]
	}
	valid := strings.ToValidUTF8(string(raw), "\uFFFD")
	return valid, truncated, nil
}

func combinePromptWithStdin(prompt, stdinText string, truncated bool) string {
	trimmedPrompt := strings.TrimSpace(prompt)
	trimmedStdin := strings.TrimRight(stdinText, "\r\n")
	if trimmedPrompt == "-" {
		trimmedPrompt = ""
	}
	if trimmedStdin == "" {
		return trimmedPrompt
	}
	if trimmedPrompt == "" {
		if truncated {
			return trimmedStdin + "\n\n[stdin truncated at 256 KiB]"
		}
		return trimmedStdin
	}
	header := "<stdin>"
	if truncated {
		header = "<stdin truncated=\"true\">"
	}
	return trimmedPrompt + "\n\n" + header + "\n" + trimmedStdin + "\n</stdin>"
}

func modeForCommand(current, command string, explicit bool) string {
	mode, ok := config.NormalizeMode(command)
	if command == "" || !ok || explicit || (config.IsReadOnlyMode(current) && !config.IsReadOnlyMode(mode)) {
		return current
	}
	return mode
}

func runHeadless(opts commonOpts, cfg headlessConfig) int {
	format := strings.ToLower(strings.TrimSpace(cfg.OutputFormat))
	switch format {
	case "", "text", "json", "ndjson":
		if format == "" {
			format = "text"
		}
	default:
		fmt.Fprintf(os.Stderr, "invalid --output-format %q (expected text, json, or ndjson)\n", cfg.OutputFormat)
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

	wsCfg, err := opts.loadConfig(wsRoot, cfg.Provider, cfg.HasProvider, cfg.Model, cfg.HasModel, cfg.Approval, cfg.HasApproval)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 2
	}
	if cfg.HasMode {
		wsCfg.Mode = cfg.Mode
	}
	mode, ok := config.NormalizeMode(wsCfg.Mode)
	if !ok {
		fmt.Fprintf(os.Stderr, "invalid --mode %q (expected code, plan, architect, or ask)\n", wsCfg.Mode)
		return 2
	}

	isTTY := term.IsTerminal(int(os.Stdin.Fd()))
	effectivePrompt := cfg.Prompt
	if cfg.StdinLoaded {
		effectivePrompt = combinePromptWithStdin(effectivePrompt, cfg.StdinData, false)
	} else if !isTTY {
		stdinText, truncated, serr := readBoundedStdinUTF8(os.Stdin, maxHeadlessStdinBytes)
		if serr != nil {
			fmt.Fprintf(os.Stderr, "failed to read stdin: %v\n", serr)
			return 1
		}
		effectivePrompt = combinePromptWithStdin(effectivePrompt, stdinText, truncated)
	}
	if strings.TrimSpace(effectivePrompt) == "" {
		fmt.Fprintln(os.Stderr, "error: prompt must not be empty")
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	connCtx, connCancel := context.WithTimeout(ctx, 15*time.Second)
	c, _, err := connectAndInit(connCtx, opts, "vask-cli")
	connCancel()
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
	var afterSeq int64
	if sessID == "" {
		mode = modeForCommand(mode, cfg.CommandMode, cfg.HasMode)
		cctx, ccancel := context.WithTimeout(ctx, 10*time.Second)
		created, err := c.SessionCreate(cctx, ipc.SessionCreateParams{
			WorkspaceRoot:   wsRoot,
			ProviderProfile: profile,
			Model:           modelName,
			Mode:            mode,
			ApprovalPolicy:  approvalPolicy,
			Title:           cfg.Title,
		})
		ccancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "session.create failed: %v\n", err)
			return 1
		}
		sessID = created.SessionID
		afterSeq = created.LastSeq
	} else {
		// Probe current lastSeq without subscribing so headless -p only outputs the new turn.
		noSub := false
		pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
		probe, err := c.SessionAttach(pctx, ipc.SessionAttachParams{
			SessionID: sessID,
			AfterSeq:  0,
			Subscribe: &noSub,
		})
		pcancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "session.attach failed: %v\n", err)
			return 1
		}
		afterSeq = probe.LastSeq
		if !cfg.HasMode && probe.Mode != "" {
			mode = probe.Mode
		}
		mode = modeForCommand(mode, cfg.CommandMode, cfg.HasMode)
		if storedApproval, ok := normalizeCLIApproval(probe.ApprovalPolicy); ok && probe.ApprovalPolicy != "" &&
			cfg.HasApproval && storedApproval != approvalPolicy {
			fmt.Fprintf(os.Stderr, "session uses approval policy %s; start a new session to use --approval %s\n", storedApproval, approvalPolicy)
			return 2
		}
	}

	sub := true
	actx, acancel := context.WithTimeout(ctx, 10*time.Second)
	if _, err := c.SessionAttach(actx, ipc.SessionAttachParams{
		SessionID: sessID,
		AfterSeq:  afterSeq,
		Subscribe: &sub,
	}); err != nil {
		acancel()
		fmt.Fprintf(os.Stderr, "session.attach failed: %v\n", err)
		return 1
	}
	acancel()

	var modelOverride *string
	if cfg.SessionID != "" {
		override := modelName
		if override == "" && cfg.Provider != "" {
			override = profileDefaultModel(profile)
			if profile == "fast" || profile == "reasoning" {
				override = "gemini:" + override
			} else if profile == "coding" || profile == "local-only" {
				override = "openai_compat:" + override
			}
		}
		if override != "" {
			modelOverride = &override
		}
	}

	sctx, scancel := context.WithTimeout(ctx, 10*time.Second)
	turnRes, err := c.TurnSubmit(sctx, ipc.TurnSubmitParams{
		SessionID:     sessID,
		Prompt:        effectivePrompt,
		ModelOverride: modelOverride,
		Mode:          mode,
		WithMCP:       cfg.WithMCP,
		ToolScope:     toolScopeOverride,
	})
	scancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "turn.submit failed: %v\n", err)
		return 1
	}

	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.SessionDetach(dctx, sessID)
		dcancel()
	}()

	var stdinReader *bufio.Reader
	if isTTY {
		stdinReader = bufio.NewReader(os.Stdin)
	}

	var (
		streamedText strings.Builder
		collected    []ipc.EventEmittedParams
		usageList    []map[string]any
		finalText    string
		turnStatus   = "failed"
		turnErr      *headlessJSONError
		exitCode     = 1
	)

	cancelAndFail := func(reason string) {
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.TurnCancel(cctx, ipc.TurnCancelParams{
			SessionID: sessID,
			TurnID:    turnRes.TurnID,
			Reason:    reason,
		})
		ccancel()
	}

	for {
		select {
		case <-ctx.Done():
			cancelAndFail("interrupted")
			fmt.Fprintf(os.Stderr, "turn interrupted\n")
			return 130

		case ev, ok := <-c.Events():
			if !ok {
				errMsg := "daemon connection closed before turn completed"
				if c.DroppedEvents() > 0 {
					errMsg = fmt.Sprintf("event stream fell behind; use vask attach %s to recover the transcript", sessID)
				} else if err := c.Err(); err != nil && !errors.Is(err, context.Canceled) {
					errMsg = fmt.Sprintf("daemon connection closed: %v", err)
				}
				fmt.Fprintln(os.Stderr, errMsg)
				if format == "json" {
					writeHeadlessJSON(headlessJSONSummary{
						SessionID: sessID,
						TurnID:    turnRes.TurnID,
						Status:    "failed",
						FinalText: streamedText.String(),
						Usage:     usageList,
						Events:    collected,
						Error:     &headlessJSONError{Code: ipc.CodeInternalError, Message: errMsg},
					})
				}
				return 1
			}
			if ev.TurnID != "" && ev.TurnID != turnRes.TurnID {
				continue
			}

			if format == "ndjson" {
				line, merr := json.Marshal(ev)
				if merr == nil {
					_, _ = os.Stdout.Write(append(line, '\n'))
				}
			} else if format == "json" {
				collected = append(collected, ev)
			}

			switch ev.Type {
			case "step.started":
				if format == "text" && !cfg.Quiet {
					var p struct {
						Step   int    `json:"step"`
						Model  string `json:"model"`
						Status string `json:"status"`
					}
					if json.Unmarshal(ev.Payload, &p) == nil {
						msg := strings.TrimSpace(p.Status)
						if msg == "" {
							if p.Model != "" {
								msg = fmt.Sprintf("Waiting for %s...", p.Model)
							} else {
								msg = "Waiting for model..."
							}
						}
						if p.Step > 1 {
							fmt.Fprintf(os.Stderr, "[step %d] %s\n", p.Step, msg)
						} else {
							fmt.Fprintf(os.Stderr, "%s\n", msg)
						}
					}
				}

			case "assistant.delta":
				var p struct {
					Channel string `json:"channel"`
					Delta   string `json:"delta"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.Channel != "reasoning" && p.Delta != "" {
					streamedText.WriteString(p.Delta)
					if format == "text" {
						_, _ = os.Stdout.WriteString(p.Delta)
					}
				}

			case "security.warning":
				var p struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}
				if format == "text" && json.Unmarshal(ev.Payload, &p) == nil {
					fmt.Fprintf(os.Stderr, "warning [%s]: %s\n", p.Code, p.Message)
				}

			case "approval.requested":
				var p struct {
					ApprovalID string `json:"approvalId"`
					Tier       int    `json:"tier"`
					Summary    string `json:"summary"`
				}
				if json.Unmarshal(ev.Payload, &p) != nil {
					continue
				}
				if !isTTY {
					msg := fmt.Sprintf("approval required in non-interactive -p mode (Tier %d: %s); re-run with --approval auto for Tier 1 tools or approve interactively", p.Tier, p.Summary)
					fmt.Fprintln(os.Stderr, "error: "+msg)
					dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
					_, _ = c.ApprovalDecide(dctx, ipc.ApprovalDecideParams{
						SessionID:  sessID,
						ApprovalID: p.ApprovalID,
						Decision:   "deny",
						Note:       "non-interactive -p mode cannot prompt",
					})
					dcancel()
					cancelAndFail("non-interactive approval rejected")
					if format == "json" {
						writeHeadlessJSON(headlessJSONSummary{
							SessionID: sessID,
							TurnID:    turnRes.TurnID,
							Status:    "failed",
							FinalText: streamedText.String(),
							Usage:     usageList,
							Events:    collected,
							Error:     &headlessJSONError{Code: ipc.CodePolicyDenied, Message: msg},
						})
					}
					return 1
				}

				decision := promptHeadlessApproval(stdinReader, p.Tier, p.Summary)
				dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, derr := c.ApprovalDecide(dctx, ipc.ApprovalDecideParams{
					SessionID:  sessID,
					ApprovalID: p.ApprovalID,
					Decision:   decision,
				})
				dcancel()
				if derr != nil {
					fmt.Fprintf(os.Stderr, "approval.decide failed: %v\n", derr)
					return 1
				}

			case "turn.usage":
				var u map[string]any
				if json.Unmarshal(ev.Payload, &u) == nil {
					usageList = append(usageList, u)
				}

			case "turn.completed":
				var p struct {
					FinalText string `json:"finalText"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				finalText = streamedText.String()
				if finalText == "" {
					finalText = p.FinalText
					if format == "text" && finalText != "" {
						_, _ = os.Stdout.WriteString(finalText)
					}
				}
				if format == "text" {
					if finalText == "" {
						fmt.Fprintln(os.Stderr, "warning: turn completed with empty output")
					} else if !strings.HasSuffix(finalText, "\n") {
						_, _ = os.Stdout.WriteString("\n")
					}
				}
				turnStatus = "completed"
				exitCode = 0
				if format == "json" {
					writeHeadlessJSON(headlessJSONSummary{
						SessionID: sessID,
						TurnID:    turnRes.TurnID,
						Status:    turnStatus,
						FinalText: finalText,
						Usage:     usageList,
						Events:    collected,
					})
				}
				return exitCode

			case "turn.failed":
				var p struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				errMsg := strings.TrimSpace(p.Message)
				if errMsg == "" {
					errMsg = "turn failed (no error message from daemon)"
				}
				turnErr = &headlessJSONError{Code: p.Code, Message: errMsg}
				if format == "text" {
					if streamedText.Len() > 0 && !strings.HasSuffix(streamedText.String(), "\n") {
						_, _ = os.Stdout.WriteString("\n")
					}
					fmt.Fprintf(os.Stderr, "error (%d): %s\n", p.Code, errMsg)
					if !bootRes.ConfigExists && !cfg.HasProvider && strings.Contains(errMsg, "connection refused") {
						fmt.Fprintln(os.Stderr, "hint: run `vask init` to configure a cloud or local provider, or export GROQ_API_KEY / GEMINI_API_KEY.")
					}
				} else if format == "json" {
					writeHeadlessJSON(headlessJSONSummary{
						SessionID: sessID,
						TurnID:    turnRes.TurnID,
						Status:    "failed",
						FinalText: streamedText.String(),
						Usage:     usageList,
						Events:    collected,
						Error:     turnErr,
					})
				}
				return 1
			}
		}
	}
}

func promptHeadlessApproval(r *bufio.Reader, tier int, summary string) string {
	sessionOpt := "/[s]ession"
	if tier >= 2 {
		sessionOpt = ""
	}
	for {
		fmt.Fprintf(os.Stderr, "[Tier %d] %s — allow? [a]llow once%s/[d]eny: ", tier, summary, sessionOpt)
		line, err := r.ReadString('\n')
		if err != nil {
			return "deny"
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "a", "allow", "allow_once", "y", "yes":
			return "allow_once"
		case "s", "allow_session":
			if tier < 2 {
				return "allow_session"
			}
			fmt.Fprintln(os.Stderr, "Session grant is disabled for Tier 2 elevated actions.")
		case "d", "deny", "n", "no":
			return "deny"
		}
	}
}

func writeHeadlessJSON(sum headlessJSONSummary) {
	if sum.Events == nil {
		sum.Events = []ipc.EventEmittedParams{}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(sum)
}
