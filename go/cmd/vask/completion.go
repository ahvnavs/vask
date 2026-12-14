package main

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"time"

	"fmt"
	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/packs"
	"os"
	"strings"
)

var completionSubcommands = []string{
	"init", "bench", "sessions", "attach", "daemon", "auth", "models",
	"mcp", "pack", "run", "index", "diff", "rewind", "web", "acp",
	"agents", "schedule", "win-bridge", "doctor", "completion",
}

var completionCommonFlags = []string{
	"--provider", "--model", "--mode", "--approval", "--tool-scope",
	"--output-format", "--with-mcp", "--fix",
}

func runCompletionCmd(opts commonOpts, args []string) int {
	if len(args) == 2 && args[0] == "--values" {
		for _, v := range completionValues(opts, args[1]) {
			fmt.Println(v)
		}
		return 0
	}
	if len(args) != 1 || isHelpArg(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: vask completion <bash|zsh|fish>")
		if (len(args) == 1 && isHelpArg(args[0])) ||
			(len(args) == 2 && isCompletionShell(args[0]) && isHelpArg(args[1])) {
			return 0
		}
		return 2
	}
	shell := strings.ToLower(strings.TrimSpace(args[0]))
	switch shell {
	case "bash":
		fmt.Print(bashCompletionScript())
		return 0
	case "zsh":
		fmt.Print(zshCompletionScript())
		return 0
	case "fish":
		fmt.Print(fishCompletionScript())
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown shell %q\nusage: vask completion <bash|zsh|fish>\n", args[0])
		return 2
	}
}

func isCompletionShell(shell string) bool {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "bash", "zsh", "fish":
		return true
	default:
		return false
	}
}

func bashCompletionScript() string {
	subs := strings.Join(completionSubcommands, " ")
	flags := strings.Join(completionCommonFlags, " ")
	return fmt.Sprintf(`# bash completion for vask
_vask_completions() {
    local cur prev
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]}"

    case "${prev}" in
        completion)
            COMPREPLY=( $(compgen -W "bash zsh fish" -- "${cur}") )
            return 0
            ;;
        --mode)
            COMPREPLY=( $(compgen -W "code plan architect ask" -- "${cur}") )
            return 0
            ;;
        --approval)
            COMPREPLY=( $(compgen -W "ask auto" -- "${cur}") )
            return 0
            ;;
        --tool-scope)
            COMPREPLY=( $(compgen -W "core_tools_first core all" -- "${cur}") )
            return 0
            ;;
        --output-format)
            COMPREPLY=( $(compgen -W "text json ndjson" -- "${cur}") )
            return 0
            ;;
    esac

    if [[ "${cur}" == -* ]]; then
        COMPREPLY=( $(compgen -W "%s" -- "${cur}") )
        return 0
    fi

    if [[ ${COMP_CWORD} -eq 1 ]]; then
        COMPREPLY=( $(compgen -W "%s" -- "${cur}") )
        return 0
    fi
}
complete -F _vask_completions vask
`, flags, subs)
}

func zshCompletionScript() string {
	var subLines []string
	for _, s := range completionSubcommands {
		subLines = append(subLines, fmt.Sprintf("        '%s:%s subcommand'", s, s))
	}
	return fmt.Sprintf(`#compdef vask

_vask() {
    local -a subcommands candidates
    local kind
    case "$words[CURRENT-1]" in
        --provider) kind=providers ;;
        --model) kind=models ;;
        attach|rewind|diff|export|--session) kind=sessions ;;
        install|info) [[ "$words[CURRENT-2]" == pack ]] && kind=packs ;;
        pack) compadd list install info; return ;;
        sessions) compadd list export; return ;;
    esac
    if [[ -n $kind && $PREFIX != -* ]]; then
        candidates=("${(@f)$(command vask completion --values "$kind" 2>/dev/null)}")
        compadd -- "${candidates[@]}"
        return
    fi
    local context state state_descr line
    typeset -A opt_args

    subcommands=(
%s
    )

    _arguments -C \
        '--provider[Provider or profile]:provider:' \
        '--model[Model name override]:model:' \
        '--mode[Execution mode]:mode:(code plan architect ask)' \
        '--approval[Approval mode]:approval:(ask auto)' \
        '--tool-scope[Tool schema exposure scope]:scope:(core_tools_first core all)' \
        '--output-format[Headless output format]:format:(text json ndjson)' \
        '--with-mcp[Attach configured MCP tool schemas on every turn]' \
        '--fix[Safely remediate supported issues]' \
        '1: :->cmds' \
        '*::arg:->args'

    case "$state" in
        cmds)
            _describe 'command' subcommands
            ;;
        args)
            case "$line[1]" in
                completion)
                    _values 'shell' bash zsh fish
                    ;;
            esac
            ;;
    esac
}

if [[ $ZSH_EVAL_CONTEXT == *:file && $funcstack[1] != _vask ]]; then
    compdef _vask vask
else
    _vask "$@"
fi
`, strings.Join(subLines, "\n"))
}

func fishCompletionScript() string {
	var b strings.Builder
	b.WriteString("# fish completion for vask\n")
	for _, s := range completionSubcommands {
		fmt.Fprintf(&b, "complete -c vask -n '__fish_use_subcommand' -a '%s' -d '%s subcommand'\n", s, s)
	}
	b.WriteString("complete -c vask -n '__fish_seen_subcommand_from completion' -a 'bash zsh fish'\n")
	b.WriteString(`complete -c vask -f -n '__fish_seen_subcommand_from sessions' -a 'list export'
complete -c vask -f -n '__fish_seen_subcommand_from pack' -a 'list install info'
complete -c vask -f -n '__fish_seen_subcommand_from pack; and __fish_seen_subcommand_from info install' -a '(command vask completion --values packs 2>/dev/null)'
complete -c vask -f -n '__fish_seen_subcommand_from attach diff rewind export' -a '(command vask completion --values sessions 2>/dev/null)'
complete -c vask -x -l session -a '(command vask completion --values sessions 2>/dev/null)'
complete -c vask -x -l model -a '(command vask completion --values models 2>/dev/null)'
complete -c vask -x -l provider -a '(command vask completion --values providers 2>/dev/null)'
`)
	for _, f := range completionCommonFlags {
		if f == "--model" || f == "--provider" {
			continue
		}
		name := strings.TrimPrefix(f, "--")
		fmt.Fprintf(&b, "complete -c vask -l '%s'\n", name)
	}
	return b.String()
}

// Completion must never start a daemon, seed config, or pass shell expressions
// through from a workspace profile.
func completionValues(opts commonOpts, kind string) []string {
	seen := map[string]bool{}
	add := func(s string) {
		if len(s) <= 256 && safeCompletion.MatchString(s) {
			seen[s] = true
		}
	}
	switch kind {
	case "packs":
		for _, p := range packs.Catalog() {
			add(p.Name)
		}
	case "models", "providers":
		cfg, err := config.Load(opts.resolvedConfigDir(), resolveWorkspaceFlag(""), config.CLIOverrides{})
		if err != nil {
			cfg = config.DefaultConfig()
		}
		for name, p := range cfg.Profiles {
			if kind == "providers" {
				add(name)
			} else {
				add(p.Model)
			}
		}
		if kind == "models" {
			add(cfg.Model)
		}
	case "sessions":
		ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
		defer cancel()
		c, err := client.Dial(ctx, opts.SocketPath)
		if err != nil {
			return nil
		}
		defer c.Close()
		if _, err = c.Initialize(ctx, "vask-completion", appVersion); err != nil {
			return nil
		}
		res, err := c.SessionList(ctx, ipc.SessionListParams{Limit: 100})
		if err != nil {
			return nil
		}
		for _, s := range res.Sessions {
			if s.Status != "archived" {
				add(s.SessionID)
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

var safeCompletion = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./:@+-]*$`)
