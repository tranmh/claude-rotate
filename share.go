package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// share is an optional copy of the pool on a network share, used to exchange
// credentials between several machines. Every access runs under a timeout,
// because a dead network mount can block a file operation indefinitely.
type share struct {
	path    string // the pool file, or a directory that holds it
	init    bool   // create the file if it does not exist
	timeout time.Duration
	busy    atomic.Bool // an earlier operation is still blocked

	lockWait   time.Duration // how long to wait for another machine's lock
	lockRetry  time.Duration // pause between attempts to take the lock
	staleAfter time.Duration // a lock older than this belongs to a crashed machine
}

func newShare(path string, init bool, timeout time.Duration) *share {
	return &share{path: path, init: init, timeout: timeout, lockWait: 10 * time.Second, lockRetry: 100 * time.Millisecond, staleAfter: 2 * time.Minute}
}

var errShareMissing = errors.New("share file does not exist")

// do runs fn, giving up after the timeout. While an abandoned fn is still
// blocked, further calls fail at once instead of piling up.
func (s *share) do(fn func() error) error {
	if !s.busy.CompareAndSwap(false, true) {
		return errors.New("an earlier operation on the share is still blocked")
	}
	done := make(chan error, 1)
	go func() {
		err := fn()
		s.busy.Store(false)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(s.timeout):
		return fmt.Errorf("no answer from the share within %s", s.timeout)
	}
}

// file resolves the pool file: path itself, or the standard file name inside
// path when path is a directory.
func (s *share) file() string {
	if info, err := os.Stat(s.path); err == nil && info.IsDir() {
		return filepath.Join(s.path, poolFileName)
	}
	return s.path
}

// read loads the pool from the share. A missing file is errShareMissing.
func (s *share) read() (*Pool, error) {
	type result struct {
		p *Pool
	}
	res := make(chan result, 1)
	err := s.do(func() error {
		data, err := os.ReadFile(s.file())
		if errors.Is(err, os.ErrNotExist) {
			return errShareMissing
		}
		if err != nil {
			return err
		}
		p := &Pool{Version: 1}
		if err := json.Unmarshal(data, p); err != nil {
			return fmt.Errorf("share file is not valid JSON: %w", err)
		}
		res <- result{p}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return (<-res).p, nil
}

// write stores the pool on the share atomically. The caller must hold the
// lock; token is checked once more right before the file is put in place, so
// a write that was stuck while its lock expired changes nothing.
func (s *share) write(p *Pool, token string) error {
	data, err := marshalPool(p)
	if err != nil {
		return err
	}
	return s.do(func() error {
		file := s.file()
		return atomicWriteIf(file, data, func() error {
			if held, _ := os.ReadFile(file + lockSuffix); !bytes.Contains(held, []byte(token)) {
				return errors.New("lost the share lock before writing")
			}
			return nil
		})
	})
}

// newer reports whether credential a should replace credential b of the
// same account. A later /login beats an earlier one, however often the
// earlier sign-in was renewed since: the end date of a sign-in is fixed when
// it is made, so the later end date marks the later /login. Within one
// sign-in, the access token expiry grows with every renewal. Neither figure
// depends on the clocks of the machines involved.
func (a oauthMeta) newer(b oauthMeta) bool {
	if a.RefreshTokenExpiresAt != b.RefreshTokenExpiresAt {
		return a.RefreshTokenExpiresAt > b.RefreshTokenExpiresAt
	}
	return a.ExpiresAt > b.ExpiresAt
}

// compareCopies returns 1 if raw copy a should replace b, -1 for the
// reverse and 0 if neither is newer. A copy that cannot be read loses.
func compareCopies(a, b json.RawMessage) int {
	var am, bm oauthMeta
	aerr, berr := json.Unmarshal(a, &am), json.Unmarshal(b, &bm)
	switch {
	case aerr != nil && berr != nil:
		return 0
	case berr != nil || (aerr == nil && am.newer(bm)):
		return 1
	case aerr != nil || bm.newer(am):
		return -1
	}
	return 0
}

func cloneEntry(e *Entry) *Entry {
	c := *e
	c.OAuth = append(json.RawMessage(nil), e.OAuth...)
	if e.Usage != nil {
		u := *e.Usage
		c.Usage = &u
	}
	if e.InvalidAt != nil {
		at := *e.InvalidAt
		c.InvalidAt = &at
	}
	return &c
}

// mergePools merges src into dst and returns the accounts that were new to
// dst. Per account and organization: the newer credential copy wins, the newer usage figure
// wins, nothing is ever removed. Merging is idempotent and order-independent,
// so machines that overwrite each other's share file converge again on their
// next cycle without any cross-machine locking.
func mergePools(dst, src *Pool) (added []acctKey) {
	for _, s := range src.Credentials {
		if s == nil || s.AccountUUID == "" {
			continue
		}
		i := dst.find(s.key())
		if i < 0 {
			dst.Credentials = append(dst.Credentials, cloneEntry(s))
			added = append(added, s.key())
			continue
		}
		d := dst.Credentials[i]
		cmp := compareCopies(s.OAuth, d.OAuth)
		switch {
		case cmp > 0:
			// A newer copy brings its own validity with it.
			c := cloneEntry(s)
			d.OAuth, d.OrganizationUUID, d.SubscriptionType, d.CapturedAt = c.OAuth, c.OrganizationUUID, c.SubscriptionType, c.CapturedAt
			d.Invalid, d.InvalidReason, d.InvalidAt = c.Invalid, c.InvalidReason, c.InvalidAt
		case cmp == 0 && s.Invalid != d.Invalid:
			// Same copy, different verdicts: the later observation wins. A
			// successful usage measurement counts as proof of validity.
			inv, ok := s, d
			if d.Invalid {
				inv, ok = d, s
			}
			invalidWins := inv.InvalidAt != nil && (ok.Usage == nil || inv.InvalidAt.After(ok.Usage.MeasuredAt))
			if invalidWins {
				at := *inv.InvalidAt
				d.Invalid, d.InvalidReason, d.InvalidAt = true, inv.InvalidReason, &at
			} else {
				d.Invalid, d.InvalidReason, d.InvalidAt = false, "", nil
			}
		}
		// Names are learned on a machine that was logged in with the account.
		if d.EmailAddress == "" {
			d.EmailAddress = s.EmailAddress
		}
		if d.OrganizationName == "" {
			d.OrganizationName = s.OrganizationName
		}
		if s.Usage != nil && (d.Usage == nil || s.Usage.MeasuredAt.After(d.Usage.MeasuredAt)) {
			u := *s.Usage
			d.Usage = &u
		}
	}
	return added
}

// sweep removes temp files that a machine which crashed while writing left
// on the share. Other machines write there too, so only files older than an
// hour by the file server's clock go.
func (s *share) sweep() {
	s.do(func() error {
		dir := filepath.Dir(s.file())
		old, _ := filepath.Glob(filepath.Join(dir, tmpPattern))
		if len(old) == 0 {
			return nil
		}
		now := serverNow(dir)
		for _, path := range old {
			if info, err := os.Stat(path); err == nil && now.Sub(info.ModTime()) > time.Hour {
				os.Remove(path)
			}
		}
		return nil
	})
}

// readShare loads the pool from the share, or reports false when the share
// cannot be used right now.
func (r *rotator) readShare() (*Pool, bool) {
	remote, err := r.share.read()
	switch {
	case errors.Is(err, errShareMissing) && r.share.init:
		return &Pool{Version: 1}, true
	case errors.Is(err, errShareMissing):
		r.shareStatus("share file %s does not exist; working standalone (run once with -share-init to create it)", r.share.path)
		return nil, false
	case err != nil:
		r.shareStatus("share not usable, working standalone: %v", err)
		return nil, false
	}
	return remote, true
}

// pull merges the share's pool into p and reports whether the share lacks
// anything p has, i.e. whether the share file needs rewriting. remote is
// turned into the pool that should be written.
func (r *rotator) pull(p, remote *Pool) (push bool) {
	before, _ := marshalPool(remote)
	for _, uuid := range mergePools(p, remote) {
		r.logf("share: received account %s", p.label(uuid))
	}
	r.purge(p)
	mergePools(remote, p)
	remote.purgeInvalid(r.now(), r.purgeAfter)
	after, err := marshalPool(remote)
	return err == nil && !bytes.Equal(before, after)
}

// syncShare exchanges credentials with the network share: everything on the
// share is merged into p, and the share file is rewritten if p knows more.
// Reading needs no lock, because the file is only ever replaced atomically.
// Rewriting is a read-merge-write done entirely under the cross-machine
// lock, so no machine can overwrite what another one just wrote.
// Any problem with the share is logged and otherwise ignored, so the local
// pool keeps working on its own.
func (r *rotator) syncShare(p *Pool) {
	if r.share == nil {
		return
	}
	remote, ok := r.readShare()
	if !ok {
		return
	}
	r.share.sweep()
	if !r.pull(p, remote) || r.dryRun {
		r.shareStatus("share in sync: %s", r.share.path)
		return
	}
	token, err := r.share.lock()
	if err != nil {
		r.shareStatus("share not updated this cycle, will retry: %v", err)
		return
	}
	defer r.share.unlock(token)
	// Read again now that nobody else can write.
	remote, ok = r.readShare()
	if !ok {
		return
	}
	if r.pull(p, remote) {
		if err := r.share.write(remote, token); err != nil {
			r.shareStatus("share not updated this cycle, will retry: %v", err)
			return
		}
	}
	r.shareStatus("share in sync: %s", r.share.path)
}

// shareStatus logs the state of the share only when it changes, so an
// unreachable share does not fill the log every cycle.
func (r *rotator) shareStatus(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if msg != r.shareState {
		r.shareState = msg
		r.logf("%s", msg)
	}
}
