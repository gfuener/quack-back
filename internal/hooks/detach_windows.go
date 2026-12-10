//go:build windows

package hooks

import "os/exec"

func detach(cmd *exec.Cmd) {}
