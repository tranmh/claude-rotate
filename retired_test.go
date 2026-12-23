package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// retiredFixture has A active, B valid and a retired sign-in "old" of
// account B. The test of "old" answers with *outcome.
func retiredFixture(t *testing.T) (f *fixture, now *time.Time, outcome *error, tests *int) {
	f, now, _ = watchFixture(t, []string{"A", "B"})
	f.real["A"], f.real["B"] = pct(1, 1), pct(2, 2)
	f.r.parkAfter = -1 // A stays active, although Claude does not run
	p, _ := loadPool(f.dir)
	old := signIn("B")
	old.ID, old.OAuth = "old", oauthV("B", 2)
	old.markInvalid(reasonStaleDrain, t0.Add(-time.Hour))
	p.Credentials = append(p.Credentials, old)
	savePool(f.dir, p)
	outcome, tests = new(error), new(int)
	f.r.idleMeasure = func(_ context.Context, raw json.RawMessage) (Usage, json.RawMessage, error) {
		*tests++
		if *outcome != nil {
			return Usage{}, raw, *outcome
		}
		u := pct(3, 3)
		u.MeasuredAt = f.r.now()
		return u, oauthV("B", 3), nil
	}
	return f, now, outcome, tests
}

func (f *fixture) cycle(t *testing.T) {
	t.Helper()
	if err := f.r.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRetiredSignInThatWorksIsUsableAgain(t *testing.T) {
	f, _, _, tests := retiredFixture(t)
	f.cycle(t)
	e := f.entry(t, "old")
	if !e.usable() || string(compact(t, e.OAuth)) != string(compact(t, oauthV("B", 3))) {
		t.Fatalf("not usable with the renewed copy: %+v", e)
	}
	f.cycle(t)
	if *tests != 1 {
		t.Fatalf("tested %d times", *tests)
	}
}

func TestRetiredSignInThatIsRefusedIsDeletedAfterADay(t *testing.T) {
	f, now, outcome, tests := retiredFixture(t)
	*outcome = fmt.Errorf("%w: test", errSignedOut)
	f.cycle(t)
	if e := f.entry(t, "old"); !e.Invalid || e.InvalidReason != reasonRefused || e.Claim != nil {
		t.Fatalf("not refused: %+v", e)
	}
	*now = t0.Add(23 * time.Hour)
	f.cycle(t)
	if *tests != 1 || f.entry(t, "old") == nil {
		t.Fatalf("tested %d times, entry %v", *tests, f.entry(t, "old"))
	}
	// The test credentials last only a day, so the verdict is made older
	// instead of the clock later.
	p, _ := loadPool(f.dir)
	at := t0.Add(-2 * time.Hour)
	p.byID("old").InvalidAt = &at
	savePool(f.dir, p)
	f.cycle(t)
	if f.entry(t, "old") != nil || f.entry(t, "id-B") == nil {
		t.Fatal("want the refused sign-in deleted and the valid one kept")
	}
}

func TestInconclusiveTestOfRetiredSignInIsRepeatedHourly(t *testing.T) {
	f, now, outcome, tests := retiredFixture(t)
	*outcome = errTransient
	f.cycle(t)
	f.cycle(t)
	if e := f.entry(t, "old"); *tests != 1 || !e.retired() || e.Claim != nil {
		t.Fatalf("tested %d times, %+v", *tests, e)
	}
	*now, *outcome = t0.Add(time.Hour), nil
	f.cycle(t)
	if *tests != 2 || !f.entry(t, "old").usable() {
		t.Fatalf("tested %d times, %+v", *tests, f.entry(t, "old"))
	}
}

// Nothing is tested while another PC holds the sign-in, in a dry run, or
// when the active account could not be measured.
func TestRetiredSignInIsNotTested(t *testing.T) {
	for name, prepare := range map[string]func(f *fixture){
		"held": func(f *fixture) {
			p, _ := loadPool(f.dir)
			claimed(p.byID("old"), "other", claimDraining)
			savePool(f.dir, p)
		},
		"dry run":    func(f *fixture) { f.r.dryRun = true },
		"no witness": func(f *fixture) { delete(f.real, "A") },
	} {
		f, _, _, tests := retiredFixture(t)
		prepare(f)
		f.r.cycle(context.Background())
		if *tests != 0 || !f.entry(t, "old").retired() {
			t.Errorf("%s: tested %d times", name, *tests)
		}
	}
}

// The only sign-in of an account stays for the usual time: it shows that
// the account needs a /login.
func TestPurgeKeepsTheLastSignInOfAnAccount(t *testing.T) {
	day := 24 * time.Hour
	only, dead, valid, retired := signIn("A"), signIn("B"), signIn("B"), signIn("B")
	dead.ID, retired.ID = "dead", "retired"
	only.markInvalid(reasonRefused, t0)
	dead.markInvalid(reasonRefused, t0)
	retired.markInvalid(reasonStaleDrain, t0)
	p := &Pool{Credentials: []*Entry{only, dead, valid, retired}}
	if got := p.purgeInvalid(t0.Add(2*day), 0); got != nil {
		t.Fatalf("0 must disable deletion, deleted %v", got)
	}
	if got := p.purgeInvalid(t0.Add(2*day), 60*day); !slices.Equal(got, []*Entry{dead}) {
		t.Fatalf("deleted %v", got)
	}
}

// The verdict of the test reaches a PC that knows the sign-in as retired,
// whichever way the pools are merged, and that PC does not test it again.
func TestRefusedVerdictReachesOtherPCs(t *testing.T) {
	mk := func(reason string, at time.Time) *Pool {
		e := signIn("A")
		e.markInvalid(reason, at)
		return &Pool{Credentials: []*Entry{e}}
	}
	for i := 0; i < 2; i++ {
		a, b := mk(reasonStaleDrain, t0), mk(reasonRefused, t0.Add(time.Minute))
		if i == 1 {
			a, b = b, a
		}
		mergePools(a, b)
		if e := a.Credentials[0]; e.InvalidReason != reasonRefused || !e.InvalidAt.Equal(t0.Add(time.Minute)) {
			t.Errorf("order %d: %q at %v", i, e.InvalidReason, e.InvalidAt)
		}
	}

	share := t.TempDir()
	pc1, _, outcome, tests1 := retiredFixture(t)
	*outcome = fmt.Errorf("%w: test", errSignedOut)
	p, _ := loadPool(pc1.dir)
	savePool(share, p)
	withShare(pc1, filepath.Join(share, poolFileName), false)
	pc1.cycle(t)
	pc2, _, _, tests2 := retiredFixture(t)
	withShare(pc2, filepath.Join(share, poolFileName), false)
	pc2.cycle(t)
	if e := pc2.entry(t, "old"); *tests1 != 1 || *tests2 != 0 || e.InvalidReason != reasonRefused {
		t.Fatalf("tested %d and %d times, %+v", *tests1, *tests2, e)
	}
}

func compact(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(v)
	return out
}
