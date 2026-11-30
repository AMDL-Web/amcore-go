//go:build linux

package wrapperhost

import (
	"os/exec"
	"syscall"
)

// ownGroup starts cmd in its own process group and asks the Linux kernel to
// kill it if the parent host process exits unexpectedly.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}
