package main

import (
	"fmt"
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

func runCompletionCmd(_ commonOpts, args []string) int {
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
    local -a subcommands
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

compdef _vask vask
`, strings.Join(subLines, "\n"))
}

func fishCompletionScript() string {
	var b strings.Builder
	b.WriteString("# fish completion for vask\n")
	for _, s := range completionSubcommands {
		fmt.Fprintf(&b, "complete -c vask -n '__fish_use_subcommand' -a '%s' -d '%s subcommand'\n", s, s)
	}
	b.WriteString("complete -c vask -n '__fish_seen_subcommand_from completion' -a 'bash zsh fish'\n")
	for _, f := range completionCommonFlags {
		name := strings.TrimPrefix(f, "--")
		fmt.Fprintf(&b, "complete -c vask -l '%s'\n", name)
	}
	return b.String()
}
