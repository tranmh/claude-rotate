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

func TestMergePools(t *testing.T) {
	inv := t0.Add(time.Hour)
	dst := &Pool{Credentials: []*Entry{
		{AccountUUID: "A", OAuth: oauthV("A", 1), Usage: storedAt(10, 10, t0)},
		{AccountUUID: "B", OAuth: oauthV("B", 5), Usage: storedAt(50, 50, t0.Add(time.Hour))},
		{AccountUUID: "C", OAuth: oauthV("C", 1), Invalid: true, InvalidReason: "revoked", InvalidAt: &inv},
		{AccountUUID: "D", OAuth: oauthV("D", 1)},
	}}
	src := &Pool{Credentials: []*Entry{
		{AccountUUID: "A", OAuth: oauthV("A", 2), Usage: storedAt(20, 20, t0.Add(time.Minute))}, // newer copy, newer usage
		{AccountUUID: "B", OAuth: oauthV("B", 4), Usage: storedAt(1, 1, t0)},                    // older copy, older usage
		{AccountUUID: "C", OAuth: oauthV("C", 2)},                                               // fresh login elsewhere
		{AccountUUID: "D", OAuth: oauthV("D", 1), Invalid: true, InvalidReason: "revoked", InvalidAt: &inv},
		{AccountUUID: "E", OAuth: oauthV("E", 1)},
		{AccountUUID: "", OAuth: oauthV("", 1)},
	}}
	added := mergePools(dst, src)
	if len(added) != 1 || added[0] != k("E") || len(dst.Credentials) != 5 {
		t.Fatalf("added = %v, total = %d", added, len(dst.Credentials))
	}
	a, b, c, d := dst.Credentials[0], dst.Credentials[1], dst.Credentials[2], dst.Credentials[3]
	if accessToken(t, a.OAuth) != "at-A-2" || a.Usage.SessionPct != 20 {
		t.Errorf("A: newer copy and usage should win: %s %+v", a.OAuth, a.Usage)
	}
	if accessToken(t, b.OAuth) != "at-B-5" || b.Usage.SessionPct != 50 {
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
		o := src.Credentials[src.find(e.key())]
		if accessToken(t, o.OAuth) != accessToken(t, e.OAuth) || o.Invalid != e.Invalid {
			t.Errorf("%s: sides differ after merging both ways", e.AccountUUID)
		}
	}
}

func TestMergeLaterSuccessfulMeasurementBeatsInvalidVerdict(t *testing.T) {
	inv := t0
	dst := &Pool{Credentials: []*Entry{{AccountUUID: "A", OAuth: oauth("A"), Usage: storedAt(1, 1, t0.Add(time.Minute))}}}
	src := &Pool{Credentials: []*Entry{{AccountUUID: "A", OAuth: oauth("A"), Invalid: true, InvalidAt: &inv}}}
	mergePools(dst, src)
	if dst.Credentials[0].Invalid {
		t.Fatal("a measurement after the verdict should keep the credential valid")
	}
	mergePools(src, dst)
	if src.Credentials[0].Invalid {
		t.Fatal("and should clear the verdict on the other side")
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

func TestShareUnreachableOrCorruptWorksStandalone(t *testing.T) {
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
			if err := f.r.cycle(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := activeUUID(t, f.dir); got != "B" {
				t.Fatalf("active = %s, want B: rotation must still work", got)
			}
		})
	}
	if data, _ := os.ReadFile(corrupt); string(data) != "{not json" {
		t.Fatal("a corrupt share file must not be overwritten")
	}
}

func TestShareNewerCopyOfActiveAccountReachesCredentialFile(t *testing.T) {
	shareDir := t.TempDir()
	if err := savePool(shareDir, &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: oauthV("A", 7)}}}); err != nil {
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
	if got := accessToken(t, raw); got != "at-A-7" {
		t.Fatalf("active access token = %s, want the newer copy at-A-7", got)
	}
	data, _ := os.ReadFile(filepath.Join(f.dir, activeFileName))
	var top map[string]json.RawMessage
	json.Unmarshal(data, &top)
	if string(top["otherKey"]) != `{"keep":true}` {
		t.Fatal("other keys of the credential file were lost")
	}
}

func TestShareOlderCopyDoesNotReplaceLocalOne(t *testing.T) {
	shareDir := t.TempDir()
	savePool(shareDir, &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: oauthV("A", 3)}}})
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
	return &Entry{AccountUUID: uuid, OAuth: oauth(uuid), Invalid: true, InvalidReason: "revoked", InvalidAt: &at}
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
	savePool(shareDir, &Pool{Version: 1, Credentials: []*Entry{invalidSince("old", old)}})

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
	savePool(dir, &Pool{Version: 1})
	before, _ := os.ReadFile(filepath.Join(dir, poolFileName))
	s := newShare(dir, false, time.Second)
	other, _ := newShare(dir, false, time.Second).lock() // someone else holds it
	_ = other
	if err := s.write(&Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: oauth("A")}}}, "expired-token"); err == nil {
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

func TestShareHeldLockSkipsPushButLocalStillWorks(t *testing.T) {
	shareDir := t.TempDir()
	savePool(shareDir, &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "Z", OAuth: oauth("Z")}}})
	before, _ := os.ReadFile(filepath.Join(shareDir, poolFileName))
	if _, err := newShare(shareDir, false, time.Second).lock(); err != nil { // another machine is writing
		t.Fatal(err)
	}
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"], f.real["B"] = pct(95, 0), pct(1, 1)
	withShare(f, shareDir, false)
	f.r.share.lockWait = 100 * time.Millisecond
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "B" {
		t.Fatalf("active = %s, want B: rotation must not depend on the share lock", got)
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
	savePool(shareDir, &Pool{Version: 1})
	const machines = 12
	var wg sync.WaitGroup
	for i := 0; i < machines; i++ {
		id := fmt.Sprintf("pc%02d", i)
		r := &rotator{now: func() time.Time { return t0 }, logf: func(string, ...any) {}, share: newShare(shareDir, false, 5*time.Second)}
		r.share.lockWait = 30 * time.Second
		local := &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: id, OAuth: oauth(id)}}}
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

// One account in two organizations is two credentials with separate limits:
// neither may replace the other, however new it is.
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

	p := &Pool{Version: 1}
	if !p.upsert(raw1, m1, t0) || !p.upsert(raw2, m2, t0) || len(p.Credentials) != 2 {
		t.Fatalf("upsert must keep both organizations, pool has %d", len(p.Credentials))
	}
	if flagged := p.checkEntries(t0); len(flagged) != 0 {
		t.Fatalf("flagged %d valid entries", len(flagged))
	}

	dst := &Pool{Version: 1}
	dst.upsert(raw1, m1, t0)
	src := &Pool{Version: 1}
	src.upsert(raw2, m2, t0)
	added := mergePools(dst, src)
	if len(added) != 1 || added[0] != m2.key() || len(dst.Credentials) != 2 {
		t.Fatalf("added = %v, total = %d", added, len(dst.Credentials))
	}
	if got := accessToken(t, dst.Credentials[dst.find(m1.key())].OAuth); got != "at-A-1" {
		t.Fatalf("org1 credential was replaced by %s", got)
	}

	// capture must not hand org2's newer copy to a machine logged in to org1.
	f := newFixture(t, []string{"B"}, nil)
	if err := writeActive(f.dir, raw1); err != nil {
		t.Fatal(err)
	}
	if err := savePool(f.dir, dst); err != nil {
		t.Fatal(err)
	}
	pool, _ := loadPool(f.dir)
	got, err := f.r.capture(pool)
	if err != nil || got != m1.key() {
		t.Fatalf("capture = %v, %v", got, err)
	}
	if _, meta, _ := readActive(f.dir); meta.OrganizationUUID != "org1" || meta.AccessToken != "at-A-1" {
		t.Fatalf("active credential changed to %s / %s", meta.OrganizationUUID, meta.AccessToken)
	}
}

// Names learned on one machine reach the others, and a machine that has
// none does not wipe them.
func TestMergePoolsPassesNamesOn(t *testing.T) {
	named := &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: oauth("A"), EmailAddress: "a@example.com", OrganizationName: "Example GmbH"}}}
	plain := &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: oauthV("A", 2)}}}
	mergePools(plain, named)
	if e := plain.Credentials[0]; e.EmailAddress != "a@example.com" || e.OrganizationName != "Example GmbH" {
		t.Fatalf("names not received: %+v", e)
	}
	mergePools(named, &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: oauthV("A", 3)}}})
	if e := named.Credentials[0]; e.EmailAddress != "a@example.com" || e.OrganizationName != "Example GmbH" {
		t.Fatalf("names lost to a newer copy without them: %+v", e)
	}
}

// A later /login replaces an earlier sign-in of the same account, however
// often the earlier one was renewed since. Found by the simulation: a PC
// that still held the old sign-in renewed it, its later access token expiry
// won, and the fresh /login was dropped everywhere.
func TestMergePoolsNewLoginBeatsRenewedOldSignIn(t *testing.T) {
	signIn := func(end, expires int64) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"accessToken":"at-%d-%d","refreshToken":"rt-%d-%d","expiresAt":%d,"refreshTokenExpiresAt":%d,"accountUuid":"A","organizationUuid":"org"}`,
			end, expires, end, expires, expires, end))
	}
	oldRenewed, newLogin := signIn(1000, 500), signIn(2000, 400)
	for _, order := range [][2]json.RawMessage{{oldRenewed, newLogin}, {newLogin, oldRenewed}} {
		dst := &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: order[0]}}}
		mergePools(dst, &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: order[1]}}})
		if !bytes.Equal(dst.Credentials[0].OAuth, newLogin) {
			t.Errorf("kept %s, want the new login", dst.Credentials[0].OAuth)
		}
	}
	// Within one sign-in the later renewal wins.
	dst := &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: signIn(1000, 500)}}}
	mergePools(dst, &Pool{Version: 1, Credentials: []*Entry{{AccountUUID: "A", OAuth: signIn(1000, 600)}}})
	if !bytes.Equal(dst.Credentials[0].OAuth, signIn(1000, 600)) {
		t.Errorf("kept %s, want the later renewal", dst.Credentials[0].OAuth)
	}
}
