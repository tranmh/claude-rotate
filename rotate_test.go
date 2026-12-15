package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func oauth(uuid string) json.RawMessage { return oauthV(uuid, 1) }

// oauthV is copy number v of an account's credential: a later refresh or login.
func oauthV(uuid string, v int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"accessToken":"at-%s-%d","refreshToken":"rt-%s-%d","expiresAt":%d,"refreshTokenExpiresAt":%d,"scopes":["a"],"subscriptionType":"max","accountUuid":%q,"organizationUuid":"org","futureField":{"x":1}}`,
		uuid, v, uuid, v, v, t0.Add(24*time.Hour).UnixMilli(), uuid))
}

// k is the pool key of test account uuid; every test credential is in "org".
func k(uuid string) acctKey { return acctKey{uuid, "org"} }

func activeUUID(t *testing.T, dir string) string {
	t.Helper()
	_, meta, err := readActive(dir)
	if err != nil {
		t.Fatal(err)
	}
	return meta.AccountUUID
}

type fixture struct {
	dir   string
	r     *rotator
	real  map[string]Usage // what a measurement of each account returns
	warns []string
	calls int
}

// newFixture makes a config dir whose active account is the first uuid and
// whose pool holds all of them, with the given stored usage (nil = never measured).
func newFixture(t *testing.T, uuids []string, stored map[string]*Usage) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), real: map[string]Usage{}}
	if err := os.WriteFile(filepath.Join(f.dir, activeFileName),
		[]byte(`{"claudeAiOauth":`+string(oauth(uuids[0]))+`,"otherKey":{"keep":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &Pool{Version: 1}
	for _, id := range uuids {
		p.Credentials = append(p.Credentials, &Entry{AccountUUID: id, OAuth: oauth(id), Usage: stored[id]})
	}
	if err := savePool(f.dir, p); err != nil {
		t.Fatal(err)
	}
	f.r = &rotator{
		dir:        f.dir,
		purgeAfter: 60 * 24 * time.Hour,
		threshold:  90,
		now:        func() time.Time { return t0 },
		logf:       t.Logf,
		warn:       func(msg string) { f.warns = append(f.warns, msg) },
		measure: func(context.Context) (Usage, error) {
			f.calls++
			u, ok := f.real[activeUUID(t, f.dir)]
			if !ok {
				return u, errors.New("no usage configured")
			}
			u.MeasuredAt = t0
			return u, nil
		},
	}
	return f
}

func pct(s, w int) Usage { return Usage{SessionPct: s, WeekPct: w} }

func storedAt(s, w int, at time.Time) *Usage {
	return &Usage{SessionPct: s, WeekPct: w, MeasuredAt: at}
}

func TestCycleBelowThresholdKeepsAccount(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(50, 89)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A", got)
	}
	p, _ := loadPool(f.dir)
	if u := p.Credentials[0].Usage; u == nil || u.WeekPct != 89 {
		t.Fatalf("usage of A not stored: %+v", u)
	}
	if len(f.warns) != 0 {
		t.Fatalf("unexpected warning: %v", f.warns)
	}
}

func TestCycleSwitchesOnSessionOrWeek(t *testing.T) {
	for name, a := range map[string]Usage{"session": pct(90, 10), "week": pct(10, 95)} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, []string{"A", "B"}, nil)
			f.real["A"], f.real["B"] = a, pct(10, 10)
			if err := f.r.cycle(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := activeUUID(t, f.dir); got != "B" {
				t.Fatalf("active = %s, want B", got)
			}
		})
	}
}

func TestCycleSkipsCandidateThatTurnsOutFull(t *testing.T) {
	f := newFixture(t, []string{"A", "B", "C"}, nil)
	f.real["A"], f.real["B"], f.real["C"] = pct(95, 10), pct(92, 10), pct(5, 5)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "C" {
		t.Fatalf("active = %s, want C", got)
	}
	if len(f.warns) != 0 {
		t.Fatalf("unexpected warning: %v", f.warns)
	}
}

func TestCycleSkipsStoredFullAndWrapsAround(t *testing.T) {
	// Active is B (first in list given to fixture), order in pool: B, C, A.
	f := newFixture(t, []string{"B", "C", "A"}, map[string]*Usage{"C": storedAt(99, 20, t0.Add(-time.Hour))})
	f.real["B"], f.real["A"] = pct(91, 0), pct(1, 1)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A", got)
	}
	if f.calls != 2 { // B and A; C was never activated
		t.Fatalf("measure calls = %d, want 2", f.calls)
	}
}

func TestCycleStaleFigureIsEligibleAgain(t *testing.T) {
	// B's 5-hour figure is 6 hours old, so it has reset; its week figure is fine.
	f := newFixture(t, []string{"A", "B"}, map[string]*Usage{"B": storedAt(100, 30, t0.Add(-6*time.Hour))})
	f.real["A"], f.real["B"] = pct(95, 0), pct(3, 30)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "B" {
		t.Fatalf("active = %s, want B", got)
	}
}

func TestCycleAllExhaustedPicksLowestAndWarnsOncePerHour(t *testing.T) {
	recent := t0.Add(-10 * time.Minute)
	f := newFixture(t, []string{"A", "B", "C"}, map[string]*Usage{
		"B": storedAt(95, 20, recent), "C": storedAt(20, 91, recent)})
	f.real["A"], f.real["C"] = pct(99, 0), pct(20, 91)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "C" {
		t.Fatalf("active = %s, want C (lowest)", got)
	}
	if len(f.warns) != 1 {
		t.Fatalf("warnings = %d, want 1", len(f.warns))
	}
	// Next cycle, still exhausted: stays on C, no second warning within the hour.
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "C" {
		t.Fatalf("active = %s, want C", got)
	}
	if len(f.warns) != 1 {
		t.Fatalf("warnings = %d, want still 1", len(f.warns))
	}
}

func TestCycleSingleAccountExhaustedWarns(t *testing.T) {
	f := newFixture(t, []string{"A"}, nil)
	f.real["A"] = pct(100, 100)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if activeUUID(t, f.dir) != "A" || len(f.warns) != 1 {
		t.Fatalf("active = %s, warnings = %d", activeUUID(t, f.dir), len(f.warns))
	}
}

func TestCycleMeasureFailureDoesNotSwitch(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil) // no usage configured -> measure fails
	if err := f.r.cycle(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A", got)
	}
}

func TestCycleDryRunWritesNothing(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(95, 0)
	f.r.dryRun = true
	before, _ := os.ReadFile(filepath.Join(f.dir, poolFileName))
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(f.dir, poolFileName))
	if activeUUID(t, f.dir) != "A" || string(before) != string(after) {
		t.Fatal("dry run changed files")
	}
}

func TestCycleCapturesNewLogin(t *testing.T) {
	f := newFixture(t, []string{"A"}, nil)
	f.real["Z"] = pct(1, 1)
	if err := writeActive(f.dir, oauth("Z")); err != nil { // user ran /login as Z
		t.Fatal(err)
	}
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, _ := loadPool(f.dir)
	if len(p.Credentials) != 2 || p.find(k("Z")) != 1 {
		t.Fatalf("pool = %d entries, Z at %d", len(p.Credentials), p.find(k("Z")))
	}
}

func TestCycleMarksFailingCandidateInvalidAndMovesOn(t *testing.T) {
	// B is held but revoked: measuring it fails. C works.
	f := newFixture(t, []string{"A", "B", "C"}, nil)
	f.real["A"], f.real["C"] = pct(95, 0), pct(5, 5)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "C" {
		t.Fatalf("active = %s, want C", got)
	}
	p, _ := loadPool(f.dir)
	if b := p.Credentials[1]; !b.Invalid || b.InvalidReason == "" {
		t.Fatalf("B not marked invalid: %+v", b)
	}
	// Later C fills up too: B must still not be used, even though it scores 0.
	f.calls = 0
	f.real["C"], f.real["A"] = pct(99, 0), pct(95, 0)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A (least used valid)", got)
	}
	if f.calls != 1 {
		t.Fatalf("measure calls = %d, want 1 (B and fresh-full A never activated for measuring)", f.calls)
	}
	if len(f.warns) != 1 {
		t.Fatalf("warnings = %d, want 1", len(f.warns))
	}
}

func TestCycleOnlyInvalidCandidateFallsBackToOriginal(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(95, 0) // B fails to measure
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A restored", got)
	}
	if len(f.warns) != 1 {
		t.Fatalf("warnings = %d, want 1", len(f.warns))
	}
}

func TestCycleStructurallyInvalidEntryIsNeverActivated(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	p, _ := loadPool(f.dir)
	p.Credentials[1].OAuth = json.RawMessage(`{"accessToken":"a","refreshToken":"r","accountUuid":"B","refreshTokenExpiresAt":1}`)
	savePool(f.dir, p)
	f.real["A"], f.real["B"] = pct(95, 0), pct(0, 0)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A", got)
	}
	if f.calls != 1 {
		t.Fatalf("measure calls = %d, want 1", f.calls)
	}
	p, _ = loadPool(f.dir)
	if len(p.Credentials) != 2 || !p.Credentials[1].Invalid {
		t.Fatal("B should be kept in the pool and marked invalid")
	}
}

func TestCycleTransientFailureSwitchesBackWithoutMarking(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(95, 0)
	inner := f.r.measure
	f.r.measure = func(ctx context.Context) (Usage, error) {
		if activeUUID(t, f.dir) == "B" {
			return Usage{}, fmt.Errorf("timed out: %w", errTransient)
		}
		return inner(ctx)
	}
	if err := f.r.cycle(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A restored", got)
	}
	p, _ := loadPool(f.dir)
	if p.Credentials[1].Invalid {
		t.Fatal("B must not be marked invalid after a transient failure")
	}
}

func TestCycleReloginMakesAccountValidAgain(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	p, _ := loadPool(f.dir)
	p.Credentials[1].markInvalid("revoked", t0)
	savePool(f.dir, p)
	f.real["B"] = pct(1, 1)
	if err := writeActive(f.dir, oauth("B")); err != nil { // user ran /login as B
		t.Fatal(err)
	}
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, _ = loadPool(f.dir)
	if p.Credentials[1].Invalid {
		t.Fatal("B should be valid again after a fresh capture")
	}
}

// A machine with no usable active credential gets the least-used valid pool entry.
func TestCycleBootstrapsLoggedOutMachine(t *testing.T) {
	write := func(content string) func(string) error {
		return func(dir string) error {
			return os.WriteFile(filepath.Join(dir, activeFileName), []byte(content), 0o600)
		}
	}
	expired := fmt.Sprintf(`{"accessToken":"a","refreshToken":"r","expiresAt":1,"refreshTokenExpiresAt":%d,"accountUuid":"X","organizationUuid":"org"}`, t0.Add(-time.Hour).UnixMilli())
	for name, logout := range map[string]func(dir string) error{
		"no file":               func(dir string) error { return os.Remove(filepath.Join(dir, activeFileName)) },
		"empty file":            write(" \n"),
		"no key":                write(`{"otherKey":{"keep":true}}`),
		"null key":              write(`{"claudeAiOauth":null,"otherKey":{"keep":true}}`),
		"empty credential":      write(`{"claudeAiOauth":{},"otherKey":{"keep":true}}`),
		"tokens blanked":        write(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","accountUuid":"A"},"otherKey":{"keep":true}}`),
		"expired refresh token": write(`{"claudeAiOauth":` + expired + `,"otherKey":{"keep":true}}`),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, []string{"A", "B", "C"}, map[string]*Usage{"A": storedAt(50, 50, t0), "B": storedAt(5, 5, t0), "C": storedAt(20, 20, t0)})
			p, _ := loadPool(f.dir)
			p.Credentials = append(p.Credentials, invalidSince("bad", t0)) // unmeasured, but must not be chosen
			savePool(f.dir, p)
			if err := logout(f.dir); err != nil {
				t.Fatal(err)
			}
			f.real["B"] = pct(6, 6)
			if err := f.r.cycle(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := activeUUID(t, f.dir); got != "B" {
				t.Fatalf("active = %s, want B", got)
			}
			path := filepath.Join(f.dir, activeFileName)
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("active file mode = %v, %v", info.Mode().Perm(), err)
			}
			// Other keys of an existing file survive.
			if data, _ := os.ReadFile(path); name != "no file" && name != "empty file" && !bytes.Contains(data, []byte(`"otherKey":{"keep":true}`)) {
				t.Fatalf("otherKey lost: %s", data)
			}
			p, _ = loadPool(f.dir)
			if u := p.Credentials[p.find(k("B"))].Usage; u == nil || u.SessionPct != 6 {
				t.Fatalf("B was not measured after the login: %+v", u)
			}
			if p.find(k("X")) >= 0 {
				t.Fatal("the unusable active credential was captured into the pool")
			}
			// The next cycle is an ordinary one.
			if err := f.r.cycle(context.Background()); err != nil || activeUUID(t, f.dir) != "B" {
				t.Fatalf("second cycle: %v", err)
			}
		})
	}
}

// With nothing usable in the pool, or in a dry run, nothing is written.
func TestCycleLoggedOutWithoutUsableCredential(t *testing.T) {
	f := newFixture(t, []string{"A"}, nil)
	p, _ := loadPool(f.dir)
	p.Credentials = []*Entry{invalidSince("bad", t0)}
	savePool(f.dir, p)
	os.Remove(filepath.Join(f.dir, activeFileName))
	if err := f.r.cycle(context.Background()); !errors.Is(err, errNoActive) {
		t.Fatalf("err = %v, want errNoActive", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, activeFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("active file must not be created: %v", err)
	}

	f = newFixture(t, []string{"A"}, nil)
	os.Remove(filepath.Join(f.dir, activeFileName))
	f.r.dryRun = true
	if err := f.r.cycle(context.Background()); !errors.Is(err, errNoActive) {
		t.Fatalf("dry run err = %v, want errNoActive", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, activeFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run created the active file: %v", err)
	}
	if f.calls != 0 {
		t.Fatalf("measured %d times without a credential", f.calls)
	}
}

// A credential file that cannot be parsed is left alone: its content is unknown.
func TestCycleLeavesCorruptActiveFileAlone(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	path := filepath.Join(f.dir, activeFileName)
	os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessTok`), 0o600)
	err := f.r.cycle(context.Background())
	if err == nil || errors.Is(err, errNoActive) {
		t.Fatalf("err = %v, want a parse error", err)
	}
	if data, _ := os.ReadFile(path); string(data) != `{"claudeAiOauth":{"accessTok` {
		t.Fatalf("corrupt file was changed: %s", data)
	}
}

// A fresh machine takes its login from the share: share -> pool -> credential file.
func TestCycleBootstrapsFromShare(t *testing.T) {
	shareDir := t.TempDir()
	savePool(shareDir, &Pool{Version: 1, Credentials: []*Entry{
		{AccountUUID: "A", OAuth: oauth("A"), Usage: storedAt(40, 40, t0.Add(-time.Minute))},
		{AccountUUID: "B", OAuth: oauth("B"), Usage: storedAt(10, 10, t0.Add(-time.Minute))},
	}})
	f := newFixture(t, []string{"Z"}, nil)
	os.Remove(filepath.Join(f.dir, activeFileName))
	os.Remove(filepath.Join(f.dir, poolFileName))
	f.r.share = newShare(shareDir, false, time.Second)
	f.real["B"] = pct(11, 11)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "B" {
		t.Fatalf("active = %s, want B", got)
	}
	local, _ := loadPool(f.dir)
	remote, _ := loadPool(shareDir)
	if len(local.Credentials) != 2 || remote.Credentials[remote.find(k("B"))].Usage.SessionPct != 11 {
		t.Fatalf("local has %d entries; share usage of B not updated", len(local.Credentials))
	}

	// Share unreachable and nothing local: stay logged out, without error noise beyond errNoActive.
	g := newFixture(t, []string{"Z"}, nil)
	os.Remove(filepath.Join(g.dir, activeFileName))
	os.Remove(filepath.Join(g.dir, poolFileName))
	g.r.share = newShare(filepath.Join(t.TempDir(), "missing"), false, time.Second)
	if err := g.r.cycle(context.Background()); !errors.Is(err, errNoActive) {
		t.Fatalf("err = %v, want errNoActive", err)
	}
}

// If the credential the machine was logged in with does not work, the cycle
// fails and the machine keeps it; the pool entry is not condemned on that
// evidence alone, because an outage looks the same.
func TestBootstrapKeepsCredentialWhenMeasurementFails(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, map[string]*Usage{"A": storedAt(50, 50, t0)})
	os.Remove(filepath.Join(f.dir, activeFileName))
	// f.real has no entry for B, so measuring it fails.
	if err := f.r.cycle(context.Background()); !errors.Is(err, errMeasure) {
		t.Fatalf("err = %v, want errMeasure", err)
	}
	if got := activeUUID(t, f.dir); got != "B" {
		t.Fatalf("active = %s, want B", got)
	}
	if p, _ := loadPool(f.dir); p.Credentials[p.find(k("B"))].Invalid {
		t.Fatal("B was marked invalid")
	}
}

// Every cycle logs the last-known usage of all accounts on one line.
func TestCycleLogsUsageOfAllAccounts(t *testing.T) {
	f := newFixture(t, []string{"A", "B", "C"}, map[string]*Usage{
		"A": storedAt(1, 1, t0.Add(-time.Hour)),
		"B": storedAt(40, 60, t0.Add(-90*time.Minute)),
	})
	p, _ := loadPool(f.dir)
	p.Credentials = append(p.Credentials, invalidSince("bad", t0.Add(-3*24*time.Hour)))
	p.Credentials[3].Usage = storedAt(100, 100, t0.Add(-3*24*time.Hour))
	savePool(f.dir, p)
	var lines []string
	f.r.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	f.real["A"] = pct(12, 34)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "usage: A/org 5h 12% week 34% (now) active | B/org 5h 40% week 60% (1h ago) | C/org not measured yet | bad/org 5h 100% week 100% (3d ago) invalid"
	if got := lines[len(lines)-1]; got != want {
		t.Fatalf("last log line:\n got %q\nwant %q", got, want)
	}

	// Also when the cycle fails, with the figures known so far.
	lines = nil
	delete(f.real, "A")
	if err := f.r.cycle(context.Background()); err == nil {
		t.Fatal("cycle should fail without a measurement")
	}
	if got := lines[len(lines)-1]; got != want {
		t.Fatalf("after a failed cycle:\n got %q\nwant %q", got, want)
	}
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "now", 59 * time.Second: "now", time.Minute: "1m ago", 59 * time.Minute: "59m ago",
		time.Hour: "1h ago", 47 * time.Hour: "47h ago", 48 * time.Hour: "2d ago", 10 * 24 * time.Hour: "10d ago",
	} {
		if got := ago(d); got != want {
			t.Errorf("ago(%s) = %q, want %q", d, got, want)
		}
	}
}

// A switch must clear Claude Code's memory of the previous account, or the
// next `/usage` reports that account's figures for the new one.
func TestCycleSwitchClearsAccountState(t *testing.T) {
	const state = `{"oauthAccount":{"accountUuid":"A"},"cachedUsageUtilization":{"accountUuid":"A"},"numStartups":7}`
	hasAccount := func(f *fixture) bool {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(f.dir, stateFileName))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte(`"numStartups"`)) {
			t.Fatalf("other state was lost: %s", data)
		}
		return bytes.Contains(data, []byte("oauthAccount")) || bytes.Contains(data, []byte("cachedUsageUtilization"))
	}
	for _, tc := range []struct {
		name    string
		usageA  int
		cleared bool
	}{{"no switch", 10, false}, {"switch", 95, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, []string{"A", "B"}, nil)
			if err := os.WriteFile(filepath.Join(f.dir, stateFileName), []byte(state), 0o600); err != nil {
				t.Fatal(err)
			}
			f.real["A"] = Usage{SessionPct: tc.usageA}
			f.real["B"] = Usage{SessionPct: 5}
			// The CLI must find the state already cleared when it measures B.
			inner := f.r.measure
			f.r.measure = func(ctx context.Context) (Usage, error) {
				if activeUUID(t, f.dir) == "B" && hasAccount(f) {
					t.Error("B was measured with A's account state still in place")
				}
				return inner(ctx)
			}
			if err := f.r.cycle(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := hasAccount(f); got == tc.cleared {
				t.Errorf("account state present = %v, want %v", got, !tc.cleared)
			}
		})
	}
}

// idleFixture is a fixture whose idle measurement returns f.real for the
// credential it is handed and records which accounts were asked for.
func idleFixture(t *testing.T, uuids []string, stored map[string]*Usage) (*fixture, *[]string) {
	t.Helper()
	f := newFixture(t, uuids, stored)
	var asked []string
	f.r.idleEvery = time.Hour
	f.r.idleMeasure = func(_ context.Context, raw json.RawMessage) (Usage, json.RawMessage, error) {
		var m oauthMeta
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		asked = append(asked, m.AccountUUID)
		u, ok := f.real[m.AccountUUID]
		if !ok {
			return u, raw, errors.New("no usage configured")
		}
		u.MeasuredAt = t0
		return u, raw, nil
	}
	return f, &asked
}

func TestCycleMeasuresOnlyAccountsNobodyMeasured(t *testing.T) {
	f, asked := idleFixture(t, []string{"A", "B", "C", "D", "E"}, map[string]*Usage{
		"B": {SessionPct: 50, MeasuredAt: t0.Add(-10 * time.Minute)}, // fresh, e.g. from another PC
		"C": {SessionPct: 50, MeasuredAt: t0.Add(-2 * time.Hour)},    // stale
		// D was never measured; E is invalid.
	})
	p, _ := loadPool(f.dir)
	p.Credentials[4].markInvalid("rejected", t0)
	if err := savePool(f.dir, p); err != nil {
		t.Fatal(err)
	}
	f.real["A"] = pct(10, 10)
	f.real["C"] = pct(7, 8)
	f.real["D"] = pct(3, 4)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(*asked); got != "[C D]" {
		t.Fatalf("measured %s, want [C D]", got)
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A untouched", got)
	}
	p, _ = loadPool(f.dir)
	if u := p.Credentials[1].Usage; u.SessionPct != 50 {
		t.Errorf("B's fresh figure was replaced: %+v", u)
	}
	if u := p.Credentials[2].Usage; u.SessionPct != 7 || u.WeekPct != 8 || !u.MeasuredAt.Equal(t0) {
		t.Errorf("C = %+v, want 7/8 measured now", u)
	}
	if u := p.Credentials[3].Usage; u == nil || u.SessionPct != 3 {
		t.Errorf("D = %+v, want 3/4", u)
	}

	// Within the hour nothing is measured again.
	*asked = nil
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 0 {
		t.Fatalf("measured %v again within the hour", *asked)
	}
}

func TestIdleFailureIsNotRepeatedEveryCycleAndMarksNothing(t *testing.T) {
	f, asked := idleFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(10, 10) // B has no figure configured: its check fails
	now := t0
	f.r.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if err := f.r.cycle(context.Background()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(5 * time.Minute)
	}
	if got := fmt.Sprint(*asked); got != "[B]" {
		t.Fatalf("attempts = %s, want one", got)
	}
	p, _ := loadPool(f.dir)
	if p.Credentials[1].Invalid || p.Credentials[1].Usage != nil {
		t.Fatalf("a failed check changed B: %+v", p.Credentials[1])
	}
	now = t0.Add(61 * time.Minute)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(*asked); got != "[B B]" {
		t.Fatalf("attempts = %s, want a second one after an hour", got)
	}
}

// The CLI renews an expired access token while it measures; the renewed copy
// must reach the pool, also when the measurement itself failed.
func TestIdleMeasurementKeepsRenewedCredential(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f := newFixture(t, []string{"A", "B"}, nil)
		f.real["A"] = pct(10, 10)
		f.r.idleEvery = time.Hour
		f.r.idleMeasure = func(context.Context, json.RawMessage) (Usage, json.RawMessage, error) {
			if fail {
				return Usage{}, oauthV("B", 2), fmt.Errorf("429: %w", errTransient)
			}
			return Usage{SessionPct: 1, MeasuredAt: t0}, oauthV("B", 2), nil
		}
		if err := f.r.cycle(context.Background()); err != nil {
			t.Fatal(err)
		}
		p, _ := loadPool(f.dir)
		if tokenOf(t, p.Credentials[1]) != "at-B-2" {
			t.Errorf("fail=%v: pool still holds the old copy of B", fail)
		}
		if (p.Credentials[1].Usage == nil) != fail {
			t.Errorf("fail=%v: usage = %+v", fail, p.Credentials[1].Usage)
		}
	}
}

// A credential the CLI hands back for a different account is not stored.
func TestIdleMeasurementIgnoresForeignCredential(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(10, 10)
	f.r.idleEvery = time.Hour
	f.r.idleMeasure = func(context.Context, json.RawMessage) (Usage, json.RawMessage, error) {
		return Usage{SessionPct: 1, MeasuredAt: t0}, oauthV("Z", 2), nil
	}
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, _ := loadPool(f.dir)
	if len(p.Credentials) != 2 || tokenOf(t, p.Credentials[1]) != "at-B-1" {
		t.Fatalf("pool changed: %d entries", len(p.Credentials))
	}
}

// A full account rotates to an idle one on the strength of the figure just measured.
func TestCycleRotationUsesFreshIdleFigures(t *testing.T) {
	f, _ := idleFixture(t, []string{"A", "B", "C"}, map[string]*Usage{
		"B": {SessionPct: 10, MeasuredAt: t0.Add(-2 * time.Hour)}, // looked free two hours ago
	})
	f.real["A"] = pct(95, 0)
	f.real["B"] = pct(97, 0) // is full by now
	f.real["C"] = pct(5, 0)
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "C" {
		t.Fatalf("active = %s, want C", got)
	}
	if f.calls != 2 { // A, then C; B was never switched in
		t.Fatalf("active measurements = %d, want 2", f.calls)
	}
}

func TestDryRunMeasuresNoIdleAccount(t *testing.T) {
	f, asked := idleFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(10, 10)
	f.r.dryRun = true
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 0 {
		t.Fatalf("dry run measured %v", *asked)
	}
}

// tokenOf returns the access token stored in a pool entry.
func tokenOf(t *testing.T, e *Entry) string {
	t.Helper()
	var m oauthMeta
	if err := json.Unmarshal(e.OAuth, &m); err != nil {
		t.Fatal(err)
	}
	return m.AccessToken
}

// An idle account the CLI cannot sign in with is marked invalid; one whose
// sign-in was renewed in the same run, or whose check failed otherwise, is not.
func TestIdleSignedOutMarksInvalid(t *testing.T) {
	signedOut := fmt.Errorf("%w: no figures", errSignedOut)
	for _, tc := range []struct {
		name    string
		after   json.RawMessage
		err     error
		invalid bool
	}{
		{"signed out", oauth("B"), signedOut, true},
		{"signed out, no credential read back", nil, signedOut, true},
		{"signed out but renewed", oauthV("B", 2), signedOut, false},
		{"other failure", oauth("B"), errors.New("exit status 1"), false},
		{"transient", oauth("B"), fmt.Errorf("429: %w", errTransient), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, []string{"A", "B"}, nil)
			f.real["A"] = pct(10, 0)
			f.r.idleEvery = time.Hour
			f.r.idleMeasure = func(context.Context, json.RawMessage) (Usage, json.RawMessage, error) {
				return Usage{}, tc.after, tc.err
			}
			if err := f.r.cycle(context.Background()); err != nil {
				t.Fatal(err)
			}
			p, _ := loadPool(f.dir)
			if p.Credentials[1].Invalid != tc.invalid {
				t.Fatalf("invalid = %v, want %v", p.Credentials[1].Invalid, tc.invalid)
			}
		})
	}
}

// A full account does not rotate to an idle one that was just found signed out.
func TestCycleDoesNotSwitchToIdleAccountFoundSignedOut(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(95, 0)
	f.real["B"] = pct(1, 0)
	f.r.idleEvery = time.Hour
	f.r.idleMeasure = func(_ context.Context, raw json.RawMessage) (Usage, json.RawMessage, error) {
		return Usage{}, raw, fmt.Errorf("%w: no figures", errSignedOut)
	}
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, f.dir); got != "A" {
		t.Fatalf("active = %s, want A", got)
	}
	if f.calls != 1 || len(f.warns) != 1 {
		t.Fatalf("active measurements = %d, warnings = %d; want 1 and 1", f.calls, len(f.warns))
	}
}

// The log names accounts by e-mail address and organization, and the names
// are stored in the pool for the other machines.
func TestCycleLogsAndStoresAccountNames(t *testing.T) {
	f := newFixture(t, []string{"A", "B"}, nil)
	f.real["A"] = pct(10, 20)
	state := `{"oauthAccount":{"accountUuid":"A","emailAddress":"a@example.com","organizationUuid":"org","organizationName":"Example GmbH"},"knownAccounts":{"B":{"emailAddress":"b@example.com","organizations":{}}}}`
	if err := os.WriteFile(filepath.Join(f.dir, stateFileName), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	f.r.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "usage: A/org (a@example.com, Example GmbH) 5h 10% week 20% (now) active | B/org (b@example.com, Example GmbH) not measured yet"
	if got := lines[len(lines)-1]; got != want {
		t.Errorf("usage line:\n got %q\nwant %q", got, want)
	}
	p, _ := loadPool(f.dir)
	if e := p.Credentials[1]; e.EmailAddress != "b@example.com" || e.OrganizationName != "Example GmbH" {
		t.Errorf("names not stored in the pool: %+v", e)
	}
}
