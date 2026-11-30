//go:build windows

package wrapperhost

import (
	"os/exec"
	"syscall"
)

const winCreateNoWindow = 0x08000000

// hideConsoleWindow keeps console helper processes (such as wrapper-manager.exe)
// from popping up a visible Windows Terminal / conhost window when launched
// from a GUI host app like Ringo or MyGo Music.
func hideConsoleWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: winCreateNoWindow,
	}
}
