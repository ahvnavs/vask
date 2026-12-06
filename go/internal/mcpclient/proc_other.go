//go:build !unix

package mcpclient

import "os/exec"

func setProcessGroup(_ *exec.Cmd) {}

func killProcessGroup(_ int) {}
