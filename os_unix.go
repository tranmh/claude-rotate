//go:build !windows

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// singleLock keeps the lock file referenced: without that, the garbage
// collector closes the file, which gives the lock up.
var singleLock *os.File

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
	singleLock = f // stays open on purpose
	return nil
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

// claudeProcesses lists the Claude Code processes of this user from /proc:
// processes of the same uid named "claude", leaving out the children of
// this process, which are its own `claude -p /usage` runs. ok is false if
// /proc cannot be read.
func claudeProcesses() (pids []int, ok bool) {
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false
	}
	uid, self := os.Getuid(), os.Getpid()
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		base := filepath.Join("/proc", d.Name())
		info, err := os.Stat(base)
		if err != nil {
			continue // exited in the meantime
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != uid {
			continue
		}
		if !isClaude(base) || parentOf(base) == self {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, true
}

// isClaude reports whether the process in /proc directory base is Claude
// Code: its name is "claude", or its command starts with a program of that
// name. The native installer's binary carries its version as file name, so
// the name of the executable itself does not tell.
func isClaude(base string) bool {
	if comm, err := os.ReadFile(filepath.Join(base, "comm")); err == nil && strings.TrimSpace(string(comm)) == "claude" {
		return true
	}
	cmd, err := os.ReadFile(filepath.Join(base, "cmdline"))
	if err != nil || len(cmd) == 0 {
		return false
	}
	argv0, _, _ := bytes.Cut(cmd, []byte{0})
	return filepath.Base(string(argv0)) == "claude"
}

// parentOf returns the parent process id from /proc/<pid>/stat, or 0.
func parentOf(base string) int {
	stat, err := os.ReadFile(filepath.Join(base, "stat"))
	if err != nil {
		return 0
	}
	// The name in brackets may contain spaces; the fields after it do not.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0
	}
	fields := strings.Fields(string(stat[i+1:]))
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}
