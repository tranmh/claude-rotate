//go:build windows

package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
)

// lockSingle takes the lock that keeps a second rotator from running against
// the same config directory: the lock file is opened without sharing, so a
// second open fails. The lock lasts until the process exits.
func lockSingle(path string) error {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	_, err = syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	const sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION: someone has it open
	if err == sharingViolation {
		return errAlreadyRunning
	}
	return err // the handle stays open on purpose
}

// hideWindow keeps a child process from opening a console window, which
// would otherwise flash up at every check when the rotator runs windowless.
func hideWindow(cmd *exec.Cmd) {
	const createNoWindow = 0x08000000
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

// notify shows a balloon notification in the taskbar. The text travels in
// environment variables so nothing has to be quoted into the script.
func notify(title, msg string) error {
	const script = `Add-Type -AssemblyName System.Windows.Forms,System.Drawing; ` +
		`$n = New-Object System.Windows.Forms.NotifyIcon; ` +
		`$n.Icon = [System.Drawing.SystemIcons]::Warning; $n.Visible = $true; ` +
		`$n.ShowBalloonTip(15000, $env:CLAUDE_ROTATE_TITLE, $env:CLAUDE_ROTATE_MSG, 'Warning'); ` +
		`Start-Sleep -Seconds 15; $n.Dispose()`
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "CLAUDE_ROTATE_TITLE="+title, "CLAUDE_ROTATE_MSG="+msg)
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() // the balloon stays up for a while; do not hold up the cycle
	return nil
}

// claudeProcesses lists the Claude Code processes from a snapshot of all
// processes: those whose executable is claude.exe, leaving out the children
// of this process, which are its own `claude -p /usage` runs. Processes of
// other users of the PC are not told apart. ok is false if the snapshot
// cannot be taken.
func claudeProcesses() (pids []int, ok bool) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, false
	}
	defer syscall.CloseHandle(snap)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	if err := syscall.Process32First(snap, &e); err != nil {
		return nil, false
	}
	self := uint32(os.Getpid())
	for {
		if strings.EqualFold(syscall.UTF16ToString(e.ExeFile[:]), "claude.exe") && e.ParentProcessID != self {
			pids = append(pids, int(e.ProcessID))
		}
		if err := syscall.Process32Next(snap, &e); err != nil {
			break // ERROR_NO_MORE_FILES at the end of the list
		}
	}
	return pids, true
}
