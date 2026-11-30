//go:build windows

package wrapperhost

import (
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	winCreateNewProcessGroup = 0x00000200
	winCreateNoWindow        = 0x08000000

	winProcessSetQuota   = 0x0100
	winProcessTerminate  = 0x0001
	winJobLimitKillClose = 0x00002000
	winJobExtLimitInfo   = 9
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW   = kernel32.NewProc("CreateJobObjectW")
	procSetInfoJobObject   = kernel32.NewProc("SetInformationJobObject")
	procAssignProcToJobObj = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject = kernel32.NewProc("TerminateJobObject")
	procOpenProcess        = kernel32.NewProc("OpenProcess")
	procCloseHandle        = kernel32.NewProc("CloseHandle")
)

type winIOCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type winJobBasicLimitInfo struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type winJobExtLimitInfoStruct struct {
	BasicLimitInformation winJobBasicLimitInfo
	IoInfo                winIOCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// hideConsoleWindow keeps console helper processes from popping up a visible
// Windows Terminal / conhost window when launched from a GUI host app.
func hideConsoleWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: winCreateNoWindow,
	}
}

// suppressConsoleForGUI suppresses console allocation for a GUI child process
// (such as amhelper --signin-window) without setting STARTF_USESHOWWINDOW=SW_HIDE,
// so its native Win32 window appears normally with no console flash.
func suppressConsoleForGUI(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: winCreateNoWindow,
	}
}

// ownGroup starts Windows child processes in their own process group without
// flashing a console window when launched from a GUI host app.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: winCreateNewProcessGroup | winCreateNoWindow,
	}
}

// attachGroup places cmd inside a Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so child processes never outlive a host
// app exit or crash.
func attachGroup(cmd *exec.Cmd) func(kill bool) {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	job, _, _ := procCreateJobObjectW.Call(0, 0)
	if job == 0 {
		return nil
	}
	var info winJobExtLimitInfoStruct
	info.BasicLimitInformation.LimitFlags = winJobLimitKillClose
	ok, _, _ := procSetInfoJobObject.Call(
		job,
		winJobExtLimitInfo,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		procCloseHandle.Call(job)
		return nil
	}
	procHandle, _, _ := procOpenProcess.Call(
		winProcessSetQuota|winProcessTerminate,
		0,
		uintptr(cmd.Process.Pid),
	)
	if procHandle == 0 {
		procCloseHandle.Call(job)
		return nil
	}
	assigned, _, _ := procAssignProcToJobObj.Call(job, procHandle)
	procCloseHandle.Call(procHandle)
	if assigned == 0 {
		procCloseHandle.Call(job)
		return nil
	}
	closed := false
	return func(kill bool) {
		if kill {
			procTerminateJobObject.Call(job, 1)
			return
		}
		if !closed {
			closed = true
			procCloseHandle.Call(job)
		}
	}
}

func signalGroup(cmd *exec.Cmd, _ bool) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func syncDisks() {}

func syncDir(string) error { return nil }
