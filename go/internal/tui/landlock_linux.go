//go:build linux

package tui

import "golang.org/x/sys/unix"

// ProbeLandlockABI probes the host kernel's supported Landlock ABI version without cgo.
func ProbeLandlockABI() int {
	r1, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		0,
		0,
		uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION),
	)
	if errno != 0 || int(r1) <= 0 {
		return 0
	}
	return int(r1)
}
