//go:build !linux

package tui

// ProbeLandlockABI returns 0 on non-Linux hosts.
func ProbeLandlockABI() int {
	return 0
}
