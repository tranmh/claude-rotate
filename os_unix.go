//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// lockSingle takes the lock that keeps a second rotator from running against
// the same config directory. The lock lasts until the process exits.
func lockSingle(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return errAlreadyRunning
	}
	return nil // f stays open on purpose
}

// hideWindow does nothing here; child processes have no window of their own.
func hideWindow(*exec.Cmd) {}

// notify shows a desktop notification.
func notify(title, msg string) error {
	path, err := exec.LookPath("notify-send")
	if err != nil {
		return errors.New("notify-send not found")
	}
	return exec.Command(path, "-u", "critical", title, msg).Run()
}
