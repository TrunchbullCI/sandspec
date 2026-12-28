//go:build unix

package camera

import (
	"os/exec"
	"syscall"
)

// ownGroup keeps Ctrl-C away from the browser, and lets killGroup end its
// helpers too.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func killGroup(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
