package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/commands"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/packs"
	"github.com/vask-ai/vask/internal/theme"
)

func runRunCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	listOnly := fs.Bool("list", false, "List discovered user and workspace commands")
	outputFormat := fs.String("output-format", "text", "Headless output format: text|json|ndjson")
	sessionID := fs.String("session", "", "Attach to an existing session ID")
	provider := fs.String("provider", "", "Provider or profile")
	model := fs.String("model", "", "Model override")
	mode := fs.String("mode", "", "Execution mode: code|plan|architect|ask")
	approval := fs.String("approval", "ask", "Approval mode: ask|auto")
	withMCP := fs.Bool("with-mcp", false, "Attach configured MCP tool schemas")
	toolScope := fs.String("tool-scope", "", "Tool schema scope: core_tools_first|core|all")
	quiet := fs.Bool("quiet", false, "Suppress progress messages on stderr")
	asJSON := fs.Bool("json", false, "Output raw JSON when listing commands")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"output-format": true, "session": true, "provider": true, "model": true,
		"mode": true, "approval": true, "tool-scope": true,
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

	wsRoot := resolveWorkspaceFlag("")
	cfgDir := opts.resolvedConfigDir()
	if *listOnly && rejectExtraArgs(fs) {
		return 2
	}
	if *asJSON && !*listOnly {
		fmt.Fprintln(os.Stderr, "--json requires --list; use --output-format json to run a command")
		return 2
	}
	if _, err := config.SeedStarterCommands(cfgDir); err != nil {
		fmt.Fprintf(os.Stderr, "seed starter commands: %v\n", err)
		return 1
	}

	if *listOnly {
		list, warnings := commands.Discover(cfgDir, wsRoot)
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{
				"commands": list,
				"warnings": warnings,
			})
			return 0
		}
		if len(list) == 0 {
			fmt.Println("No custom commands found in ~/.config/vask/commands/ or .vask/commands/.")
		} else {
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "COMMAND\tSOURCE\tMODE\tDESCRIPTION")
			for _, c := range list {
				m := c.Mode
				if m == "" {
					m = "-"
				}
				fmt.Fprintf(tw, "/%s\t%s\t%s\t%s\n", c.Name, c.Source, m, c.Description)
			}
			_ = tw.Flush()
		}
		for _, w := range warnings {
			fmt.Fprintf(os.Stderr, "%s %s\n", theme.Bold(theme.UseColor(os.Stderr), theme.Warning, "warning:"), w)
		}
		return 0
	}

	pos := fs.Args()
	if len(pos) < 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(os.Stderr, "usage: vask run <command> [args...] | vask run --list")
		return 2
	}

	cmdName := pos[0]
	cmdDef, found, warnings := commands.Lookup(cfgDir, wsRoot, cmdName)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "%s %s\n", theme.Bold(theme.UseColor(os.Stderr), theme.Warning, "warning:"), w)
	}
	if !found {
		fmt.Fprintf(os.Stderr, "custom command %q not found (looked in %s and %s)\n",
			cmdName, filepath.Join(cfgDir, "commands"), filepath.Join(wsRoot, ".vask", "commands"))
		return 1
	}

	inlineInput := strings.TrimSpace(strings.Join(pos[1:], " "))
	var pipedInput string
	var truncated bool
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		var rerr error
		pipedInput, truncated, rerr = readBoundedStdinUTF8(os.Stdin, maxHeadlessStdinBytes)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "failed to read stdin: %v\n", rerr)
			return 1
		}
		pipedInput = strings.TrimRight(pipedInput, "\r\n")
		if truncated && pipedInput != "" {
			pipedInput += "\n\n[stdin truncated at 256 KiB]"
		}
	}

	combinedInput := inlineInput
	if pipedInput != "" {
		if combinedInput == "" {
			combinedInput = pipedInput
		} else {
			combinedInput = combinedInput + "\n\n" + pipedInput
		}
	}

	expandedPrompt := cmdDef.Expand(combinedInput)
	return runHeadless(opts, headlessConfig{
		Prompt:       expandedPrompt,
		StdinLoaded:  true,
		OutputFormat: *outputFormat,
		SessionID:    *sessionID,
		Provider:     *provider,
		HasProvider:  opts.setFlags["provider"],
		Model:        *model,
		HasModel:     opts.setFlags["model"],
		Mode:         *mode,
		HasMode:      opts.setFlags["mode"],
		CommandMode:  cmdDef.Mode,
		Approval:     *approval,
		HasApproval:  opts.setFlags["approval"],
		WithMCP:      *withMCP,
		ToolScope:    *toolScope,
		HasToolScope: opts.setFlags["tool-scope"],
		Quiet:        *quiet,
	})
}

func runIndexCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask index", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	workspace := fs.String("workspace", "", "Workspace directory to index (defaults to cwd)")
	force := fs.Bool("force", false, "Re-index all files even if SHA-256 matches")
	searchQuery := fs.String("search", "", "Run an FTS5 RAG query instead of indexing")
	pathPrefix := fs.String("prefix", "", "Optional relative path prefix filter for --search")
	limit := fs.Int("limit", 8, "Maximum search hits to return for --search")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"workspace": true, "search": true, "prefix": true, "limit": true,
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

	ws := resolveWorkspaceFlag(*workspace)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	if strings.TrimSpace(*searchQuery) != "" {
		res, err := c.WorkspaceRAGSearch(ctx, ipc.WorkspaceRAGSearchParams{
			WorkspaceRoot: ws,
			Query:         *searchQuery,
			PathPrefix:    *pathPrefix,
			Limit:         *limit,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "workspace.rag_search failed: %v\n", err)
			return 1
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		if len(res.Hits) == 0 {
			fmt.Println("No matching chunks found.")
			return 0
		}
		for i, h := range res.Hits {
			fmt.Printf("%d. %s:%d-%d [%s] score=%.3f\n", i+1, h.Path, h.StartLine, h.EndLine, h.Language, h.Score)
			if strings.TrimSpace(h.Snippet) != "" {
				fmt.Printf("   %s\n", strings.ReplaceAll(strings.TrimSpace(h.Snippet), "\n", "\n   "))
			}
		}
		return 0
	}

	res, err := c.WorkspaceIndex(ctx, ipc.WorkspaceIndexParams{
		WorkspaceRoot: ws,
		Force:         *force,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "workspace.index failed: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}
	fmt.Printf("Indexed %s in %dms: updated=%d unchanged=%d removed=%d totalChunks=%d skipped=%d\n",
		res.WorkspaceRoot, res.DurationMs, res.FilesIndexed, res.FilesUnchanged, res.FilesRemoved, res.ChunksIndexed, res.SkippedFiles)
	return 0
}

func runMCPInspectCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask mcp inspect", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	workspace := fs.String("workspace", "", "Workspace root to inspect .vask.toml (defaults to cwd)")
	toolFilter := fs.String("tool", "", "Filter inspection to a single tool name")
	callTool := fs.String("call", "", "Call a specific tool on the server")
	callArgs := fs.String("args", "{}", "JSON arguments object for --call")
	interactive := fs.Bool("interactive", false, "Launch interactive MCP inspector shell")
	interactiveShort := fs.Bool("i", false, "Launch interactive MCP inspector shell")
	asJSON := fs.Bool("json", false, "Output raw JSON")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"workspace": true, "tool": true, "call": true, "args": true,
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
		fmt.Fprintln(os.Stderr, "usage: vask mcp inspect <server> [--tool <name>] [--call <tool> --args '<json>'] [-i] [--json]")
		return 2
	}
	if (*interactive || *interactiveShort) && *asJSON {
		fmt.Fprintln(os.Stderr, "--json cannot be combined with interactive MCP inspection")
		return 2
	}
	target := strings.TrimSpace(pos[0])
	ws := resolveWorkspaceFlag(*workspace)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	listRes, err := c.MCPList(ctx, ipc.MCPListParams{WorkspaceRoot: ws})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mcp.list failed: %v\n", err)
		return 1
	}

	var found *ipc.MCPServerInfo
	for i := range listRes.Servers {
		if listRes.Servers[i].Name == target {
			found = &listRes.Servers[i]
			break
		}
	}
	if found == nil {
		fmt.Fprintf(os.Stderr, "MCP server %q not found in config.\n", target)
		return 1
	}

	if strings.TrimSpace(*callTool) != "" {
		rawArgs := json.RawMessage(strings.TrimSpace(*callArgs))
		if len(rawArgs) == 0 {
			rawArgs = json.RawMessage(`{}`)
		}
		if !json.Valid(rawArgs) {
			fmt.Fprintf(os.Stderr, "invalid --args JSON: %s\n", *callArgs)
			return 2
		}
		callRes, err := c.MCPCall(ctx, ipc.MCPCallParams{
			Server:        target,
			Tool:          strings.TrimSpace(*callTool),
			Args:          rawArgs,
			WorkspaceRoot: ws,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp.call failed: %v\n", err)
			return 1
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(callRes)
		} else {
			fmt.Printf("Call: %s/%s (ok=%v)\n", callRes.Server, callRes.Tool, callRes.OK)
			if callRes.Summary != "" {
				fmt.Printf("Summary: %s\n", callRes.Summary)
			}
			var pretty bytes.Buffer
			if json.Indent(&pretty, callRes.Output, "", "  ") == nil {
				fmt.Println(pretty.String())
			} else {
				fmt.Println(string(callRes.Output))
			}
		}
		if !callRes.OK {
			return 1
		}
		return 0
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(found)
		if found.Status != "connected" {
			return 1
		}
		return 0
	}

	printMCPInspectReport(found, strings.TrimSpace(*toolFilter))
	if found.Status != "connected" {
		return 1
	}

	if (*interactive || *interactiveShort) && term.IsTerminal(int(os.Stdin.Fd())) {
		runInteractiveMCPInspector(c, ws, found)
	}
	return 0
}

func printMCPInspectReport(srv *ipc.MCPServerInfo, toolFilter string) {
	fmt.Printf("%s    %s\n", cliHeading("Server:"), theme.Fg(theme.UseColor(os.Stdout), theme.TextPrimary, srv.Name))
	if srv.ServerTitle != "" || srv.ServerVersion != "" {
		fmt.Printf("Identity:  %s %s\n", srv.ServerTitle, srv.ServerVersion)
	}
	fmt.Printf("Transport: %s (source=%s, trusted=%v, status=%s)\n", srv.Transport, srv.Source, srv.Trusted, srv.Status)
	if srv.ProtocolVersion != "" {
		fmt.Printf("Protocol:  %s\n", srv.ProtocolVersion)
	}
	if srv.Capabilities != nil {
		var caps []string
		if srv.Capabilities.Tools {
			caps = append(caps, "tools")
		}
		if srv.Capabilities.Resources {
			caps = append(caps, "resources")
		}
		if srv.Capabilities.Prompts {
			caps = append(caps, "prompts")
		}
		if srv.Capabilities.Logging {
			caps = append(caps, "logging")
		}
		if len(caps) == 0 {
			caps = append(caps, "(none)")
		}
		fmt.Printf("Caps:      %s\n", strings.Join(caps, ", "))
	}
	if srv.LastError != "" {
		fmt.Fprintf(os.Stderr, "%s     %s\n", theme.Bold(theme.UseColor(os.Stderr), theme.Danger, "Error:"), srv.LastError)
	}
	if srv.UntrustedReason != "" {
		fmt.Fprintf(os.Stderr, "%s   %s\n", theme.Bold(theme.UseColor(os.Stderr), theme.Warning, "Warning:"), srv.UntrustedReason)
	}

	fmt.Println("\n" + cliHeading(fmt.Sprintf("Tools (%d):", len(srv.Tools))))
	for i, t := range srv.Tools {
		if toolFilter != "" && t.OriginalName != toolFilter && t.Name != toolFilter {
			continue
		}
		fmt.Printf("\n[%d] %s (%s) [Tier %d]\n", i+1, t.OriginalName, t.Name, t.Tier)
		if t.Title != "" {
			fmt.Printf("    Title:       %s\n", t.Title)
		}
		if t.Description != "" {
			fmt.Printf("    Description: %s\n", strings.Join(strings.Fields(t.Description), " "))
		}
		if t.Annotations != nil {
			var anns []string
			anns = append(anns, fmt.Sprintf("readOnly=%v", t.Annotations.ReadOnlyHint))
			if t.Annotations.DestructiveHint != nil {
				anns = append(anns, fmt.Sprintf("destructive=%v", *t.Annotations.DestructiveHint))
			}
			anns = append(anns, fmt.Sprintf("idempotent=%v", t.Annotations.IdempotentHint))
			if t.Annotations.OpenWorldHint != nil {
				anns = append(anns, fmt.Sprintf("openWorld=%v", *t.Annotations.OpenWorldHint))
			}
			fmt.Printf("    Annotations: %s\n", strings.Join(anns, ", "))
		}
		if len(t.InputSchema) > 0 {
			var pretty bytes.Buffer
			if json.Indent(&pretty, t.InputSchema, "    ", "  ") == nil {
				fmt.Printf("    Schema:\n    %s\n", pretty.String())
			} else {
				fmt.Printf("    Schema:      %s\n", string(t.InputSchema))
			}
		}
	}
}

func runInteractiveMCPInspector(c *client.Client, ws string, srv *ipc.MCPServerInfo) {
	reader := bufio.NewReader(os.Stdin)
	fmt.Println("\nInteractive MCP Inspector: enter `call <num|tool> <json>`, `show <num|tool>`, or `quit`.")
	for {
		fmt.Print("mcp-inspect> ")
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == "quit" || line == "exit" || line == "q" {
			return
		}
		fields := strings.Fields(line)
		switch fields[0] {
		case "show":
			if len(fields) < 2 {
				fmt.Println("usage: show <num|tool>")
				continue
			}
			t := resolveInspectorTool(srv.Tools, fields[1])
			if t == nil {
				fmt.Printf("tool %q not found\n", fields[1])
				continue
			}
			printMCPInspectReport(srv, t.OriginalName)
		case "call":
			if len(fields) < 2 {
				fmt.Println("usage: call <num|tool> [json]")
				continue
			}
			t := resolveInspectorTool(srv.Tools, fields[1])
			if t == nil {
				fmt.Printf("tool %q not found\n", fields[1])
				continue
			}
			rawArgStr := "{}"
			afterCmd := strings.Index(line, fields[0]) + len(fields[0])
			if relIdx := strings.Index(line[afterCmd:], fields[1]); relIdx >= 0 {
				rest := strings.TrimSpace(line[afterCmd+relIdx+len(fields[1]):])
				if rest != "" {
					rawArgStr = rest
				}
			}
			if !json.Valid([]byte(rawArgStr)) {
				fmt.Println("invalid JSON args")
				continue
			}
			callCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			res, cerr := c.MCPCall(callCtx, ipc.MCPCallParams{
				Server:        srv.Name,
				Tool:          t.OriginalName,
				Args:          json.RawMessage(rawArgStr),
				WorkspaceRoot: ws,
			})
			cancel()
			if cerr != nil {
				fmt.Printf("error: %v\n", cerr)
				continue
			}
			var pretty bytes.Buffer
			if json.Indent(&pretty, res.Output, "", "  ") == nil {
				fmt.Println(pretty.String())
			} else {
				fmt.Println(string(res.Output))
			}
		default:
			fmt.Println("commands: show <num|tool>, call <num|tool> <json>, quit")
		}
	}
}

func resolveInspectorTool(tools []ipc.MCPToolInfo, selector string) *ipc.MCPToolInfo {
	if idx, err := strconv.Atoi(selector); err == nil && idx >= 1 && idx <= len(tools) {
		return &tools[idx-1]
	}
	for i := range tools {
		if tools[i].OriginalName == selector || tools[i].Name == selector {
			return &tools[i]
		}
	}
	return nil
}

func runPackCmd(opts commonOpts, args []string) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: vask pack <list|info|install> [pack] [flags]")
		if len(args) > 0 && isHelpArg(args[0]) {
			return 0
		}
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("vask pack "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	asJSON := fs.Bool("json", false, "Output raw JSON")
	var (
		overwrite bool
		enableAll bool
	)
	if sub == "install" {
		fs.BoolVar(&overwrite, "overwrite", false, "Overwrite existing slash command markdown files")
		fs.BoolVar(&enableAll, "enable-all", false, "Enable installed MCP server templates even if prereqs/secrets are missing")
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

	switch sub {
	case "list":
		if rejectExtraArgs(fs) {
			return 2
		}
		catalog := packs.Catalog()
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"packs": catalog})
			return 0
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "PACK\tCATEGORY\tMCP\tCOMMANDS\tDESCRIPTION")
		for _, p := range catalog {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\n", p.Name, p.Category, len(p.MCPServers), len(p.Commands), p.Description)
		}
		_ = tw.Flush()
		fmt.Println("\nInstall with: vask pack install <pack>")
		return 0

	case "info":
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask pack info <pack> [--json]")
			return 2
		}
		p, ok := packs.Lookup(pos[0])
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown pack %q (run `vask pack list`)\n", pos[0])
			return 1
		}
		prereqs := packs.CheckPrerequisites(p.Prerequisites)
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"pack": p, "prerequisites": prereqs})
			return 0
		}
		fmt.Printf("%s — %s (%s)\n%s\n", p.Name, p.Title, p.Category, p.Description)
		if len(prereqs) > 0 {
			fmt.Println("\n" + cliHeading("Prerequisites:"))
			for _, pr := range prereqs {
				status := "missing"
				if pr.Found {
					status = "ok: " + pr.Path
				}
				fmt.Printf("  - %-10s [%s] %s\n", pr.Binary, status, pr.Description)
				if !pr.Found && pr.InstallHint != "" {
					fmt.Printf("    hint: %s\n", pr.InstallHint)
				}
			}
		}
		if len(p.MCPServers) > 0 {
			fmt.Println("\n" + cliHeading("MCP Servers:"))
			for _, srv := range p.MCPServers {
				fmt.Printf("  - %s (%s)\n", srv.Name, srv.Transport)
			}
		}
		if len(p.Commands) > 0 {
			fmt.Println("\n" + cliHeading("Slash Commands:"))
			for _, c := range p.Commands {
				fmt.Printf("  - /%s: %s\n", c.Name, c.Description)
			}
		}
		return 0

	case "install":
		pos := fs.Args()
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			fmt.Fprintln(os.Stderr, "usage: vask pack install <pack> [--overwrite] [--enable-all] [--json]")
			return 2
		}
		cfgDir := opts.resolvedConfigDir()
		res, err := packs.Install(cfgDir, pos[0], packs.InstallOptions{
			OverwriteCommands: overwrite,
			EnableAllMCP:      enableAll,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "pack install failed: %v\n", err)
			return 1
		}

		// Best-effort live MCP reload if vaskd is running.
		sock := opts.SocketPath
		if sock == "" {
			sock = client.DefaultSocketPath()
		}
		if len(res.MCPServers) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if c, derr := client.Dial(ctx, sock); derr == nil {
				if _, ierr := c.Initialize(ctx, "vask-cli", appVersion); ierr == nil {
					_, _ = c.MCPReload(ctx, ipc.MCPReloadParams{WorkspaceRoot: resolveWorkspaceFlag("")})
				}
				_ = c.Close()
			}
			cancel()
		}

		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return 0
		}
		fmt.Printf("Installed pack %q into %s\n", res.Pack, res.ConfigDir)
		if len(res.Prerequisites) > 0 {
			fmt.Println("\n" + cliHeading("Prerequisites:"))
			for _, pr := range res.Prerequisites {
				if pr.Found {
					fmt.Printf("  %s      %s (%s)\n", theme.Fg(theme.UseColor(os.Stdout), theme.Success, "[ok]"), pr.Binary, pr.Path)
				} else {
					fmt.Printf("  %s %s — %s\n", theme.Fg(theme.UseColor(os.Stdout), theme.Warning, "[missing]"), pr.Binary, pr.InstallHint)
				}
			}
		}
		if len(res.MCPServers) > 0 {
			fmt.Printf("\nMCP Servers (%s):\n", res.TOMLPath)
			for _, s := range res.MCPServers {
				state := "enabled"
				if !s.Enabled {
					state = "disabled"
				}
				if s.Reason != "" {
					fmt.Printf("  - %s (%s: %s)\n", s.Name, state, s.Reason)
				} else {
					fmt.Printf("  - %s (%s)\n", s.Name, state)
				}
			}
		}
		if len(res.Commands) > 0 {
			fmt.Println("\n" + cliHeading("Slash Commands:"))
			for _, cmd := range res.Commands {
				fmt.Printf("  - /%s (%s: %s)\n", cmd.Name, cmd.Status, cmd.Path)
			}
		}
		if len(res.NextSteps) > 0 {
			fmt.Println("\n" + cliHeading("Next Steps:"))
			for _, step := range res.NextSteps {
				fmt.Printf("  • %s\n", step)
			}
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown pack subcommand %q (expected list|info|install)\n", sub)
		return 2
	}
}
