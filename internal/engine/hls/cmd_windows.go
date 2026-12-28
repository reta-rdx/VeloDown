//go:build windows

package hlsengine

import (
	"os/exec"
	"syscall"
)

func configureHiddenCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
	}
}
