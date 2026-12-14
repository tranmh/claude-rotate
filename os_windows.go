//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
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
