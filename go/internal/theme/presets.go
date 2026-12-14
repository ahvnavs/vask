package theme

// Accents returns the focus and heading colors for a terminal preset.
func Accents(name string) (string, string, bool) {
	switch name {
	case "", "default", "obsidian-atelier":
		return Accent, Highlight, true
	case "nord":
		return "#88C0D0", "#ECEFF4", true
	case "catppuccin":
		return "#F5C2E7", "#CBA6F7", true
	case "mono":
		return TextPrimary, TextPrimary, true
	}
	return "", "", false
}
