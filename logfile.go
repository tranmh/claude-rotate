package main

import (
	"bytes"
	"os"
)

const (
	logMaxBytes  = 5 << 20         // trim the log file when it grows past this
	logKeepBytes = logMaxBytes / 2 // and keep this much of its end
)

// trimLog is an append-only log file that never grows past max bytes: when it
// does, the oldest lines are dropped and the newest keep bytes are kept.
type trimLog struct {
	path      string
	max, keep int64
	f         *os.File
	size      int64
}

// openTrimLog opens the log file for appending, creating it with mode 600,
// and trims it at once if it is already too big.
func openTrimLog(path string, max, keep int64) (*trimLog, error) {
	l := &trimLog{path: path, max: max, keep: keep}
	if err := l.open(); err != nil {
		return nil, err
	}
	if l.size > l.max {
		l.trim()
	}
	return l, nil
}

func (l *trimLog) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, info.Size()
	return nil
}

// Write appends p. The logger calls it once per line and never concurrently.
func (l *trimLog) Write(p []byte) (int, error) {
	if l.f == nil {
		// An earlier trim could not reopen the file; try again.
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	if l.size > l.max {
		l.trim()
	}
	return n, err
}

// trim replaces the file with its last keep bytes, starting at a line
// boundary. If anything goes wrong the file is left as it is and trimming is
// tried again after the next line.
func (l *trimLog) trim() {
	data, err := os.ReadFile(l.path)
	if err != nil || int64(len(data)) <= l.keep {
		return
	}
	tail := data[int64(len(data))-l.keep:]
	if i := bytes.IndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	}
	// Windows cannot replace a file that is open.
	l.f.Close()
	l.f = nil
	atomicWrite(l.path, tail)
	l.open()
}

func (l *trimLog) Close() error {
	if l.f == nil {
		return nil
	}
	return l.f.Close()
}
