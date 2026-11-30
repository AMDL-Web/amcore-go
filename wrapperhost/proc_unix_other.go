//go:build unix && !linux

package wrapperhost

import (
	"os/exec"
	"syscall"
)

// ownGroup makes cmd the leader of a new process group so killing the group
// cleans up any descendants it spawned.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
