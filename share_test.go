package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func accessToken(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var m oauthMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m.AccessToken
}

// copyOf is revision rev of sign-in "id-<uuid>" holding copy v of its credential.
func copyOf(uuid string, v, rev int) *Entry {
	return &Entry{ID: "id-" + uuid, Rev: rev, AccountUUID: uuid, OAuth: oauthV(uuid, v)}
}

func TestMergePools(t *testing.T) {
	inv := t0.Add(time.Hour)
	with := func(e *Entry, f func(e *Entry)) *Entry { f(e); return e }
	dst := &Pool{Credentials: []*Entry{
		with(copyOf("A", 1, 1), func(e *Entry) { e.Usage = storedAt(10, 10, t0) }),
		with(copyOf("B", 5, 5), func(e *Entry) { e.Usage = storedAt(50, 50, t0.Add(time.Hour)) }),
		with(copyOf("C", 1, 1), func(e *Entry) { e.Invalid, e.InvalidReason, e.InvalidAt = true, "revoked", &inv }),
		copyOf("D", 1, 1),
	}}
	src := &Pool{Credentials: []*Entry{
		with(copyOf("A", 2, 2), func(e *Entry) { e.Usage = storedAt(20, 20, t0.Add(time.Minute)) }), // newer revision, newer usage
		with(copyOf("B", 9, 4), func(e *Entry) { e.Usage = storedAt(1, 1, t0) }),                    // older revision, however new its expiry
		copyOf("C", 2, 2), // renewed by its holder
		with(copyOf("D", 1, 1), func(e *Entry) { e.Invalid, e.InvalidReason, e.InvalidAt = true, "revoked", &inv }),
		copyOf("E", 1, 1),
		{AccountUUID: "F", OAuth: oauthV("F", 1)}, // no id: not a sign-in of version 2
		{ID: "id-", OAuth: oauthV("", 1)},
	}}
	added := mergePools(dst, src)
	if len(added) != 1 || added[0].ID != "id-E" || len(dst.Credentials) != 5 {
		t.Fatalf("added = %v, total = %d", added, len(dst.Credentials))
	}
	a, b, c, d := dst.Credentials[0], dst.Credentials[1], dst.Credentials[2], dst.Credentials[3]
	if accessToken(t, a.OAuth) != "at-A-2" || a.Rev != 2 || a.Usage.SessionPct != 20 {
		t.Errorf("A: newer copy and usage should win: %s %+v", a.OAuth, a.Usage)
	}
	if accessToken(t, b.OAuth) != "at-B-5" || b.Rev != 5 || b.Usage.SessionPct != 50 {
		t.Errorf("B: older copy and usage should lose: %s %+v", b.OAuth, b.Usage)
	}
	if c.Invalid || accessToken(t, c.OAuth) != "at-C-2" {
		t.Errorf("C: newer copy should replace the invalid one: %+v", c)
	}
	if !d.Invalid || d.InvalidReason != "revoked" {
		t.Errorf("D: invalid verdict on the same copy should spread: %+v", d)
	}
	// Idempotent, and the reverse merge makes both sides equal.
	if again := mergePools(dst, src); len(again) != 0 {
		t.Fatalf("second merge added %v", again)
	}
	src.Credentials = src.Credentials[:5]
	mergePools(src, dst)
	for _, e := range dst.Credentials {
		o := src.byID(e.ID)
		if accessToken(t, o.OAuth) != accessToken(t, e.OAuth) || o.Rev != e.Rev || o.Invalid != e.Invalid {
			t.Errorf("%s: sides differ after merging both ways", e.AccountUUID)
		}
	}
}

// Claims are merged by their own revision, independently of the tokens: a
// release (no claim, higher revision) beats the claim it ended.
func TestMergePoolsClaims(t *testing.T) {
	held := claimed(copyOf("A", 1, 1), "pc1", claimActive) // claimRev 1
	released := copyOf("A", 1, 1)                          // released by -release: claimRev 2, no claim
	released.ClaimRev = 2
	renewed := claimed(copyOf("A", 2, 2), "pc1", claimActive) // the holder renewed, before the release reached it
	for _, order := range [][2]*Entry{{held, released}, {released, held}} {
		dst := &Pool{Credentials: []*Entry{cloneEntry(order[0])}}
		mergePools(dst, &Pool{Credentials: []*Entry{cloneEntry(order[1])}})
		if e := dst.Credentials[0]; e.Claim != nil || e.ClaimRev != 2 {
			t.Errorf("the release lost: %+v", e.Claim)
		}
	}
	dst := &Pool{Credentials: []*Entry{cloneEntry(released)}}
	mergePools(dst, &Pool{Credentials: []*Entry{renewed}})
	if e := dst.Credentials[0]; e.Claim != nil || e.Rev != 2 || accessToken(t, e.OAuth) != "at-A-2" {
		t.Errorf("tokens and claim should be merged on their own: rev %d, claim %+v", e.Rev, e.Claim)
	}
	// Different claims with the same revision, which no transaction makes:
	// both sides still end up with the same one.
	x, y := claimed(copyOf("B", 1, 1), "pc1", claimActive), claimed(copyOf("B", 1, 1), "pc2", claimActive)
	p1, p2 := &Pool{Credentials: []*Entry{cloneEntry(x)}}, &Pool{Credentials: []*Entry{cloneEntry(y)}}
	mergePools(p1, p2)
	mergePools(p2, p1)
	if p1.Credentials[0].Claim.PC != p2.Credentials[0].Claim.PC {
		t.Error("tied claims did not converge")
	}
}

func TestMergeLaterSuccessfulMeasurementBeatsInvalidVerdict(t *testing.T) {
	inv := t0
	ok, bad := signIn("A"), signIn("A")
	ok.checked(t0.Add(time.Minute))
	bad.Invalid, bad.InvalidAt = true, &inv
	dst := &Pool{Credentials: []*Entry{ok}}
	src := &Pool{Credentials: []*Entry{bad}}
	mergePools(dst, src)
	if dst.Credentials[0].Invalid {
		t.Fatal("a measurement after the verdict should keep the credential valid")
	}
	mergePools(src, dst)
	if src.Credentials[0].Invalid {
		t.Fatal("and should clear the verdict on the other side")
	}
}

// The account's usage figure belongs to every sign-in of the account, so a
// newer figure, measured with another sign-in, does not undo the verdict
// on this one.
func TestMergeAccountUsageDoesNotBeatInvalidVerdict(t *testing.T) {
	inv := t0
	ok, bad := signIn("A"), signIn("A")
	ok.checked(t0.Add(-time.Hour))
	ok.Usage = storedAt(1, 1, t0.Add(time.Minute))
	bad.Invalid, bad.InvalidAt = true, &inv
	dst := &Pool{Credentials: []*Entry{ok}}
	mergePools(dst, &Pool{Credentials: []*Entry{bad}})
	if !dst.Credentials[0].Invalid {
		t.Fatal("a usage figure of the account should not clear the verdict on the sign-in")
	}
}

func withShare(f *fixture, path string, init bool) {
	f.r.share = newShare(path, init, 5*time.Second)
}

func TestShareMissingFileIsNotCreatedWithoutInit(t *testing.T) {
	f := newFixture(t, []string{"A"}, nil)
	f.real["A"] = pct(1, 1)
	dir := t.TempDir() // stands for an existing folder, e.g. an unmounted mount point
	withShare(f, dir, false)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("share folder was written to: %v", entries)
	}
	if p, _ := loadPool(f.dir); p.Credentials[0].Usage == nil {
		t.Fatal("local pool did not keep working")
	}
}

// tracked is a PC with account A whose share is path and which remembers
// the share the way the real program does.
func tracked(t *testing.T, path string, init bool) *fixture {
	t.Helper()
	f := newFixture(t, []string{"A"}, nil)
	f.real["A"] = pct(1, 1)
	withShare(f, path, init)
	f.r.share.track(f.dir)
	return f
}

func mustCycle(t *testing.T, f *fixture) {
	t.Helper()
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A share that is emptied gets its pool file back from a PC that has synced
// with it before, whether the folder survived or not, and whether the share
// is given as the folder or as the file.
func TestShareFileThatIsGoneIsCreatedAgain(t *testing.T) {
	for _, form := range []string{"folder", "file"} {
		for _, wipe := range []string{"file", "folder"} {
			t.Run(form+" given, "+wipe+" deleted", func(t *testing.T) {
				shareDir := filepath.Join(t.TempDir(), "pool")
				os.Mkdir(shareDir, 0o700)
				file := filepath.Join(shareDir, poolFileName)
				path := shareDir
				if form == "file" {
					path = file
				}
				f := tracked(t, path, true)
				mustCycle(t, f)
				f.r.share.init = false
				mustCycle(t, f)

				if wipe == "file" {
					os.Remove(file)
				} else {
					os.RemoveAll(shareDir)
				}
				// The program was restarted in between: the memory is on disk.
				withShare(f, path, false)
				f.r.share.track(f.dir)
				mustCycle(t, f)
				data, err := os.ReadFile(file)
				if err != nil {
					entries, _ := os.ReadDir(filepath.Dir(shareDir))
					t.Fatalf("share file was not created again: %v; beside it: %v", err, entries)
				}
				if p, err := parsePool(data, "share"); err != nil || p.find(k("A")) < 0 {
					t.Fatalf("share file lacks the sign-in: %v %s", err, data)
				}
				if entries, _ := os.ReadDir(filepath.Dir(shareDir)); len(entries) != 1 {
					t.Fatalf("something was written beside the share folder: %v", entries)
				}
			})
		}
	}
}

// A PC that has never read the pool file from the share does not create it,
// and neither does one that read it from a different share.
func TestShareFileIsNotCreatedWhereItWasNeverSeen(t *testing.T) {
	empty := t.TempDir()
	f := tracked(t, empty, false)
	mustCycle(t, f)
	if entries, _ := os.ReadDir(empty); len(entries) != 0 {
		t.Fatalf("share folder was written to: %v", entries)
	}

	other := t.TempDir()
	withShare(f, other, true)
	f.r.share.track(f.dir)
	mustCycle(t, f)
	withShare(f, empty, false)
	f.r.share.track(f.dir)
	mustCycle(t, f)
	if entries, _ := os.ReadDir(empty); len(entries) != 0 {
		t.Fatalf("share folder was written to after syncing with another share: %v", entries)
	}
}

// An unmounted share leaves an empty folder on a local disk where the
// share was. Nothing is written there.
func TestShareFileIsNotCreatedOnAnotherFileSystem(t *testing.T) {
	const cifs, ext4 = 0xFF534D42, 0xEF53
	cases := []struct {
		name          string
		mounted, away fsID
		local         uint64 // device of this PC's own disk
		want          bool
	}{
		{"unmounted: another kind of file system", fsID{cifs, 50}, fsID{ext4, 1}, 1, false},
		{"unmounted: same kind, on the local disk", fsID{ext4, 50}, fsID{ext4, 1}, 1, false},
		{"mounted again with a new device number", fsID{cifs, 50}, fsID{cifs, 51}, 1, true},
		{"unchanged", fsID{cifs, 50}, fsID{cifs, 50}, 1, true},
	}
	defer func() { fsOf = statFS }()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shareDir := t.TempDir()
			now := c.mounted
			fsOf = func(dir string) (fsID, bool) {
				if strings.HasPrefix(dir, shareDir) {
					return now, true
				}
				return fsID{ext4, c.local}, true
			}
			f := tracked(t, shareDir, true)
			mustCycle(t, f)
			f.r.share.init = false
			os.Remove(filepath.Join(shareDir, poolFileName))
			now = c.away
			mustCycle(t, f)
			if _, err := os.Stat(filepath.Join(shareDir, poolFileName)); (err == nil) != c.want {
				t.Fatalf("share file created = %v, want %v", err == nil, c.want)
			}
		})
	}
}

// A dry run creates neither the file nor the folder.
func TestShareDryRunDoesNotCreateAgain(t *testing.T) {
	shareDir := filepath.Join(t.TempDir(), "pool")
	os.Mkdir(shareDir, 0o700)
	f := tracked(t, shareDir, true)
	mustCycle(t, f)
	os.RemoveAll(shareDir)
	f.r.share.init = false
	f.r.dryRun = true
	mustCycle(t, f)
	if _, err := os.Stat(shareDir); err == nil {
		t.Fatal("dry run created the share folder")
	}
}

func TestShareInitCreatesFileAndSecondMachinePullsIt(t *testing.T) {
	shareDir := t.TempDir()
	pc1 := newFixture(t, []string{"A"}, nil)
	pc1.real["A"] = pct(10, 10)
	withShare(pc1, shareDir, true)
	if err := pc1.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(shareDir, poolFileName)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("share file mode = %v", info.Mode().Perm())
	}

	pc2 := newFixture(t, []string{"B"}, nil)
	pc2.real["B"] = pct(20, 20)
	withShare(pc2, file, false) // the file path works as well as its folder
	if err := pc2.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	local2, _ := loadPool(pc2.dir)
	if local2.find(k("A")) < 0 || local2.find(k("B")) < 0 {
		t.Fatal("machine 2 did not receive account A")
	}
	if u := local2.Credentials[local2.find(k("A"))].Usage; u == nil || u.SessionPct != 10 {
		t.Fatalf("machine 2 did not receive A's usage: %+v", u)
	}
	if activeUUID(t, pc2.dir) != "B" {
		t.Fatal("receiving an account must not change the active one")
	}

	if err := pc1.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if local1, _ := loadPool(pc1.dir); local1.find(k("B")) < 0 {
		t.Fatal("machine 1 did not receive account B")
	}
}

// A share that cannot be used leaves claims as they are: the PC keeps its
// sign-in and goes on measuring, but does not rotate, because taking
// another sign-in needs the share's confirmation.
func TestShareUnreachableOrCorruptKeepsClaims(t *testing.T) {
	corrupt := filepath.Join(t.TempDir(), "pool.json")
	os.WriteFile(corrupt, []byte("{not json"), 0o600)
	for name, path := range map[string]string{
		"unmounted": filepath.Join(t.TempDir(), "not-mounted", "pool.json"),
		"corrupt":   corrupt,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, []string{"A", "B"}, nil)
			f.real["A"], f.real["B"] = pct(95, 0), pct(1, 1)
			withShare(f, path, true)
			if err := f.r.cycle(context.Background()); err == nil {
				t.Fatal("want an error: no rotation while the share is away")
			}
			if got := activeUUID(t, f.dir); got != "A" {
				t.Fatalf("active = %s, want A", got)
			}
			p, _ := loadPool(f.dir)
			if a, b := p.byID("id-A"), p.byID("id-B"); !a.heldBy(testPC) || b.Claim != nil || a.Usage == nil || a.Usage.SessionPct != 95 {
				t.Fatalf("claims or figures changed: A %+v %+v, B %+v", a.Claim, a.Usage, b.Claim)
			}
		})
	}
	if data, _ := os.ReadFile(corrupt); string(data) != "{not json" {
		t.Fatal("a corrupt share file must not be overwritten")
	}
}

// Only the holder changes a sign-in's tokens: whatever copy the share has,
// the credential file of the PC that holds the sign-in is never replaced by
// it, and the holder's copy becomes the newest one.
func TestShareCopyNeverReplacesTheHoldersCredentialFile(t *testing.T) {
	shareDir := t.TempDir()
	if err := savePool(shareDir, &Pool{Credentials: []*Entry{claimed(copyOf("A", 7, 7), testPC, claimActive)}}); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, []string{"A"}, nil)
	f.real["A"] = pct(1, 1)
	withShare(f, shareDir, false)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, _, err := readActive(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := accessToken(t, raw); got != "at-A-1" {
		t.Fatalf("active access token = %s, want this PC's own copy at-A-1", got)
	}
	remote, _ := loadPool(shareDir)
	if e := remote.byID("id-A"); accessToken(t, e.OAuth) != "at-A-1" || e.Rev != 8 {
		t.Fatalf("share holds %s at revision %d, want at-A-1 at 8", accessToken(t, e.OAuth), e.Rev)
	}
}

func TestShareOlderCopyDoesNotReplaceLocalOne(t *testing.T) {
	shareDir := t.TempDir()
	savePool(shareDir, &Pool{Credentials: []*Entry{claimed(copyOf("A", 3, 1), testPC, claimActive)}})
	f := newFixture(t, []string{"A"}, nil)
	f.real["A"] = pct(1, 1)
	if err := writeActive(f.dir, oauthV("A", 9)); err != nil { // Claude Code refreshed locally
		t.Fatal(err)
	}
	withShare(f, shareDir, false)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, _, _ := readActive(f.dir)
	if got := accessToken(t, raw); got != "at-A-9" {
		t.Fatalf("active access token = %s, want at-A-9", got)
	}
	remote, _ := loadPool(shareDir)
	if got := accessToken(t, remote.Credentials[0].OAuth); got != "at-A-9" {
		t.Fatalf("share holds %s, want the newer local copy at-A-9", got)
	}
	data, _ := os.ReadFile(filepath.Join(f.dir, activeFileName))
	var top map[string]json.RawMessage
	json.Unmarshal(data, &top)
	if string(top["otherKey"]) != `{"keep":true}` {
		t.Fatal("other keys of the credential file were lost")
	}
}

func TestShareDryRunWritesNothing(t *testing.T) {
	shareDir := t.TempDir()
	f := newFixture(t, []string{"A"}, nil)
	f.real["A"] = pct(1, 1)
	f.r.dryRun = true
	withShare(f, shareDir, true)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(shareDir); len(entries) != 0 {
		t.Fatalf("dry run wrote to the share: %v", entries)
	}
}

func TestShareHangingOperationTimesOutAndDoesNotPileUp(t *testing.T) {
	s := &share{timeout: 20 * time.Millisecond}
	release := make(chan struct{})
	start := time.Now()
	if err := s.do(func() error { <-release; return nil }); err == nil {
		t.Fatal("want timeout error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout did not cut the wait short")
	}
	ran := false
	if err := s.do(func() error { ran = true; return nil }); err == nil || ran {
		t.Fatal("a second operation must be refused while the first is still blocked")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for s.busy.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := s.do(func() error { return nil }); err != nil {
		t.Fatalf("share should be usable again: %v", err)
	}
}

func invalidSince(uuid string, at time.Time) *Entry {
	e := signIn(uuid)
	e.Invalid, e.InvalidReason, e.InvalidAt = true, "revoked", &at
	return e
}

func TestPurgeInvalidOlderThan60Days(t *testing.T) {
	day := 24 * time.Hour
	p := &Pool{Credentials: []*Entry{
		{AccountUUID: "valid-old", OAuth: oauth("valid-old"), CapturedAt: t0.Add(-400 * day)},
		invalidSince("invalid-61d", t0.Add(-61*day)),
		invalidSince("invalid-59d", t0.Add(-59*day)),
		{AccountUUID: "invalid-undated", OAuth: oauth("x"), Invalid: true},
	}}
	removed := p.purgeInvalid(t0, 60*day)
	if len(removed) != 1 || removed[0].key() != k("invalid-61d") || len(p.Credentials) != 3 {
		t.Fatalf("removed = %v, kept = %d", removed, len(p.Credentials))
	}
	if got := p.purgeInvalid(t0, 0); got != nil {
		t.Fatalf("maxAge 0 must disable purging, removed %v", got)
	}
}

func TestCyclePurgesLocallyWithoutShare(t *testing.T) {
	f := newFixture(t, []string{"A"}, nil)
	f.real["A"] = pct(1, 1)
	p, _ := loadPool(f.dir)
	p.Credentials = append(p.Credentials, invalidSince("old", t0.Add(-61*24*time.Hour)), invalidSince("recent", t0.Add(-24*time.Hour)))
	savePool(f.dir, p)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, _ = loadPool(f.dir)
	if p.find(k("old")) >= 0 || p.find(k("recent")) < 0 || p.find(k("A")) < 0 {
		t.Fatalf("after purge: old=%d recent=%d A=%d", p.find(k("old")), p.find(k("recent")), p.find(k("A")))
	}
}

func TestPurgeReachesShareAndIsNotBroughtBackByLaggingMachine(t *testing.T) {
	old := t0.Add(-61 * 24 * time.Hour)
	shareDir := t.TempDir()
	savePool(shareDir, &Pool{Credentials: []*Entry{invalidSince("old", old)}})

	pc1 := newFixture(t, []string{"A"}, nil)
	pc1.real["A"] = pct(1, 1)
	withShare(pc1, shareDir, false)
	if err := pc1.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	remote, _ := loadPool(shareDir)
	local, _ := loadPool(pc1.dir)
	if remote.find(k("old")) >= 0 || local.find(k("old")) >= 0 {
		t.Fatalf("old invalid entry survived: share=%d local=%d", remote.find(k("old")), local.find(k("old")))
	}
	if remote.find(k("A")) < 0 {
		t.Fatal("valid account missing on the share")
	}

	// A machine that was switched off still holds the entry locally.
	pc2 := newFixture(t, []string{"B"}, nil)
	pc2.real["B"] = pct(1, 1)
	p2, _ := loadPool(pc2.dir)
	p2.Credentials = append(p2.Credentials, invalidSince("old", old))
	savePool(pc2.dir, p2)
	withShare(pc2, shareDir, false)
	if err := pc2.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	remote, _ = loadPool(shareDir)
	local2, _ := loadPool(pc2.dir)
	if remote.find(k("old")) >= 0 || local2.find(k("old")) >= 0 {
		t.Fatal("lagging machine brought the purged entry back")
	}
	if remote.find(k("B")) < 0 {
		t.Fatal("lagging machine's own account did not reach the share")
	}
}

func lockFile(shareDir string) string { return filepath.Join(shareDir, poolFileName) + lockSuffix }

func TestShareLockIsExclusiveAndReleased(t *testing.T) {
	dir := t.TempDir()
	a, b := newShare(dir, false, time.Second), newShare(dir, false, time.Second)
	b.lockWait = 150 * time.Millisecond
	token, err := a.lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.lock(); !errors.Is(err, errLocked) {
		t.Fatalf("second lock: err = %v, want errLocked", err)
	}
	b.unlock("not-the-holder") // must not release someone else's lock
	if _, err := os.Stat(lockFile(dir)); err != nil {
		t.Fatal("lock was released by a non-holder")
	}
	a.unlock(token)
	if _, err := os.Stat(lockFile(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("lock file left behind after unlock")
	}
	if tok, err := b.lock(); err != nil {
		t.Fatalf("lock after release: %v", err)
	} else {
		b.unlock(tok)
	}
}

func TestShareStaleLockOfCrashedMachineIsBroken(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(lockFile(dir), []byte(`{"host":"dead-pc","token":"x"}`), 0o600)
	s := newShare(dir, false, time.Second)
	s.lockWait = time.Second

	fresh := newShare(dir, false, time.Second)
	fresh.lockWait = 100 * time.Millisecond
	if _, err := fresh.lock(); !errors.Is(err, errLocked) {
		t.Fatalf("a recent lock must be respected, err = %v", err)
	}

	past := time.Now().Add(-10 * time.Minute)
	os.Chtimes(lockFile(dir), past, past)
	token, err := s.lock()
	if err != nil {
		t.Fatalf("stale lock was not broken: %v", err)
	}
	s.unlock(token)
}

func TestShareWriteRefusedWithoutLock(t *testing.T) {
	dir := t.TempDir()
	savePool(dir, &Pool{})
	before, _ := os.ReadFile(filepath.Join(dir, poolFileName))
	s := newShare(dir, false, time.Second)
	other, _ := newShare(dir, false, time.Second).lock() // someone else holds it
	_ = other
	if err := s.write(&Pool{Credentials: []*Entry{signIn("A")}}, "expired-token"); err == nil {
		t.Fatal("write without holding the lock must fail")
	}
	after, _ := os.ReadFile(filepath.Join(dir, poolFileName))
	if !bytes.Equal(before, after) {
		t.Fatal("share file changed although the lock was not held")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".tmp-rotation-*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

// While another machine holds the share lock, nothing is pushed and no
// claim changes, so this machine stays on its sign-in; reading the share
// and measuring still work.
func TestShareHeldLockSkipsPushAndClaims(t *testing.T) {
	shareDir := t.TempDir()
	savePool(shareDir, &Pool{Credentials: []*Entry{signIn("Z")}})
	before, _ := os.ReadFile(filepath.Join(shareDir, poolFileName))
	if _, err := newShare(shareDir, false, time.Second).lock(); err != nil { // another machine is writing
		t.Fatal(err)
	}
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"], f.real["B"] = pct(95, 0), pct(1, 1)
	withShare(f, shareDir, false)
	f.r.share.lockWait = 100 * time.Millisecond
	if err := f.r.cycle(context.Background()); err == nil {
		t.Fatal("want an error: no rotation without the lock")
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A", got)
	}
	if local, _ := loadPool(f.dir); local.find(k("Z")) < 0 {
		t.Fatal("reading from the share should work while it is locked")
	}
	after, _ := os.ReadFile(filepath.Join(shareDir, poolFileName))
	if !bytes.Equal(before, after) {
		t.Fatal("share was written while another machine held the lock")
	}
}

// Many machines push a different account at the same moment. Without the
// lock, read-merge-write cycles interleave and accounts get lost.
//
// Set CLAUDE_ROTATE_TEST_SHARE_DIR to a folder on a real network share to run
// this against it; the test works in a temporary subfolder with made-up
// accounts and removes it afterwards.
func TestShareConcurrentMachinesLoseNothing(t *testing.T) {
	shareDir := t.TempDir()
	if real := os.Getenv("CLAUDE_ROTATE_TEST_SHARE_DIR"); real != "" {
		var err error
		if shareDir, err = os.MkdirTemp(real, "locktest-"); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(shareDir)
	}
	savePool(shareDir, &Pool{})
	const machines = 12
	var wg sync.WaitGroup
	for i := 0; i < machines; i++ {
		id := fmt.Sprintf("pc%02d", i)
		r := &rotator{now: func() time.Time { return t0 }, logf: func(string, ...any) {}, share: newShare(shareDir, false, 5*time.Second)}
		r.share.lockWait = 30 * time.Second
		local := &Pool{Credentials: []*Entry{signIn(id)}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.syncShare(local)
		}()
	}
	wg.Wait()
	remote, err := loadPool(shareDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(remote.Credentials) != machines {
		t.Fatalf("share holds %d accounts, want %d: an update was lost", len(remote.Credentials), machines)
	}
	if _, err := os.Stat(lockFile(shareDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("lock file left behind")
	}
}

// One account in two organizations is two accounts with separate limits:
// neither's sign-in may replace the other's, however new it is, and their
// figures stay apart.
func TestSameAccountInTwoOrganizationsStaysSeparate(t *testing.T) {
	inOrg := func(org string, v int) (json.RawMessage, oauthMeta) {
		raw := json.RawMessage(strings.Replace(string(oauthV("A", v)), `"organizationUuid":"org"`, `"organizationUuid":"`+org+`"`, 1))
		var m oauthMeta
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return raw, m
	}
	raw1, m1 := inOrg("org1", 1)
	raw2, m2 := inOrg("org2", 9)

	p := &Pool{}
	p.Credentials = append(p.Credentials, p.newSignIn(raw1, m1, t0))
	p.Credentials = append(p.Credentials, p.newSignIn(raw2, m2, t0))
	if flagged := p.checkEntries(t0); len(flagged) != 0 || len(p.accounts()) != 2 {
		t.Fatalf("flagged %d valid entries; %d accounts", len(flagged), len(p.accounts()))
	}
	p.setUsage(m2.key(), Usage{SessionPct: 95, MeasuredAt: t0})
	if p.accountUsage(m1.key()) != nil {
		t.Fatal("org2's figure was given to org1")
	}

	// The fast check must not hand org2's newer copy to a machine logged
	// in to org1.
	f := newFixture(t, []string{"B"}, nil)
	f.release(t)
	if err := writeActive(f.dir, raw1); err != nil {
		t.Fatal(err)
	}
	p.Credentials[0] = claimed(p.Credentials[0], testPC, claimActive)
	if err := savePool(f.dir, p); err != nil {
		t.Fatal(err)
	}
	if err := f.r.watch(); err != nil {
		t.Fatal(err)
	}
	if _, meta, _ := readActive(f.dir); meta.OrganizationUUID != "org1" || meta.AccessToken != "at-A-1" {
		t.Fatalf("active credential changed to %s / %s", meta.OrganizationUUID, meta.AccessToken)
	}
}

// Names learned on one machine reach the others, and a machine that has
// none does not wipe them.
func TestMergePoolsPassesNamesOn(t *testing.T) {
	n := signIn("A")
	n.EmailAddress, n.OrganizationName = "a@example.com", "Example GmbH"
	named := &Pool{Credentials: []*Entry{n}}
	plain := &Pool{Credentials: []*Entry{copyOf("A", 2, 2)}}
	mergePools(plain, named)
	if e := plain.Credentials[0]; e.EmailAddress != "a@example.com" || e.OrganizationName != "Example GmbH" {
		t.Fatalf("names not received: %+v", e)
	}
	mergePools(named, &Pool{Credentials: []*Entry{copyOf("A", 3, 3)}})
	if e := named.Credentials[0]; e.EmailAddress != "a@example.com" || e.OrganizationName != "Example GmbH" {
		t.Fatalf("names lost to a newer copy without them: %+v", e)
	}
}

// Two PCs that migrated a version 1 pool on their own can hold different
// copies of one account at the same revision. Then, as in version 1, a
// later /login replaces an earlier sign-in, however often the earlier one
// was renewed since: the end date of a sign-in is fixed when it is made.
func TestMergePoolsNewLoginBeatsRenewedOldSignIn(t *testing.T) {
	signIn := func(end, expires int64) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"accessToken":"at-%d-%d","refreshToken":"rt-%d-%d","expiresAt":%d,"refreshTokenExpiresAt":%d,"accountUuid":"A","organizationUuid":"org"}`,
			end, expires, end, expires, expires, end))
	}
	oldRenewed, newLogin := signIn(1000, 500), signIn(2000, 400)
	entry := func(raw json.RawMessage) *Entry { return &Entry{ID: "a", Rev: 1, AccountUUID: "A", OAuth: raw} }
	for _, order := range [][2]json.RawMessage{{oldRenewed, newLogin}, {newLogin, oldRenewed}} {
		dst := &Pool{Credentials: []*Entry{entry(order[0])}}
		mergePools(dst, &Pool{Credentials: []*Entry{entry(order[1])}})
		if !bytes.Equal(dst.Credentials[0].OAuth, newLogin) {
			t.Errorf("kept %s, want the new login", dst.Credentials[0].OAuth)
		}
	}
	// Within one sign-in the later renewal wins.
	dst := &Pool{Credentials: []*Entry{entry(signIn(1000, 500))}}
	mergePools(dst, &Pool{Credentials: []*Entry{entry(signIn(1000, 600))}})
	if !bytes.Equal(dst.Credentials[0].OAuth, signIn(1000, 600)) {
		t.Errorf("kept %s, want the later renewal", dst.Credentials[0].OAuth)
	}
}

// claimer is a rotator on PC pc with its own config directory, using the
// share in shareDir.
func claimer(t *testing.T, pc, shareDir string) *rotator {
	r := &rotator{dir: t.TempDir(), now: func() time.Time { return t0 }, logf: func(string, ...any) {},
		pcID: pc, pcName: pc, share: newShare(shareDir, false, 5*time.Second)}
	r.share.lockWait = 30 * time.Second
	r.share.lockRetry = time.Millisecond
	return r
}

// Two PCs ask for the last free sign-in at the same moment: the claim is a
// transaction under the share lock, so exactly one gets it and the other is
// told who holds it.
func TestClaimTwoTakersRaceForLastFreeSignIn(t *testing.T) {
	for round := 0; round < 20; round++ {
		shareDir := t.TempDir()
		savePool(shareDir, &Pool{Credentials: []*Entry{signIn("A")}})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		rs := []*rotator{claimer(t, "pc-1", shareDir), claimer(t, "pc-2", shareDir)}
		for i, r := range rs {
			local := &Pool{Credentials: []*Entry{signIn("A")}}
			wg.Add(1)
			go func(i int, r *rotator) {
				defer wg.Done()
				errs[i] = r.setClaim(local, "id-A", claimActive)
			}(i, r)
		}
		wg.Wait()
		remote, _ := loadPool(shareDir)
		e := remote.byID("id-A")
		won := 0
		for i, err := range errs {
			var held *heldError
			switch {
			case err == nil:
				won++
				if e.Claim == nil || e.Claim.PC != rs[i].pcID {
					t.Fatalf("round %d: %s won, but the share says %+v", round, rs[i].pcID, e.Claim)
				}
			case errors.As(err, &held):
			default:
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if won != 1 || e.ClaimRev != 1 {
			t.Fatalf("round %d: %d PCs got the sign-in (claim revision %d), want exactly 1", round, won, e.ClaimRev)
		}
	}
}

// A claim is only changed with the share's confirmation: with the share
// away, nothing changes, here or there.
func TestClaimWithShareAwayChangesNothing(t *testing.T) {
	r := claimer(t, "pc-1", filepath.Join(t.TempDir(), "gone"))
	r.share.lockWait = 0
	local := &Pool{Credentials: []*Entry{signIn("A")}}
	if err := r.setClaim(local, "id-A", claimActive); !errors.Is(err, errShareAway) {
		t.Fatalf("got %v, want errShareAway", err)
	}
	if e := local.byID("id-A"); e.Claim != nil || e.ClaimRev != 0 {
		t.Fatalf("the local pool changed: %+v", e)
	}
}

// Taking, changing and releasing a claim each raise the claim revision, so
// the latest change wins everywhere; a sign-in another PC holds or one that
// is invalid cannot be taken.
func TestSetClaim(t *testing.T) {
	shareDir := t.TempDir()
	b := claimed(signIn("B"), "pc-2", claimActive)
	bad := signIn("C")
	bad.markInvalid("dead", t0)
	savePool(shareDir, &Pool{Credentials: []*Entry{signIn("A"), b, bad}})
	r := claimer(t, "pc-1", shareDir)
	p := &Pool{}
	if err := r.setClaim(p, "id-A", claimActive); err != nil {
		t.Fatal(err)
	}
	if err := r.setClaim(p, "id-A", claimDraining); err != nil {
		t.Fatal(err)
	}
	if e := p.byID("id-A"); e.Claim.State != claimDraining || e.ClaimRev != 2 || !e.Claim.Since.Equal(t0) {
		t.Fatalf("after drain: %+v rev %d", e.Claim, e.ClaimRev)
	}
	if err := r.setClaim(p, "id-A", ""); err != nil {
		t.Fatal(err)
	}
	remote, _ := loadPool(shareDir)
	if e := remote.byID("id-A"); e.Claim != nil || e.ClaimRev != 3 {
		t.Fatalf("after release the share has %+v rev %d", e.Claim, e.ClaimRev)
	}
	var held *heldError
	if err := r.setClaim(p, "id-B", claimActive); !errors.As(err, &held) || held.claim.Name != "pc-2" {
		t.Fatalf("taking a held sign-in: %v", err)
	}
	if err := r.setClaim(p, "id-C", claimActive); err == nil {
		t.Fatal("an invalid sign-in was taken")
	}
	if err := r.setClaim(p, "id-X", claimActive); !errors.Is(err, errGone) {
		t.Fatalf("an unknown sign-in: %v", err)
	}
}

// -release removes claims on the share by PC name, by the start of a
// sign-in id or by the start of an account label, from any PC. It does not
// touch the PC's own pool; the PCs learn it from the share.
func TestReleaseMatching(t *testing.T) {
	shareDir := t.TempDir()
	a := claimed(signIn("A"), "alpha", claimActive)
	a.ID = "a1b2c3d4e5f6"
	b := claimed(signIn("Bee"), "beta", claimDraining)
	c := claimed(signIn("C"), "gamma", claimActive)
	savePool(shareDir, &Pool{Credentials: []*Entry{a, b, signIn("D"), c}})
	r := claimer(t, "pc-1", shareDir)
	for _, target := range []string{"alpha", "id-B", "C/"} {
		released, err := releaseMatching(r, target)
		if err != nil || len(released) != 1 {
			t.Fatalf("release %q: %v %v", target, released, err)
		}
	}
	if _, err := releaseMatching(r, "nobody"); err == nil {
		t.Fatal("a release that matches nothing should fail")
	}
	if _, err := releaseMatching(r, "a1b"); err == nil {
		t.Fatal("an id prefix shorter than 4 characters should not match")
	}
	remote, _ := loadPool(shareDir)
	for _, e := range remote.Credentials {
		if e.Claim != nil || (e.ID != "id-D" && e.ClaimRev != 2) {
			t.Fatalf("%s: claim %+v rev %d", e.ID, e.Claim, e.ClaimRev)
		}
	}
	if _, err := os.Stat(filepath.Join(r.dir, poolFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the PC's own pool was written")
	}
}

// Without a share, -release edits the local pool.
func TestReleaseMatchingWithoutShare(t *testing.T) {
	r := claimer(t, "pc-1", "")
	r.share = nil
	savePool(r.dir, &Pool{Credentials: []*Entry{claimed(signIn("A"), "pc-1", claimActive)}})
	if _, err := releaseMatching(r, "pc-1"); err != nil {
		t.Fatal(err)
	}
	p, _ := loadPool(r.dir)
	if p.Credentials[0].Claim != nil {
		t.Fatal("the claim is still there")
	}
}

// The share may be given as a folder or as a file; the version 2 file sits
// next to the version 1 file either way.
func TestShareFiles(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ path, v2, v1 string }{
		{dir, filepath.Join(dir, poolFileName), filepath.Join(dir, poolFileV1)},
		{"/s/pool.json", "/s/pool.v2.json", "/s/pool.json"},
		{"/s/pool.v2.json", "/s/pool.v2.json", "/s/pool.json"},
		{"/s/pool", "/s/pool.v2", "/s/pool"},
	} {
		v2, v1 := newShare(c.path, false, time.Second).files()
		if v2 != c.v2 || v1 != c.v1 {
			t.Errorf("%s: got %s, %s; want %s, %s", c.path, v2, v1, c.v2, c.v1)
		}
	}
}

// A share that has only the version 1 file gets a version 2 file at the
// first sync; the version 1 file stays as it was, for PCs not yet upgraded.
func TestShareVersion1IsMigrated(t *testing.T) {
	shareDir := t.TempDir()
	v1 := []byte(`{"version":1,"credentials":[{"accountUuid":"A","organizationUuid":"org","claudeAiOauth":` + string(oauth("A")) + `}]}`)
	if err := os.WriteFile(filepath.Join(shareDir, poolFileV1), v1, 0o600); err != nil {
		t.Fatal(err)
	}
	r := claimer(t, "pc-1", shareDir)
	local := &Pool{}
	r.syncShare(local)
	remote, err := loadPool(shareDir)
	if err != nil || len(remote.Credentials) != 1 || remote.Credentials[0].ID != migratedID(k("A")) {
		t.Fatalf("share version 2: %+v %v", remote, err)
	}
	if local.byID(migratedID(k("A"))) == nil {
		t.Fatal("the PC did not receive the migrated sign-in")
	}
	if data, _ := os.ReadFile(filepath.Join(shareDir, poolFileV1)); !bytes.Equal(data, v1) {
		t.Fatal("the version 1 file was changed")
	}
}

// -status lists every sign-in with its account, holder, state and usage,
// from the share when there is one; -release says what it released and
// warns that Claude must not run on the PC it was taken from.
func TestStatusAndReleaseCommands(t *testing.T) {
	shareDir := t.TempDir()
	a := claimed(signIn("A"), "alpha", claimActive)
	a.Usage = storedAt(12, 34, t0)
	savePool(shareDir, &Pool{Credentials: []*Entry{a, signIn("B")}})
	r := claimer(t, "pc-1", shareDir)
	var out strings.Builder
	if err := printStatus(&out, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SIGN-IN", "alpha", "active since", "5h 12% week 34%", "free", "not measured yet"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := runRelease(&out, r, "alpha"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "released sign-in") || !strings.Contains(out.String(), "must not be running on alpha") {
		t.Fatalf("release said:\n%s", out.String())
	}
}
