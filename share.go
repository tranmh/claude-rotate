package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

	// What this PC remembers of the share, so that it can create the pool
	// file again after the share was emptied; see restorable.
	seenFile string     // where the memory is kept, in the config directory; "" = nowhere
	seen     *shareSeen // nil until the pool file has been read from the share once
	local    []string   // directories of this PC's own disks
}

// shareSeenFileName holds, in the config directory, what the share looked
// like when its pool file was last read.
const shareSeenFileName = ".credentials.rotation.share.json"

// shareSeen is the content of shareSeenFileName.
type shareSeen struct {
	Path string `json:"path"` // the share as it was configured
	Dir  bool   `json:"dir"`  // the path is a directory that holds the pool file
	FS   fsID   `json:"fs"`   // the file system of the directory with the pool file
}

// fsID identifies a file system.
type fsID struct {
	Type int64  `json:"type"` // the kind: CIFS, NFS, ext4, ...
	Dev  uint64 `json:"dev"`  // the device number; a network mount may get a new one each time
}

// fsOf is statFS, replaceable in tests.
var fsOf = statFS

// track makes the share remember, in config directory dir, that its pool
// file was read, and with that allows the file to be created again when it
// is gone.
func (s *share) track(dir string) {
	s.seenFile = filepath.Join(dir, shareSeenFileName)
	s.local = []string{dir, string(filepath.Separator)}
	var seen shareSeen
	if data, err := os.ReadFile(s.seenFile); err == nil && json.Unmarshal(data, &seen) == nil && seen.Path == s.path {
		s.seen = &seen
	}
}

// note records what the share looks like now that its pool file was read.
func (s *share) note() {
	if s.seenFile == "" {
		return
	}
	info, err := os.Stat(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	now := shareSeen{Path: s.path, Dir: err == nil && info.IsDir()}
	fs, ok := fsOf(filepath.Dir(s.file()))
	if !ok {
		return
	}
	if now.FS = fs; s.seen != nil && *s.seen == now {
		return
	}
	s.seen = &now
	if data, err := json.Marshal(now); err == nil {
		atomicWrite(s.seenFile, append(data, '\n'))
	}
}

// sameFS reports whether dir is on the file system the share was on. The
// kind must be the same. If the device number changed, which a network
// mount does when it is mounted again, dir must not be on one of this PC's
// own disks: then it is the empty folder that an unmounted share leaves.
func (s *share) sameFS(dir string) bool {
	now, ok := fsOf(dir)
	if !ok || now.Type != s.seen.FS.Type {
		return false
	}
	if now.Dev == s.seen.FS.Dev {
		return true
	}
	for _, l := range s.local {
		if fs, ok := fsOf(l); ok && fs.Dev == now.Dev {
			return false
		}
	}
	return true
}

// restorable reports whether the pool file may be created again: this PC
// has read it from this share before, and the folder it was in is still on
// the share, or is gone from a folder that is. So a share that is emptied
// from time to time heals itself, while a share that is not mounted, or one
// that never had a pool file, gets nothing written. With mkdir a folder
// that is gone is made again.
func (s *share) restorable(mkdir bool) bool {
	ok := false
	err := s.do(func() error {
		if s.seen == nil {
			return nil
		}
		dir := filepath.Dir(s.file())
		info, err := os.Stat(dir)
		switch {
		case err == nil:
			ok = info.IsDir() && s.sameFS(dir)
		case errors.Is(err, os.ErrNotExist):
			parent := filepath.Dir(dir)
			if info, err := os.Stat(parent); err != nil || !info.IsDir() || !s.sameFS(parent) {
				return nil
			}
			ok = !mkdir || os.Mkdir(dir, 0o700) == nil
		}
		return nil
	})
	return err == nil && ok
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

// files resolves the pool files on the share: inside path when path is a
// directory, and otherwise next to the file path names, which is the
// version 1 file. Only the version 2 file is ever written.
func (s *share) files() (v2, v1 string) {
	// A directory that is gone is still the directory it was.
	if info, err := os.Stat(s.path); (err == nil && info.IsDir()) || (err != nil && s.seen != nil && s.seen.Dir) {
		return filepath.Join(s.path, poolFileName), filepath.Join(s.path, poolFileV1)
	}
	switch {
	case strings.HasSuffix(s.path, ".v2.json"):
		return s.path, strings.TrimSuffix(s.path, ".v2.json") + ".json"
	case strings.HasSuffix(s.path, ".json"):
		return strings.TrimSuffix(s.path, ".json") + ".v2.json", s.path
	}
	return s.path + ".v2", s.path
}

// file is the pool file that is read and written, version 2.
func (s *share) file() string {
	v2, _ := s.files()
	return v2
}

// read loads the pool from the share. Without a version 2 file the version
// 1 file is migrated, and the result is marked so that it gets written. A
// share that has neither is errShareMissing.
func (s *share) read() (*Pool, error) {
	type result struct {
		p *Pool
	}
	res := make(chan result, 1)
	err := s.do(func() error {
		v2, v1 := s.files()
		data, err := os.ReadFile(v2)
		name := filepath.Base(v2)
		if errors.Is(err, os.ErrNotExist) {
			data, err = os.ReadFile(v1)
			name = filepath.Base(v1)
		}
		if errors.Is(err, os.ErrNotExist) {
			return errShareMissing
		}
		if err != nil {
			return err
		}
		p, err := parsePool(data, name)
		if err != nil {
			return fmt.Errorf("share file is not valid JSON: %w", err)
		}
		s.note()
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
	if e.CheckedAt != nil {
		at := *e.CheckedAt
		c.CheckedAt = &at
	}
	if e.Claim != nil {
		cl := *e.Claim
		c.Claim = &cl
	}
	return &c
}

func clonePool(p *Pool) *Pool {
	c := &Pool{Version: p.Version, fromV1: p.fromV1}
	for _, e := range p.Credentials {
		c.Credentials = append(c.Credentials, cloneEntry(e))
	}
	return c
}

// newerTokens returns 1 if the tokens of copy a of a sign-in should replace
// those of copy b, -1 for the reverse and 0 if both hold the same tokens.
// The holder raises the revision whenever it stores new tokens, so the
// higher revision wins. Equal revisions with different tokens only come
// from PCs that migrated a version 1 pool on their own; then the newer
// credential decides, and failing that a fixed order, so every PC picks the
// same copy.
func newerTokens(a, b *Entry) int {
	if a.Rev != b.Rev {
		if a.Rev > b.Rev {
			return 1
		}
		return -1
	}
	if bytes.Equal(a.OAuth, b.OAuth) {
		return 0
	}
	aa, ar := a.tokens()
	ba, br := b.tokens()
	if aa == ba && ar == br {
		return 0
	}
	if c := compareCopies(a.OAuth, b.OAuth); c != 0 {
		return c
	}
	if ar+aa > br+ba {
		return 1
	}
	return -1
}

// claimKey orders two different claims with the same revision, which only a
// bug or a hand-edited file produces, so every PC still picks the same one.
func claimKey(c *Claim) string {
	if c == nil {
		return ""
	}
	return c.PC + "|" + c.State + "|" + c.Since.UTC().Format(time.RFC3339Nano)
}

// laterVerdict reports whether the invalid verdict of a replaces that of b.
// Verdicts of the same moment are ordered by their text, so that every PC
// picks the same one.
func laterVerdict(a, b *Entry) bool {
	var at, bt time.Time
	if a.InvalidAt != nil {
		at = *a.InvalidAt
	}
	if b.InvalidAt != nil {
		bt = *b.InvalidAt
	}
	if !at.Equal(bt) {
		return at.After(bt)
	}
	return a.InvalidReason > b.InvalidReason
}

// mergePools merges src into dst and returns the sign-ins that were new to
// dst. Per sign-in: the tokens with the higher revision win, the claim with
// the higher claim revision wins, the newer usage figure wins, nothing is
// ever removed. Merging is idempotent and order-independent, so pools that
// are merged both ways end up equal.
func mergePools(dst, src *Pool) (added []*Entry) {
	for _, s := range src.Credentials {
		if s == nil || s.ID == "" || s.AccountUUID == "" {
			continue
		}
		d := dst.byID(s.ID)
		if d == nil {
			c := cloneEntry(s)
			dst.Credentials = append(dst.Credentials, c)
			added = append(added, c)
			continue
		}
		cmp := newerTokens(s, d)
		switch {
		case cmp > 0:
			// A newer copy brings its own validity with it.
			c := cloneEntry(s)
			d.OAuth, d.Rev, d.OrganizationUUID, d.SubscriptionType, d.CapturedAt = c.OAuth, c.Rev, c.OrganizationUUID, c.SubscriptionType, c.CapturedAt
			d.Invalid, d.InvalidReason, d.InvalidAt = c.Invalid, c.InvalidReason, c.InvalidAt
		case cmp == 0 && s.Invalid != d.Invalid:
			// Same copy, different verdicts: the later observation wins. A
			// successful use of this sign-in counts as proof of validity;
			// at the same moment the verdict wins, because a /logout right
			// after a measurement is recorded with the same time.
			inv, ok := s, d
			if d.Invalid {
				inv, ok = d, s
			}
			invalidWins := inv.InvalidAt != nil && (ok.CheckedAt == nil || !inv.InvalidAt.Before(*ok.CheckedAt))
			if invalidWins {
				at := *inv.InvalidAt
				d.Invalid, d.InvalidReason, d.InvalidAt = true, inv.InvalidReason, &at
			} else {
				d.Invalid, d.InvalidReason, d.InvalidAt = false, "", nil
			}
		}
		if cmp == 0 && s.Invalid && d.Invalid && laterVerdict(s, d) {
			// Both say invalid: the later verdict has the current reason.
			d.InvalidReason, d.InvalidAt = s.InvalidReason, cloneEntry(s).InvalidAt
		}
		if s.ClaimRev > d.ClaimRev || (s.ClaimRev == d.ClaimRev && claimKey(s.Claim) > claimKey(d.Claim)) {
			c := cloneEntry(s)
			d.Claim, d.ClaimRev = c.Claim, c.ClaimRev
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
		if s.CheckedAt != nil && (d.CheckedAt == nil || s.CheckedAt.After(*d.CheckedAt)) && newerTokens(s, d) == 0 {
			at := *s.CheckedAt
			d.CheckedAt = &at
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
		return &Pool{Version: poolVersion, fromV1: true}, true
	case errors.Is(err, errShareMissing) && r.share.restorable(!r.dryRun):
		r.shareStatus("share file is gone from %s, which this PC has synced with before; creating it again from the local pool", r.share.path)
		return &Pool{Version: poolVersion, fromV1: true}, true
	case errors.Is(err, errShareMissing):
		r.shareStatus("share file %s does not exist; working standalone (run once with -share-init to create it; it is created again by itself only where this PC has synced with it before)", r.share.path)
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
	r.mergeIn(p, remote)
	mergePools(remote, p)
	remote.purgeInvalid(r.now(), r.purgeAfter)
	return remote.changed()
}

// mergeIn merges the share's pool into p, logs what is new and applies the
// purge rule.
func (r *rotator) mergeIn(p, remote *Pool) {
	for _, e := range mergePools(p, remote) {
		r.logf("share: received %s", e.signIn())
	}
	r.purge(p)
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
	r.lastShare = r.now()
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

// Errors of the claim transaction.
var (
	errShareAway = errors.New("the share cannot be used right now")
	errDryRun    = errors.New("dry run")
	errGone      = errors.New("the sign-in is no longer in the pool")
)

// heldError says that another PC holds the sign-in.
type heldError struct{ claim Claim }

func (e *heldError) Error() string {
	return fmt.Sprintf("held by %s (%s since %s)", e.claim.Name, e.claim.State, e.claim.Since.Local().Format("2006-01-02 15:04"))
}

// claimTx changes claims as one transaction: under the cross-machine lock
// it reads the share, merges it into a copy of p, lets change make its
// change there, and writes the result to the share. Only when that write
// succeeds does p take the result, so a failed transaction changes nothing
// but what p learned from the share. The share is the truth about claims:
// change sees the claims as they are on the share at that moment, which
// makes taking a sign-in a compare-and-set. Without a share the local pool
// is the truth and change is applied to it directly. With a share that
// cannot be used, the transaction fails with errShareAway and the caller
// must leave every claim as it is.
func (r *rotator) claimTx(p *Pool, change func(p *Pool) error) error {
	if r.dryRun {
		return errDryRun
	}
	if r.share == nil {
		work := clonePool(p)
		if err := change(work); err != nil {
			return err
		}
		p.Credentials = work.Credentials
		return savePool(r.dir, p)
	}
	token, err := r.share.lock()
	if err != nil {
		r.shareStatus("share not usable, claims stay as they are: %v", err)
		return fmt.Errorf("%w: %v", errShareAway, err)
	}
	defer r.share.unlock(token)
	remote, ok := r.readShare()
	if !ok {
		return errShareAway
	}
	r.lastShare = r.now()
	work := clonePool(p)
	r.mergeIn(work, remote)
	if err := change(work); err != nil {
		r.mergeIn(p, remote)
		return err
	}
	if err := r.share.write(work, token); err != nil {
		r.shareStatus("share not usable, claims stay as they are: %v", err)
		return fmt.Errorf("%w: %v", errShareAway, err)
	}
	r.shareStatus("share in sync: %s", r.share.path)
	p.Credentials = work.Credentials
	if err := r.save(p); err != nil {
		r.logf("save pool: %v", err)
	}
	return nil
}

// setClaim sets the claim of sign-in id to this PC in the given state, or
// releases it when state is "". It fails with a *heldError if another PC
// holds the sign-in, and refuses to take an invalid one, except to test one
// that is retired.
func (r *rotator) setClaim(p *Pool, id, state string) error {
	return r.claimTx(p, func(p *Pool) error {
		e := p.byID(id)
		if e == nil {
			return errGone
		}
		if e.Claim != nil && e.Claim.PC != r.pcID {
			return &heldError{*e.Claim}
		}
		switch {
		case state == "" && e.Claim == nil:
			return nil
		case state == "":
			e.Claim = nil
		case e.Claim == nil && e.Invalid && !(state == claimMeasuring && e.retired()):
			return fmt.Errorf("%s is invalid: %s", e.signIn(), e.InvalidReason)
		case e.Claim != nil && e.Claim.State == state:
			return nil
		case e.Claim != nil:
			e.Claim = &Claim{PC: r.pcID, Name: r.pcName, Since: e.Claim.Since, State: state}
		default:
			e.Claim = &Claim{PC: r.pcID, Name: r.pcName, Since: r.now().UTC(), State: state}
		}
		e.ClaimRev++
		return nil
	})
}

// addClaimed adds a sign-in the pool did not know, claimed active by this
// PC. Nobody else can hold a sign-in that only this PC has seen, so with
// the share away it is added to the local pool and published once the
// share is back.
func (r *rotator) addClaimed(p *Pool, e *Entry) (*Entry, error) {
	e.Claim = &Claim{PC: r.pcID, Name: r.pcName, Since: r.now().UTC(), State: claimActive}
	e.ClaimRev = 1
	err := r.claimTx(p, func(p *Pool) error {
		p.Credentials = append(p.Credentials, cloneEntry(e))
		return nil
	})
	if errors.Is(err, errShareAway) {
		p.Credentials = append(p.Credentials, e)
		err = r.save(p)
	}
	if err != nil {
		return nil, fmt.Errorf("add %s: %w", e.signIn(), err)
	}
	return p.byID(e.ID), nil
}

// releaseMatching removes every claim that matches target from the pool on
// the share, or from the local pool without a share: target is the name of
// a PC, the id (or its start) of a sign-in, or the start of an account
// label. It returns the sign-ins it released. It does not touch the local
// pool when there is a share: the rotator running on this PC merges the
// change from the share like any other.
func releaseMatching(r *rotator, target string) ([]*Entry, error) {
	match := func(e *Entry) bool {
		switch {
		case e.Claim == nil || target == "":
			return false
		case e.Claim.Name == target || e.Claim.PC == target:
			return true
		case len(target) >= 4 && strings.HasPrefix(e.ID, target):
			return true
		}
		return strings.HasPrefix(e.label(), target)
	}
	release := func(p *Pool) ([]*Entry, error) {
		var released []*Entry
		for _, e := range p.Credentials {
			if match(e) {
				released = append(released, cloneEntry(e))
				e.Claim = nil
				e.ClaimRev++
			}
		}
		if len(released) == 0 {
			return nil, fmt.Errorf("no claim matches %q", target)
		}
		return released, nil
	}
	if r.share == nil {
		p, err := loadPool(r.dir)
		if err != nil {
			return nil, err
		}
		released, err := release(p)
		if err != nil {
			return nil, err
		}
		return released, savePool(r.dir, p)
	}
	token, err := r.share.lock()
	if err != nil {
		return nil, err
	}
	defer r.share.unlock(token)
	remote, err := r.share.read()
	if err != nil {
		return nil, err
	}
	released, err := release(remote)
	if err != nil {
		return nil, err
	}
	return released, r.share.write(remote, token)
}
