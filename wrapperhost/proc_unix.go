//go:build unix

package wrapperhost

import (
	"os"
	"os/exec"
	"syscall"
)

func hideConsoleWindow(*exec.Cmd)     {}
func suppressConsoleForGUI(*exec.Cmd) {}

func attachGroup(*exec.Cmd) func(bool) { return nil }

// signalGroup sends SIGKILL (kill) or SIGTERM to cmd's process group.
func signalGroup(cmd *exec.Cmd, kill bool) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(-cmd.Process.Pid, sig)
}

func syncDisks() { syscall.Sync() }

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
