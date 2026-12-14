package main

import (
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
