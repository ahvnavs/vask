package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/theme"
)

type fileStat struct {
	Path       string `json:"path"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
}
type diffStat struct {
	Files      []fileStat `json:"files"`
	Insertions int        `json:"insertions"`
	Deletions  int        `json:"deletions"`
}

// Track hunk lengths so file contents beginning with --- or +++ count as edits.
func summarizeDiff(diff string) diffStat {
	out := diffStat{Files: []fileStat{}}
	var old string
	pendingGitHeader := false
	var cur *fileStat
	left, right := 0, 0
	for line := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			spans := strings.Fields(line)
			if len(spans) >= 4 {
				left = hunkSize(spans[1])
				right = hunkSize(spans[2])
			}
			continue
		}
		if cur != nil && (left > 0 || right > 0) && len(line) > 0 {
			switch line[0] {
			case '+':
				cur.Insertions++
				out.Insertions++
				right--
			case '-':
				cur.Deletions++
				out.Deletions++
				left--
			case ' ':
				left--
				right--
			}
			continue
		}
		if strings.HasPrefix(line, "diff --git ") {
			pendingGitHeader = true
			_, name, ok := strings.Cut(line, " b/")
			if !ok {
				_, name, _ = strings.Cut(line, "\" \"b/")
				name = diffHeaderPath("\"b/"+name, "b/")
			}
			out.Files = append(out.Files, fileStat{Path: name})
			cur = &out.Files[len(out.Files)-1]
		} else if strings.HasPrefix(line, "--- ") {
			old = diffHeaderPath(line[4:], "a/")
		} else if strings.HasPrefix(line, "+++ ") {
			name := diffHeaderPath(line[4:], "b/")
			if name == "/dev/null" {
				name = old
			}
			if pendingGitHeader && cur != nil {
				cur.Path = name
				pendingGitHeader = false
			} else if cur == nil || cur.Path != name {
				out.Files = append(out.Files, fileStat{Path: name})
				cur = &out.Files[len(out.Files)-1]
			}
		}
	}
	return out
}

func diffHeaderPath(value, prefix string) string {
	value, _, _ = strings.Cut(value, "\t")
	if decoded, err := strconv.Unquote(value); err == nil {
		value = decoded
	}
	return strings.TrimPrefix(value, prefix)
}

func hunkSize(span string) int {
	_, count, ok := strings.Cut(span, ",")
	if !ok {
		return 1
	}
	var n int
	fmt.Sscan(count, &n)
	return n
}
func printDiffStat(res *ipc.SessionDiffResult, asJSON bool) int {
	if res.Truncated {
		fmt.Fprintln(os.Stderr, "Cannot summarize a truncated diff. Increase --max-bytes.")
		return 1
	}
	stat := summarizeDiff(res.Diff)
	for _, f := range res.Files {
		found := false
		for _, s := range stat.Files {
			if s.Path == f.Path {
				found = true
				break
			}
		}
		if !found {
			stat.Files = append(stat.Files, fileStat{Path: f.Path})
		}
	}
	if asJSON {
		if json.NewEncoder(os.Stdout).Encode(stat) != nil {
			return 1
		}
		return 0
	}
	color := theme.UseColor(os.Stdout)
	for _, s := range stat.Files {
		fmt.Printf("%s | %s %s\n", strings.Map(func(r rune) rune {
			if r < 32 || r == 127 {
				return '�'
			}
			return r
		}, s.Path), theme.Fg(color, theme.VerdigrisMint, fmt.Sprintf("+%d", s.Insertions)), theme.Fg(color, theme.CrimsonRose, fmt.Sprintf("-%d", s.Deletions)))
	}
	fmt.Printf("%d files changed, %d insertions, %d deletions\n", len(stat.Files), stat.Insertions, stat.Deletions)
	return 0
}
