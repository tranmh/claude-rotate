package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ask runs one fast check with a -switch request for account uuid and
// returns the answer.
func (f *fixture) ask(t *testing.T, uuid string) (string, error) {
	t.Helper()
	q := &switchRequest{ID: newID(), Account: uuid, Org: "org", At: f.r.now()}
	if err := writeSwitch(f.dir, q); err != nil {
		t.Fatal(err)
	}
	f.watch(t)
	return awaitSwitch(&strings.Builder{}, f.dir, q.ID, 0)
}

func (f *fixture) state(t *testing.T, id string) string {
	t.Helper()
	if c := f.entry(t, id).Claim; c != nil {
		return c.State
	}
	return "free"
}

func TestSwitchAndBackWhileClaudeRuns(t *testing.T) {
	f, _, pids := watchFixture(t, []string{"A", "B", "C"})
	*pids = []int{1}
	msg, err := f.ask(t, "C")
	if err != nil || !strings.Contains(msg, "switched to account C") {
		t.Fatalf("%q, %v", msg, err)
	}
	if activeUUID(t, f.dir) != "C" || f.state(t, "id-C") != claimActive || f.state(t, "id-A") != claimDraining {
		t.Fatal("C should be active and A drain")
	}
	if _, err := os.Stat(filepath.Join(f.dir, switchFileName)); !os.IsNotExist(err) {
		t.Fatal("the answer was not removed")
	}
	// A still drains here; its token is good, so it can be taken back.
	if _, err := f.ask(t, "A"); err != nil {
		t.Fatal(err)
	}
	if activeUUID(t, f.dir) != "A" || f.state(t, "id-A") != claimActive || f.state(t, "id-C") != claimDraining {
		t.Fatal("A should be active and C drain")
	}
	*pids = nil
	f.watch(t)
	if f.state(t, "id-C") != "free" || f.state(t, "id-A") != claimActive {
		t.Fatal("C should be free once Claude has exited")
	}
	if msg, err := f.ask(t, "A"); err != nil || !strings.Contains(msg, "already active") {
		t.Fatalf("%q, %v", msg, err)
	}
}

func TestSwitchRefusesDrainingWithExpiredToken(t *testing.T) {
	f, now, pids := watchFixture(t, []string{"A", "B"})
	*pids = []int{1}
	if _, err := f.ask(t, "B"); err != nil {
		t.Fatal(err)
	}
	*now = t0.Add(9 * time.Hour)
	if _, err := f.ask(t, "A"); err == nil || !strings.Contains(err.Error(), "expired access token") {
		t.Fatalf("got %v", err)
	}
	if activeUUID(t, f.dir) != "B" {
		t.Fatal("a refused switch changed the account")
	}
}

// A parked PC gets the account and keeps it for the usual ten minutes.
func TestSwitchWhileParked(t *testing.T) {
	f, now, _ := watchFixture(t, []string{"A", "B"})
	f.watch(t)
	*now = t0.Add(time.Hour)
	f.watch(t)
	if !f.fileEmpty(t) {
		t.Fatal("not parked")
	}
	if _, err := f.ask(t, "B"); err != nil {
		t.Fatal(err)
	}
	f.watch(t)
	if f.fileEmpty(t) || activeUUID(t, f.dir) != "B" {
		t.Fatal("B was given back at once")
	}
}

func TestSwitchRefusals(t *testing.T) {
	f, _, _ := watchFixture(t, []string{"A", "B", "C"})
	p, _ := loadPool(f.dir)
	claimed(p.byID("id-B"), "other", claimActive)
	p.byID("id-C").markInvalid("bad", t0)
	savePool(f.dir, p)
	for uuid, want := range map[string]string{"B": "held by other", "C": "invalid: bad"} {
		if _, err := f.ask(t, uuid); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", uuid, err, want)
		}
	}
	// A request left over from long ago is dropped.
	writeSwitch(f.dir, &switchRequest{ID: "x", Account: "B", Org: "org", At: t0.Add(-time.Hour)})
	f.watch(t)
	if _, err := readSwitch(f.dir); !os.IsNotExist(err) {
		t.Errorf("stale request kept: %v", err)
	}
	if activeUUID(t, f.dir) != "A" {
		t.Error("the account changed")
	}
}

// With the share away nobody takes a sign-in, not even when asked.
func TestSwitchWithShareAway(t *testing.T) {
	f, _, _ := watchFixture(t, []string{"A", "B"})
	withShare(f, filepath.Join(t.TempDir(), "gone", poolFileName), false)
	if _, err := f.ask(t, "B"); err == nil {
		t.Fatal("switched without the share")
	}
	if activeUUID(t, f.dir) != "A" {
		t.Fatal("the account changed")
	}
}

func TestFindAccountAndList(t *testing.T) {
	a, b, b2, c := signIn("81230000-a"), signIn("bbbb"), signIn("bbbb"), signIn("cccc")
	b2.ID = "second"
	a.EmailAddress, a.OrganizationName = "jane@example.com", "Group"
	c.EmailAddress, c.OrganizationName = "jane@example.com", "Press Works"
	claimed(b, "other", claimActive)
	claimed(a, testPC, claimActive)
	claimed(c, "other", claimActive)
	p := &Pool{Credentials: []*Entry{a, b, b2, c}}
	for target, want := range map[string]string{
		"1": "81230000-a", "2": "bbbb", "3": "cccc", "8123": "81230000-a",
		"GROUP": "81230000-a", "jane press": "cccc", "bbbb/org": "bbbb",
		"0": "", "4": "", "-1": "", "jane": "", "nobody": "", " ": "",
	} {
		k, err := findAccount(p, target)
		if k.Account != want || (err == nil) != (want != "") {
			t.Errorf("%q: got %q, %v; want %q", target, k.Account, err, want)
		}
	}
	r := &rotator{pcID: testPC, now: func() time.Time { return t0 }}
	var out strings.Builder
	if err := printAccounts(&out, r, p); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want one line per account:\n%s", out.String())
	}
	for i, want := range []string{"STATE", "active on this PC", "available", "not available: sign-in id-cccc is held by other"} {
		if !strings.HasSuffix(strings.TrimSpace(lines[i]), want) && !strings.Contains(lines[i], "  "+want) {
			t.Errorf("line %d lacks %q: %s", i, want, lines[i])
		}
	}
}

// An account with several sign-ins says which one is in which state.
func TestListNamesEachSignIn(t *testing.T) {
	retired, held := signIn("A"), signIn("A")
	retired.ID, held.ID = "b36721966dc677f4", "dcc418ff169c9cae"
	retired.markInvalid(reasonStaleDrain, t0)
	claimed(held, "other", claimActive)
	p := &Pool{Credentials: []*Entry{retired, held}}
	e, state := p.pick(held.key(), testPC, t0)
	want := "not available: sign-in dcc418ff is held by other (active); sign-in b3672196 is retired until it has been tested (see -status)"
	if e != nil || state != want {
		t.Errorf("got %v, %q; want %q", e, state, want)
	}
}
