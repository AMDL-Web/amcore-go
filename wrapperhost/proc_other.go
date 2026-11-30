//go:build !windows

package wrapperhost

import "os/exec"

func hideConsoleWindow(*exec.Cmd) {}
