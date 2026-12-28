//go:build !windows

package hlsengine

import "os/exec"

func configureHiddenCmd(cmd *exec.Cmd) {}
