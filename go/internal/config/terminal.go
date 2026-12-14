package config

import (
	"fmt"
	"github.com/vask-ai/vask/internal/theme"
	"strings"
)

type Terminal struct {
	Accent      string
	Keybindings map[string]string
}

func (t Terminal) Key(action string) string {
	if k := t.Keybindings[action]; k != "" {
		return k
	}
	return map[string]string{"history": "ctrl+r", "reasoning": "ctrl+t", "models": "ctrl+o", "sessions": "ctrl+s"}[action]
}
func (t *Terminal) validate() error {
	if _, _, ok := theme.Accents(t.Accent); !ok {
		return fmt.Errorf("unknown theme accent %q (default, obsidian-atelier, nord, catppuccin, mono)", t.Accent)
	}
	for a, k := range t.Keybindings {
		switch a {
		case "history", "models", "sessions", "reasoning":
		default:
			return fmt.Errorf("unknown tui.keybindings action %q", a)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		if len(k) != 6 || !strings.HasPrefix(k, "ctrl+") || !strings.ContainsRune("abefgklnoprstuwxy", rune(k[5])) {
			return fmt.Errorf("invalid or reserved tui.keybindings.%s %q", a, k)
		}
		t.Keybindings[a] = k
	}
	seen := map[string]string{}
	for _, a := range []string{"history", "models", "sessions", "reasoning"} {
		k := t.Key(a)
		if prev := seen[k]; prev != "" {
			return fmt.Errorf("tui.keybindings conflict: %s and %s both use %s", prev, a, k)
		}
		seen[k] = a
	}
	return nil
}
