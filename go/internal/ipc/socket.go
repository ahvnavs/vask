package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
)

// RemoveStaleSocket removes a refused Unix socket. Callers must hold the
// endpoint's daemon lock so recovery cannot race with binding a new listener.
func RemoveStaleSocket(ctx context.Context, path string) (bool, error) {
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if before.Mode()&os.ModeSocket == 0 {
		return false, fmt.Errorf("%q is not a Unix socket", path)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err == nil {
		_ = conn.Close()
		return false, fmt.Errorf("socket %q already has a listener", path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	after, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !os.SameFile(before, after) {
		return false, fmt.Errorf("socket %q changed during cleanup", path)
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, nil
}
