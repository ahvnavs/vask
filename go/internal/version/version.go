package version

import "fmt"

// Version, Commit, and BuildDate are injected at link time via -ldflags.
// When built directly with `go build` or `go test` without ldflags, they default to "dev".
var (
	Version   = "dev"
	Commit    = "dev"
	BuildDate = "dev"
)

// Summary returns a concise version string including commit metadata when available.
func Summary() string {
	if Commit != "" && Commit != "dev" && Commit != Version {
		return fmt.Sprintf("%s (%s)", Version, Commit)
	}
	return Version
}

// FormatBinary formats a consistent `--version` output line for Go binaries.
func FormatBinary(name, ipcVersion string) string {
	return fmt.Sprintf("%s %s (commit=%s built=%s ipc=%s)", name, Version, Commit, BuildDate, ipcVersion)
}
