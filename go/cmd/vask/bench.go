package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/theme"
)

type benchCheckResult struct {
	Name         string   `json:"name"`
	Run          int      `json:"run"`
	OK           bool     `json:"ok"`
	TTFTMs       int64    `json:"ttftMs"`
	TotalMs      int64    `json:"totalMs"`
	ToolExecMs   int64    `json:"toolExecMs"`
	Steps        int      `json:"steps"`
	ToolCalls    []string `json:"toolCalls,omitempty"`
	InputTokens  int64    `json:"inputTokens"`
	OutputTokens int64    `json:"outputTokens"`
	CachedTokens int64    `json:"cachedTokens"`
	TokensPerSec float64  `json:"tokensPerSec"`
	Error        string   `json:"error,omitempty"`
}

type benchReport struct {
	SchemaVersion int                `json:"schemaVersion"`
	Profile       string             `json:"profile"`
	Model         string             `json:"model"`
	Runs          int                `json:"runs"`
	Checks        []benchCheckResult `json:"checks"`
}

func runBenchCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask bench", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	workspace := fs.String("workspace", "", "Workspace root (defaults to cwd)")
	provider := fs.String("provider", "", "Provider or profile override")
	model := fs.String("model", "", "Model override")
	runs := fs.Int("runs", 1, "Number of benchmark iterations")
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
	if *runs < 1 || *runs > 10000 {
		fmt.Fprintln(os.Stderr, "--runs must be between 1 and 10000")
		return 2
	}

	wsRoot := resolveWorkspaceFlag(*workspace)
	if _, err := config.BootstrapFirstRun(context.Background(), opts.resolvedConfigDir(), opts.OllamaBaseURL, nil); err != nil {
		fmt.Fprintf(os.Stderr, "first-run setup failed: %v\n", err)
		return 1
	}
	wsCfg, err := opts.loadConfig(wsRoot, *provider, opts.setFlags["provider"], *model, opts.setFlags["model"], "ask", false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 2
	}

	effProvider := *provider
	if !opts.setFlags["provider"] {
		effProvider = wsCfg.Provider
	}
	profile, modelName := resolveProviderAndModel(effProvider, *model)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*runs)*90*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-bench")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	created, err := c.SessionCreate(ctx, ipc.SessionCreateParams{
		WorkspaceRoot:   wsRoot,
		ProviderProfile: profile,
		Model:           modelName,
		ApprovalPolicy:  "ask",
		Title:           "vask bench",
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.create failed: %v\n", err)
		return 1
	}

	sub := true
	if _, err := c.SessionAttach(ctx, ipc.SessionAttachParams{
		SessionID: created.SessionID,
		AfterSeq:  created.LastSeq,
		Subscribe: &sub,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "session.attach failed: %v\n", err)
		return 1
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.SessionDetach(dctx, created.SessionID)
		dcancel()
	}()

	resolvedModel := created.Model
	if resolvedModel == "" {
		resolvedModel = modelName
	}
	resolvedProfile := created.ProviderProfile
	if resolvedProfile == "" {
		resolvedProfile = profile
	}

	report := benchReport{
		SchemaVersion: 1,
		Profile:       resolvedProfile,
		Model:         resolvedModel,
		Runs:          *runs,
	}

	allOK := true
	for r := 1; r <= *runs; r++ {
		simple := runBenchTurn(ctx, c, created.SessionID, r, "simple_reply", ipc.TurnSubmitParams{
			Prompt: "Reply with exactly: OK", ReplyOnly: true,
		})
		report.Checks = append(report.Checks, simple)
		if !simple.OK {
			allOK = false
		}

		toolRT := runBenchTurn(ctx, c, created.SessionID, r, "fs_list_roundtrip", ipc.TurnSubmitParams{
			Prompt: "Call fs_list on '.' and reply briefly with how many entries were found.", ToolScope: config.ToolScopeCore,
		})
		report.Checks = append(report.Checks, toolRT)
		if !toolRT.OK {
			allOK = false
		}
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintln(os.Stderr, "write benchmark:", err)
			return 1
		}
		if !allOK {
			return 1
		}
		return 0
	}

	useColor := theme.UseColor(os.Stdout)
	out := terminalWrapWriter{output: os.Stdout, width: terminalColumns(os.Stdout)}
	fmt.Fprintf(out, "%s profile=%s model=%s runs=%d\n\n", theme.Bold(useColor, theme.ChampagneBronze, "Benchmark:"), report.Profile, report.Model, report.Runs)
	tw := newTerminalTable(os.Stdout)
	headings := strings.Fields("CHECK RUN STATUS TTFT TOTAL TOOL_MS STEPS IN/OUT/CACHED TOK/S TOOLS")
	for i, heading := range headings {
		headings[i] = theme.Fg(useColor, theme.ArchitecturalAsh, heading)
	}
	fmt.Fprintln(tw, strings.Join(headings, "\t"))
	for _, ch := range report.Checks {
		status := theme.Badge(useColor, theme.VerdigrisMint, theme.SuccessFill, "ok")
		if !ch.OK {
			status = theme.Bold(useColor, theme.CrimsonRose, "fail")
		}
		tools := "-"
		if len(ch.ToolCalls) > 0 {
			tools = strings.Join(ch.ToolCalls, ",")
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%dms\t%dms\t%dms\t%d\t%d/%d/%d\t%.1f\t%s\n",
			ch.Name, ch.Run, status, ch.TTFTMs, ch.TotalMs, ch.ToolExecMs,
			ch.Steps, ch.InputTokens, ch.OutputTokens, ch.CachedTokens, ch.TokensPerSec, tools)
		if ch.Error != "" {
			fmt.Fprintf(os.Stderr, "  error (%s run %d): %s\n", ch.Name, ch.Run, ch.Error)
		}
	}
	_ = tw.Flush()

	if !allOK {
		return 1
	}
	return 0
}

func runBenchTurn(ctx context.Context, c *client.Client, sessionID string, run int, name string, params ipc.TurnSubmitParams) benchCheckResult {
	res := benchCheckResult{
		Name: name,
		Run:  run,
	}

	start := time.Now()
	params.SessionID = sessionID
	turnRes, err := c.TurnSubmit(ctx, params)
	if err != nil {
		res.Error = fmt.Sprintf("turn.submit: %v", err)
		return res
	}

	var firstToken time.Duration
	for {
		select {
		case <-ctx.Done():
			res.TotalMs = time.Since(start).Milliseconds()
			res.Error = ctx.Err().Error()
			return res
		case ev, ok := <-c.Events():
			if !ok {
				res.TotalMs = time.Since(start).Milliseconds()
				res.Error = "daemon connection closed"
				return res
			}
			if ev.TurnID != "" && ev.TurnID != turnRes.TurnID {
				continue
			}
			switch ev.Type {
			case "step.started":
				res.Steps++
			case "assistant.delta":
				var delta struct {
					Channel string `json:"channel"`
					Delta   string `json:"delta"`
				}
				if firstToken == 0 && json.Unmarshal(ev.Payload, &delta) == nil && delta.Channel == "text" && delta.Delta != "" {
					firstToken = time.Since(start)
				}
			case "tool.proposed":
				if firstToken == 0 {
					firstToken = time.Since(start)
				}
			case "tool.completed":
				var p struct {
					Tool       string `json:"tool"`
					DurationMs int64  `json:"durationMs"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil {
					if p.Tool != "" {
						res.ToolCalls = append(res.ToolCalls, p.Tool)
					}
					res.ToolExecMs += p.DurationMs
				}
			case "turn.usage":
				var p struct {
					InputTokens  int64 `json:"inputTokens"`
					OutputTokens int64 `json:"outputTokens"`
					CachedTokens int64 `json:"cachedTokens"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil {
					res.InputTokens += p.InputTokens
					res.OutputTokens += p.OutputTokens
					res.CachedTokens += p.CachedTokens
				}
			case "turn.completed":
				total := time.Since(start)
				if firstToken == 0 {
					firstToken = total
				}
				res.OK = true
				res.TTFTMs = firstToken.Milliseconds()
				res.TotalMs = total.Milliseconds()
				if total.Seconds() > 0 && res.OutputTokens > 0 {
					res.TokensPerSec = float64(res.OutputTokens) / total.Seconds()
				}
				return res
			case "turn.failed", "turn.cancelled":
				var p struct {
					Message string `json:"message"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				res.TotalMs = time.Since(start).Milliseconds()
				res.Error = strings.TrimSpace(p.Message)
				if res.Error == "" {
					res.Error = "turn failed"
				}
				return res
			}
		}
	}
}
