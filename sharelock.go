package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Cross-machine lock for the share file.
//
// The lock is a file next to the pool file, created with O_EXCL: the file
// server lets exactly one machine create it, on SMB as well as on NFS. That
// is more dependable across machines than flock, which several network file
// systems only enforce locally. A machine that crashes while holding the
// lock leaves the file behind; it is removed by the next machine once it is
// older than staleAfter, measured on the file server's own clock.

const lockSuffix = ".lock"

var errLocked = errors.New("another machine holds the share lock")

// lock waits up to lockWait for the lock and returns the token that
// identifies this holder.
func (s *share) lock() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	host, _ := os.Hostname()
	content := []byte(fmt.Sprintf("{\"host\":%q,\"pid\":%d,\"token\":%q}\n", host, os.Getpid(), token))

	deadline := time.Now().Add(s.lockWait)
	for {
		err := s.do(func() error { return s.tryLock(content) })
		if err == nil {
			return token, nil
		}
		if !errors.Is(err, errLocked) || time.Now().After(deadline) {
			return "", err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *share) tryLock(content []byte) error {
	path := s.file() + lockSuffix
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, werr := f.Write(content)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			os.Remove(path)
			return werr
		}
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	// Held by someone. Remove it if its holder has evidently died; the next
	// attempt then competes for it like everyone else.
	held, rerr := os.ReadFile(path)
	info, serr := os.Stat(path)
	if rerr != nil || serr != nil {
		return errLocked // it vanished or is unreadable: just try again
	}
	if serverNow(filepath.Dir(path)).Sub(info.ModTime()) > s.staleAfter {
		// Only remove the very lock that was judged stale, not a fresh one
		// that replaced it in the meantime.
		if again, err := os.ReadFile(path); err == nil && bytes.Equal(held, again) {
			os.Remove(path)
		}
	}
	return errLocked
}

// unlock releases the lock if this holder still owns it.
func (s *share) unlock(token string) {
	s.do(func() error {
		path := s.file() + lockSuffix
		if held, err := os.ReadFile(path); err == nil && bytes.Contains(held, []byte(token)) {
			return os.Remove(path)
		}
		return nil
	})
}

// serverNow returns the current time by the clock that stamps files in dir,
// so lock age does not depend on this machine's clock agreeing with the
// file server's. It falls back to the local clock.
func serverNow(dir string) time.Time {
	f, err := os.CreateTemp(dir, ".tmp-rotation-clock-*")
	if err != nil {
		return time.Now()
	}
	defer os.Remove(f.Name())
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return time.Now()
	}
	return info.ModTime()
}
