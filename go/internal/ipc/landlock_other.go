//go:build !linux

package ipc

// ProbeLandlockABI returns 0 on non-Linux hosts.
func ProbeLandlockABI() int {
	return 0
}
