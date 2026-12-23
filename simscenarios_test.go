package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"claude-rotate/e2e/sim"
)

const day = 24 * time.Hour

// 1. Nothing to do: every PC on its own account, below the threshold.
func TestSimSteadyStateDoesNotSwitch(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 3))
	w.setup()
	w.onMinute = func(m int) {
		if m%30 == 0 { // 2% every half hour: 20% per 5-hour window
			for _, p := range w.pcs {
				if err := p.work(2, 0); err != nil {
					w.find("%s cannot work: %v", p.name(), err)
				}
			}
			w.checkNow()
		}
	}
	w.run(2 * day)
	if strings.Contains(w.logs(), "switched to") {
		w.find("a PC switched accounts although every account was below the threshold")
	}
	for i, p := range w.pcs {
		if p.active() != w.keys[i] {
			w.find("%s is on %s, expected to stay on %s", p.name(), p.active(), w.keys[i])
		}
	}
	w.settle()
}

// 2. The bug of 2026-12-15: after a switch the new account was recorded
// with the previous account's figures.
func TestSimSwitchRecordsTheNewAccountsOwnFigures(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(1, 3))
	w.setup()
	p := w.pcs[0]
	start := p.active()
	w.fill(start, 96)
	w.within("switch away from the full account", 15*time.Minute, func() string {
		if p.active() == start {
			return p.name() + " is still on " + start
		}
		return ""
	})
	w.checkNow()
	// And with every account full: it tries them one after the other.
	for _, k := range w.keys {
		w.fill(k, 97)
	}
	w.run(20 * time.Minute)
	w.checkNow()
	w.settle()
}

// 3. Everything full: the least-used free account is used and a warning is
// sent, at most once an hour per PC. Two PCs cannot both be on it.
func TestSimAllAccountsFullWarns(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 3))
	w.setup()
	for i, k := range w.keys {
		w.fill(k, 92+2*i) // keys[0] is the least used, and free after setup
	}
	w.run(3 * time.Hour)
	on := 0
	for _, p := range w.pcs {
		if n := len(p.warnings()); n < 1 || n > 4 {
			w.find("%s sent %d warnings in 3 hours of everything being full, want 1 to 4", p.name(), n)
		}
		if p.active() == w.keys[0] {
			on++
		}
	}
	if on != 1 {
		w.find("%d PCs are on the least-used account %s, want 1", on, w.keys[0])
	}
	w.checkNow()
}

// 4. One PC is switched off for a night while it holds a sign-in. Nobody
// takes or measures that sign-in meanwhile (a claim ends only when its
// holder gives it back), and the PC goes on with it when it returns.
func TestSimShutdownAndReturn(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 2))
	w.setup()
	p1, p2 := w.pcs[1], w.pcs[2]
	theirs := p1.active()
	p1.powerOff()
	w.fill(theirs, 40)
	w.run(14 * time.Hour) // longer than an access token lives
	if p2.active() == theirs {
		w.find("pc02 took %s, which the switched-off pc01 holds", theirs)
	}
	for _, p := range []*simPC{w.pcs[0], p2} {
		if e := poolGet(p.pool(), theirs); e != nil && e.Usage != nil && e.Usage.SessionPct == 40 {
			w.find("%s measured %s, which the switched-off pc01 holds", p.name(), theirs)
		}
	}
	p1.boot()
	p1.startClaude()
	if p1.active() != theirs {
		w.find("pc01 is on %q after returning, want its own %s", p1.active(), theirs)
	}
	if err := p1.work(1, 0); err != nil {
		w.find("pc01 cannot work on returning: %v", err)
	}
	w.settle()
}

// 5. /logout ends a sign-in: the account is marked invalid on every PC, and
// a new /login makes it usable again on every PC.
func TestSimLogoutThenLogin(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 4))
	w.setup()
	p := w.pcs[1]
	gone := p.active()
	p.logout()
	w.within("the PC logs itself in again from the pool", 15*time.Minute, func() string {
		if a := p.active(); a == "" || a == gone {
			return fmt.Sprintf("pc01 is on %q", a)
		}
		return ""
	})
	w.within("the logged-out account is marked invalid everywhere", 3*time.Hour, func() string {
		for _, q := range w.pcs {
			if e := poolGet(q.pool(), gone); e == nil || !e.Invalid {
				return q.name() + " does not have " + gone + " as invalid"
			}
		}
		return ""
	})
	w.pcs[2].login(gone)
	w.within("the account has a valid sign-in everywhere after a new login", time.Hour, func() string {
		for _, q := range w.pcs {
			if poolValid(q.pool(), gone) == nil {
				return q.name() + " has no valid sign-in of " + gone
			}
		}
		return ""
	})
	w.settle()
}

// 6. A new PC needs the share but no login of its own: all sign-ins were
// made on the first PC, and the others take free ones from the pool when
// Claude starts on them.
func TestSimNewPCLogsInFromShare(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 3))
	w.loginOn = func(int) *simPC { return w.pcs[0] }
	w.setup()
	for _, p := range w.pcs {
		if err := p.work(1, 0); err != nil {
			w.find("%s cannot work: %v", p.name(), err)
		}
	}
	w.settle()
}

// 7. The share is away for hours and comes back. The PCs keep their
// sign-ins and go on working; nobody takes, gives back or rotates, because
// that needs the share's confirmation. Once it is back, the full PC
// rotates.
func TestSimShareOutage(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 4))
	w.setup()
	away := w.share + ".away"
	if err := os.Rename(w.share, away); err != nil {
		t.Fatal(err)
	}
	before := map[*simPC]string{}
	for _, p := range w.pcs {
		before[p] = p.active()
	}
	w.fill(before[w.pcs[0]], 95)
	w.onMinute = func(m int) {
		if m%20 == 0 {
			for _, p := range w.pcs {
				if err := p.work(2, 0); err != nil && p != w.pcs[0] {
					w.find("%s cannot work while the share is away: %v", p.name(), err)
				}
			}
		}
	}
	w.run(12 * time.Hour)
	for _, p := range w.pcs {
		if p.active() != before[p] {
			w.find("%s changed from %s to %s while the share was away", p.name(), before[p], p.active())
		}
	}
	if _, err := os.Stat(w.share); err == nil {
		w.find("a PC created the share folder itself while the share was away")
	}
	if err := os.Rename(away, w.share); err != nil {
		t.Fatal(err)
	}
	w.onMinute = nil
	w.fill(before[w.pcs[0]], 95) // its five hours have ended meanwhile
	w.within("the full PC rotates once the share is back", 15*time.Minute, func() string {
		if a := w.pcs[0].active(); a == before[w.pcs[0]] {
			return "pc00 is still on " + a
		}
		return ""
	})
	w.pcs[0].restartClaude() // the user notices the limit and restarts Claude
	w.settle()
}

// 7b. The share is emptied once a week, folder and all, as a file server
// that cleans up does: the PCs create the pool file again by themselves,
// nobody loses a sign-in, and rotation goes on.
func TestSimShareWipedEveryWeek(t *testing.T) {
	t.Parallel()
	o := simDefaults(3, 4)
	o.track = true
	w := newSimWorld(t, o)
	w.setup()
	w.onMinute = func(m int) { // Claude is in use, so it keeps its sign-in renewed
		if m%20 == 0 {
			for _, p := range w.pcs {
				p.workOrRestart(1, 0)
			}
		}
	}
	for week := 0; week < 3; week++ {
		before := len(w.sharePool().Credentials)
		if err := os.RemoveAll(w.share); err != nil {
			t.Fatal(err)
		}
		if week == 1 { // the folder itself survives this time
			os.Mkdir(w.share, 0o700)
		}
		w.within("the share file is back with every sign-in", 2*time.Minute, func() string {
			if pl := w.sharePool(); pl == nil {
				return "no share file"
			} else if len(pl.Credentials) != before {
				return fmt.Sprintf("%d of %d sign-ins on the share", len(pl.Credentials), before)
			}
			return ""
		})
		if n := strings.Count(w.logs(), "creating it again"); n < week+1 {
			w.find("week %d: the share file came back, but no PC logged that it created it again", week)
		}
		full := w.pcs[0].active()
		w.fill(full, 95)
		w.within("the full PC rotates after the wipe", 15*time.Minute, func() string {
			if a := w.pcs[0].active(); a == full {
				return "pc00 is still on " + a
			}
			return ""
		})
		w.pcs[0].restartClaude()
		w.run(7 * 24 * time.Hour)
	}
	w.onMinute = nil
	w.settle()
}

// 8. The usage service answers 429 for hours: nobody is marked invalid,
// and everything recovers.
func TestSimRateLimitedForHours(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 3))
	w.setup()
	w.view(func(sw *sim.World) { sw.Config.Force429 = true })
	w.fill(w.pcs[0].active(), 95)
	w.run(3 * time.Hour)
	for _, p := range w.pcs {
		for _, e := range p.pool().Credentials {
			if e.Invalid {
				w.find("429: %s marked %s invalid: %s", p.name(), simKey(e), e.InvalidReason)
			}
		}
	}
	w.view(func(sw *sim.World) { sw.Config.Force429 = false })
	w.settle()
}

// 9. A usage service that refuses more than 8 reads in 10 minutes per
// account, with five PCs on one account: figures stay true and nobody is
// marked invalid.
func TestSimRateLimitByLoad(t *testing.T) {
	t.Parallel()
	o := simDefaults(5, 1)
	o.cfg.RateMax, o.cfg.RateWindowMs = 8, 10*60_000
	w := newSimWorld(t, o)
	w.setup()
	w.onMinute = func(m int) {
		if m%15 == 0 {
			w.pcs[m/15%5].work(1, 0)
			w.checkNow()
		}
	}
	w.run(day)
	for _, p := range w.pcs {
		for _, e := range p.pool().Credentials {
			if e.Invalid {
				w.find("%s marked %s invalid under load: %s", p.name(), simKey(e), e.InvalidReason)
			}
		}
	}
	w.settle()
}

// 10. More PCs than sign-ins for days: four PCs, one sign-in. It is with
// one PC at a time. Users close Claude now and then; a PC that has not run
// Claude for ten minutes gives the sign-in back and another PC with Claude
// open takes it. It survives three days of renewals on changing PCs.
func TestSimManyPCsOneAccount(t *testing.T) {
	t.Parallel()
	for _, concurrent := range []bool{false, true} {
		o := simDefaults(4, 1)
		o.concurrent, o.herd = concurrent, concurrent
		w := newSimWorld(t, o)
		w.setup()
		holders := map[string]bool{}
		w.onMinute = func(m int) {
			if m%10 == 0 {
				for _, p := range w.pcs {
					p.work(0, 0)
				}
			}
			if m%180 == 0 { // the holder's user goes home for an hour
				for _, p := range w.pcs {
					if p.active() != "" {
						holders[p.name()] = true
						p.closeClaude()
					}
				}
			}
			if m%180 == 60 {
				for _, p := range w.pcs {
					if !p.claudeOpen() {
						p.startClaude()
					}
				}
			}
		}
		w.run(3 * day)
		w.onMinute = nil
		if len(holders) < 2 {
			w.find("concurrent=%v: the sign-in never moved to another PC: %v", concurrent, holders)
		}
		working := 0
		for _, p := range w.pcs {
			if p.work(0, 0) == nil {
				working++
			}
		}
		if working != 1 {
			w.find("concurrent=%v: %d PCs can work after three days, want exactly 1", concurrent, working)
		}
		w.settle()
	}
}

// 11. One account in two organizations: two entries, two sets of figures.
func TestSimOneAccountTwoOrganizations(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 4)) // keys[2] and keys[3] share an account id
	w.setup()
	a, b := w.keys[2], w.keys[3]
	if strings.Split(a, "/")[0] != strings.Split(b, "/")[0] {
		t.Fatalf("test setup: %s and %s should share an account id", a, b)
	}
	w.pcs[0].login(a)
	w.pcs[1].login(b)
	w.run(10 * time.Minute)
	w.fill(a, 95) // pc00 must leave a; b must not inherit the 95%
	w.onMinute = func(m int) {
		if m%10 == 0 {
			w.pcs[1].work(2, 0)
			w.checkNow()
		}
	}
	w.run(2 * time.Hour)
	if w.pcs[1].active() != b {
		w.find("pc01 left %s although only %s, in the other organization, was full", b, a)
	}
	if w.pcs[0].active() == a {
		w.find("pc00 stayed on the full %s", a)
	}
	w.settle()
}

// 12. What a power loss leaves behind is cleaned up: a share lock nobody
// holds, a measuring directory with a credential in it, temp files.
func TestSimLeftoversOfACrash(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 3))
	w.setup()
	old := time.Now().Add(-10 * time.Minute)
	lock := filepath.Join(w.share, poolFileName+lockSuffix)
	os.WriteFile(lock, []byte(`{"host":"dead","pid":1,"token":"gone"}`), 0o600)
	os.Chtimes(lock, old, old)
	for _, p := range w.pcs {
		d := filepath.Join(p.dir, ".rotation-measure-123")
		os.Mkdir(d, 0o700)
		os.WriteFile(filepath.Join(d, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"secret"}}`), 0o600)
		os.WriteFile(filepath.Join(p.dir, ".tmp-rotation-456"), []byte("half a pool file"), 0o600)
	}
	stale, recent := filepath.Join(w.share, ".tmp-rotation-789"), filepath.Join(w.share, ".tmp-rotation-000")
	os.WriteFile(stale, []byte("half a pool file"), 0o600)
	os.Chtimes(stale, old.Add(-2*time.Hour), old.Add(-2*time.Hour))
	os.WriteFile(recent, []byte("another PC is writing this right now"), 0o600)
	w.fill(w.pcs[0].active(), 50) // something for the share to pass on
	w.run(30 * time.Minute)
	if _, err := os.Stat(recent); err != nil {
		w.find("a temp file another PC had just written on the share was deleted")
	}
	os.Remove(recent)
	w.settle()
}

// 13. A full account's 5-hour window ends: it is used again.
func TestSimWindowResetMakesAccountUsableAgain(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(1, 2))
	w.setup()
	p := w.pcs[0]
	first := p.active()
	w.fill(first, 95)
	w.within("switch to the second account", 15*time.Minute, func() string {
		if p.active() == first {
			return "still on " + first
		}
		return ""
	})
	second := p.active()
	// An open window keeps the first account's sign-in until it is closed.
	p.restartClaude()
	w.run(5*time.Hour + 10*time.Minute) // the first account's window ends
	if s, _ := w.truth(first); s != 0 {
		t.Fatalf("test setup: %s should have reset, is at %d%%", first, s)
	}
	w.fill(second, 95)
	w.within("switch back to the first account", 15*time.Minute, func() string {
		if p.active() != first {
			return "pc00 is on " + p.active() + " although " + first + " is free again"
		}
		return ""
	})
	w.settle()
}

// 14. The weekly limit triggers a switch like the 5-hour one, and the
// account comes back after its week.
func TestSimWeeklyLimit(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(1, 2))
	w.setup()
	p := w.pcs[0]
	first := p.active()
	w.onMinute = func(m int) {
		if m%30 == 0 {
			p.workOrRestart(0, 0) // the user is there; Claude renews its sign-in
		}
	}
	w.view(func(sw *sim.World) { sw.SetUsage(sw.Accounts[first], 5, 93) })
	w.within("switch away at 93% of the week", 15*time.Minute, func() string {
		if p.active() == first {
			return "still on " + first
		}
		return ""
	})
	second := p.active()
	p.restartClaude() // an open window keeps the first account's sign-in until it is closed
	w.run(2 * day)
	w.fill(second, 91) // full too, but less so than the first one's week
	w.run(30 * time.Minute)
	if p.active() != second {
		w.find("pc00 went back to %s, which is at 93%% of its week, instead of staying on %s at 91%%", first, second)
	}
	w.run(6 * day) // the first account's week ends
	w.fill(second, 95)
	w.within("back on the first account after its week ended", 15*time.Minute, func() string {
		if p.active() != first {
			return "pc00 is on " + p.active()
		}
		return ""
	})
	w.settle()
}

// 15. A sign-in runs out after about a month: the account is marked
// invalid, a /login revives it, and without one it is deleted after 60 days,
// on every PC and on the share.
func TestSimSignInExpiryAndPurge(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 3))
	w.setup()
	kept, dropped := w.keys[0], w.keys[2]
	w.run(31 * day)
	for _, p := range w.pcs {
		for _, k := range w.keys {
			if e := poolGet(p.pool(), k); e == nil || !e.Invalid {
				w.find("%s: %s is not marked invalid a day after its sign-in ran out", p.name(), k)
			}
		}
	}
	w.pcs[0].login(kept)
	w.pcs[1].login(w.keys[1])
	w.within("a new login revives the account everywhere", time.Hour, func() string {
		for _, p := range w.pcs {
			if poolValid(p.pool(), kept) == nil {
				return p.name() + " has no valid sign-in of " + kept
			}
		}
		return ""
	})
	for d := 0; d < 62; d += 20 { // keep the two used accounts signed in
		w.run(20 * day)
		w.pcs[0].login(kept)
		w.pcs[1].login(w.keys[1])
	}
	w.run(2 * day)
	for _, p := range w.pcs {
		if poolGet(p.pool(), dropped) != nil {
			w.find("%s still holds %s, which has been invalid for more than 60 days", p.name(), dropped)
		}
	}
	if poolGet(w.sharePool(), dropped) != nil {
		w.find("the share still holds %s, which has been invalid for more than 60 days", dropped)
	}
	w.settle()
}

// 16. The purpose of it all: users who work all day are not stopped by a
// limit for long while another account is free.
func TestSimBusyUsersAreNotBlocked(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 6))
	w.setup()
	blockedFor := make([]int, len(w.pcs)) // consecutive minutes
	worst := 0
	w.onMinute = func(m int) {
		for i, p := range w.pcs {
			if m%3 != i%3 {
				continue
			}
			err := p.workOrRestart(3, 0) // 100% in 100 minutes
			if err == nil {
				blockedFor[i] = 0
				continue
			}
			// Only an account with a sign-in that no other PC holds
			// could have helped.
			free := false
			held := w.heldElsewhere(p)
			w.view(func(sw *sim.World) {
				for _, k := range w.keys {
					if a := sw.Accounts[k]; a.Session < 90 && a.Week < 90 && !held[k] {
						free = true
					}
				}
			})
			if !free {
				blockedFor[i] = 0
				continue
			}
			blockedFor[i] += 3
			if blockedFor[i] > worst && blockedFor[i] > 15 && os.Getenv("SIM_DEBUG") != "" {
				w.view(func(sw *sim.World) {
					t.Logf("%s %s blocked %d min on %s", w.clock.Now().Format("01-02 15:04"), p.name(), blockedFor[i], p.active())
					pl := p.pool()
					for _, k := range w.keys {
						e, u := poolGet(pl, k), pl.accountUsage(poolGet(pl, k).key())
						if u == nil {
							u = &Usage{}
						}
						t.Logf("   %s truth %d/%d  believed %d/%d measured %s invalid=%v claim=%+v", k, sw.Accounts[k].Session, sw.Accounts[k].Week, u.SessionPct, u.WeekPct, u.MeasuredAt.Format("15:04"), e.Invalid, e.Claim)
					}
				})
			}
			worst = max(worst, blockedFor[i])
		}
		if m%60 == 0 {
			w.checkNow()
		}
	}
	w.run(2 * day)
	t.Logf("longest time a user was stopped while an account was free: %d minutes", worst)
	// Known limit: an idle account is measured once an hour, so a PC can
	// believe for up to an hour that an account is full after its window
	// has reset. SIM_KNOWN=1 holds the rotator to 15 minutes instead.
	limit := 70
	if knownLimits() {
		limit = 15
	}
	if worst > limit {
		w.find("a user was stopped by a limit for %d minutes while another account was free", worst)
	}
	w.settle()
}

// soak is the random test: users work, PCs are switched off and on,
// sign-ins are ended and made again, the share and the usage service fail.
// The seed makes a run repeatable.
func soak(t *testing.T, o simOpts, d time.Duration) {
	w := newSimWorld(t, o)
	w.setup()
	r := w.rng
	away := w.share + ".away"
	shareAway := false
	loggedOut := map[string]bool{}
	w.onMinute = func(m int) {
		for _, p := range w.pcs {
			// Users work in Claude when it is open, and restart it when
			// it stops them: an open window keeps the sign-in it started
			// with until it is closed.
			if p.on && p.claudeOpen() && r.Intn(4) == 0 {
				p.workOrRestart(1+r.Intn(6), r.Intn(8)/7)
			}
		}
		p := w.pcs[r.Intn(len(w.pcs))]
		x := r.Intn(3000)
		if !p.on && x >= 10 {
			return // nobody sits at a PC that is switched off
		}
		switch {
		case x < 10: // off for the night, or back
			if p.on {
				p.powerOff()
			} else {
				p.boot()
				p.startClaude()
			}
		case x < 14:
			if shareAway {
				os.Rename(away, w.share)
			} else {
				os.Rename(w.share, away)
			}
			shareAway = !shareAway
		case x < 18:
			w.view(func(sw *sim.World) { sw.Config.Force429 = !sw.Config.Force429 })
		case x < 21:
			if k := p.active(); k != "" && len(loggedOut) < o.licenses-1 {
				p.logout()
				loggedOut[k] = true
			}
		case x < 26:
			for _, k := range w.keys { // in a fixed order, for repeatable runs
				if loggedOut[k] {
					p.login(k) // the fast check sees it within seconds
					delete(loggedOut, k)
					break
				}
			}
		case x < 29:
			p.login(w.keys[r.Intn(len(w.keys))]) // one more sign-in
		case x < 33:
			w.fill(w.keys[r.Intn(len(w.keys))], 85+r.Intn(15))
		case x < 45: // the user closes Claude for a while, or opens it
			if p.claudeOpen() {
				p.closeClaude()
			} else {
				p.startClaude()
			}
		}
		if m%45 == 0 {
			w.checkNow()
		}
	}
	w.run(d)
	// Leave it alone: repair the surroundings, bring every PC back.
	w.onMinute = nil
	if shareAway {
		os.Rename(away, w.share)
	}
	w.view(func(sw *sim.World) { sw.Config.Force429 = false })
	for _, p := range w.pcs {
		if !p.on {
			p.boot()
		}
		if !p.claudeOpen() {
			p.startClaude()
		}
	}
	w.settle()
}

var (
	matrixPCs      = []int{1, 2, 3, 5, 7, 10}
	matrixLicenses = []int{1, 2, 3, 5, 7, 10, 15, 20}
)

func simSeed() int64 {
	seed := int64(1)
	if s := os.Getenv("SIM_SEED"); s != "" {
		fmt.Sscan(s, &seed)
	}
	return seed
}

// 17. The random test over every combination of PCs and licenses, one PC
// after the other: repeatable to the last detail.
func TestSimMatrix(t *testing.T) {
	d := 3 * day
	if testing.Short() {
		d = 8 * time.Hour
	}
	for _, pcs := range matrixPCs {
		for _, lic := range matrixLicenses {
			o := simDefaults(pcs, lic)
			o.seed = simSeed()*10_000 + int64(pcs*100+lic)
			t.Run(fmt.Sprintf("pcs=%d/licenses=%d", pcs, lic), func(t *testing.T) {
				t.Parallel()
				soak(t, o, d)
			})
		}
	}
}

// 18. The same with all PCs checking at the same moment in parallel, to
// find races: run it with -race.
func TestSimMatrixConcurrent(t *testing.T) {
	d := day
	if testing.Short() {
		d = 4 * time.Hour
	}
	for _, pcs := range matrixPCs {
		for _, lic := range matrixLicenses {
			o := simDefaults(pcs, lic)
			o.seed = simSeed()*10_000 + int64(pcs*100+lic)
			o.concurrent, o.herd = true, true
			t.Run(fmt.Sprintf("pcs=%d/licenses=%d", pcs, lic), func(t *testing.T) {
				t.Parallel()
				soak(t, o, d)
			})
		}
	}
}

// knownLimits reports whether the tests for known limits should fail
// instead of being skipped: run with SIM_KNOWN=1 to see them.
func knownLimits() bool { return os.Getenv("SIM_KNOWN") != "" }

// Exclusive sign-ins, scenario 11. Claude Code renews a sign-in about every
// eight hours and writes the renewed credential to the credential file. The
// fast check copies it into the pool within two seconds, so a /login as
// another account a few seconds later loses nothing: the account that was
// renewed stays usable. (A /login within the same two seconds would still
// lose the renewal; the user cannot type that fast.)
func TestSimExclusiveRenewalThenQuickLogin(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(1, 2))
	w.setup()
	p := w.pcs[0]
	first := p.active()
	other := w.keys[0]
	if other == first {
		other = w.keys[1]
	}
	w.run(9 * time.Hour) // the access token has expired
	w.run(time.Minute)   // just after a check
	if err := p.work(1, 0); err != nil {
		t.Fatal(err) // Claude Code renews the sign-in
	}
	p.login(other) // seconds later, in the same window
	if p.active() != other {
		w.find("pc00 is on %q after /login as %s", p.active(), other)
	}
	// The renewed sign-in drains until the window that had it is closed.
	p.restartClaude()
	w.fill(other, 95)
	w.within("back on the renewed account", 15*time.Minute, func() string {
		if a := p.active(); a != first {
			return "pc00 is on " + a
		}
		return ""
	})
	p.restartClaude()
	if err := p.work(1, 0); err != nil {
		w.find("the renewed account cannot be used after the /login: %v", err)
	}
	w.settle()
}

// Exclusive sign-ins, scenario 1: the failure of 2026-12-15. Two PCs, one
// sign-in, Claude open on both. Claude Code on one PC renews the sign-in;
// the other must not hold it, or its use of the old refresh token ends the
// sign-in for both.
func TestSimExclusiveOneSignInTwoPCs(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 1))
	w.setup()
	w.onMinute = func(m int) {
		if m%30 == 0 {
			for _, p := range w.pcs {
				p.work(1, 0)
			}
		}
	}
	w.run(10 * time.Hour) // longer than an access token lives: every holder renews
	holders := 0
	for _, p := range w.pcs {
		if p.active() != "" {
			holders++
		}
	}
	if holders != 1 {
		w.find("%d PCs hold the only sign-in, want 1", holders)
	}
	e0, e1 := w.pcs[0].work(1, 0), w.pcs[1].work(1, 0)
	if e0 != nil && e1 != nil {
		w.find("no PC can work: %v; %v", e0, e1)
	}
	// The PC without a sign-in is told which account needs another /login.
	told := false
	for _, p := range w.pcs {
		for _, msg := range p.warnings() {
			if strings.Contains(msg, "/login") {
				told = true
			}
		}
	}
	if !told {
		w.find("the PC without a sign-in was not told to /login once more")
	}
	w.settle()
}

// Exclusive sign-ins, scenario 2. Three PCs, two accounts with one sign-in
// each: two PCs work, the third is told what to do. It gets a sign-in when
// another PC has closed Claude for ten minutes.
func TestSimExclusiveThirdPCWaits(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 2))
	w.setup()
	p0, p2 := w.pcs[0], w.pcs[2]
	if p2.active() != "" {
		w.find("pc02 holds %s, but both sign-ins are with pc00 and pc01", p2.active())
	}
	if !p2.warned("no sign-in is free") || !p2.warned("/login") {
		w.find("pc02 was not told that no sign-in is free and which account needs another /login: %q", p2.warnings())
	}
	held := p0.active()
	p0.closeClaude()
	w.run(9 * time.Minute)
	if p2.active() != "" || p0.active() != held {
		w.find("pc00's sign-in moved before ten minutes without Claude: pc00 %q, pc02 %q", p0.active(), p2.active())
	}
	w.within("pc02 takes the sign-in pc00 gave back", 4*time.Minute, func() string {
		if a := p2.active(); a != held {
			return "pc02 is on " + fmt.Sprintf("%q", a)
		}
		return ""
	})
	if p0.active() != "" {
		w.find("pc00 still has %s in its credential file", p0.active())
	}
	if err := p2.workOrRestart(1, 0); err != nil {
		w.find("pc02 cannot work with the sign-in it got: %v", err)
	}
	w.settle()
}

// Exclusive sign-ins, scenario 3. Three PCs, two accounts, three sign-ins:
// a second /login as the first account on the third PC makes a second
// sign-in, and all three PCs work at once.
func TestSimExclusiveSecondSignInOfAnAccount(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 2))
	w.setup()
	p2 := w.pcs[2]
	p2.login(w.keys[0])
	if p2.active() != w.keys[0] {
		w.find("pc02 is on %q after its /login as %s", p2.active(), w.keys[0])
	}
	failed := 0
	w.onMinute = func(m int) {
		if m%10 == 0 {
			for _, p := range w.pcs {
				if p.work(1, 0) != nil {
					failed++
				}
			}
		}
	}
	w.run(12 * time.Hour)
	if failed > 0 {
		w.find("%d work attempts failed with three sign-ins for three PCs", failed)
	}
	if n := len(w.claims(w.keys[0])); n != 2 {
		w.find("%d sign-ins of %s are held, want 2: %v", n, w.keys[0], w.claims(w.keys[0]))
	}
	w.settle()
}

// Exclusive sign-ins, scenario 4. The active account is full and the only
// other account is below the threshold, but its only sign-in is held by
// another PC: the PC stays where it is and says which account needs
// another /login.
func TestSimExclusiveRotationTargetHeld(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 2))
	w.setup()
	p0, p1 := w.pcs[0], w.pcs[1]
	mine, theirs := p0.active(), p1.active()
	w.fill(mine, 95)
	w.run(30 * time.Minute)
	if p0.active() != mine || p1.active() != theirs {
		w.find("the sign-ins moved: pc00 %q (was %s), pc01 %q (was %s)", p0.active(), mine, p1.active(), theirs)
	}
	if !p0.warned("every sign-in of it is held by another PC") {
		w.find("pc00 was not told that the account below the threshold is held: %q", p0.warnings())
	}
	w.settle()
}

// Exclusive sign-ins, scenario 5. Claude open but idle keeps its sign-in for
// days, even while another PC waits for one, and works when the user comes
// back.
func TestSimExclusiveIdleClaudeKeepsItsSignIn(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 1))
	w.setup()
	p0, p1 := w.pcs[0], w.pcs[1]
	held := p0.active()
	if held == "" {
		p0, p1 = p1, p0
		held = p0.active()
	}
	w.run(3 * day)
	if p0.active() != held || p1.active() != "" {
		w.find("the sign-in moved although Claude stayed open on %s: %s %q, %s %q", p0.name(), p0.name(), p0.active(), p1.name(), p1.active())
	}
	if err := p0.work(1, 0); err != nil {
		w.find("%s cannot work after three idle days: %v", p0.name(), err)
	}
	w.settle()
}

// Exclusive sign-ins, scenario 6. Claude is closed on the first PC: its
// sign-in is given back after ten minutes and the waiting PC takes it.
// Claude started on the first PC again gets the message, and gets another
// sign-in once there is a free one.
func TestSimExclusiveCloseReleaseRestart(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 2))
	w.setup()
	p0, p1, p2 := w.pcs[0], w.pcs[1], w.pcs[2]
	held := p0.active()
	p0.closeClaude()
	w.within("pc02 takes pc00's sign-in", 15*time.Minute, func() string {
		if p2.active() != held {
			return "pc02 is on " + fmt.Sprintf("%q", p2.active())
		}
		return ""
	})
	before := len(p0.warnings())
	p0.startClaude()
	if p0.active() != "" {
		w.find("pc00 got %s although no sign-in is free", p0.active())
	}
	if ws := p0.warnings(); len(ws) == before || !strings.Contains(ws[len(ws)-1], "no sign-in is free") {
		w.find("pc00 was not told that no sign-in is free: %q", ws)
	}
	other := p1.active()
	p1.closeClaude()
	w.within("pc00 takes pc01's sign-in", 15*time.Minute, func() string {
		if p0.active() != other {
			return "pc00 is on " + fmt.Sprintf("%q", p0.active())
		}
		return ""
	})
	p0.restartClaude() // Claude Code reads the credential that appeared after it started
	if err := p0.work(1, 0); err != nil {
		w.find("pc00 cannot work with the sign-in it got: %v", err)
	}
	w.settle()
}

// Exclusive sign-ins, scenario 7. A switch while Claude is open: the old
// sign-in drains, so no other PC can take it, until the session that still
// uses it has ended.
func TestSimExclusiveSwitchDrains(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 3))
	w.setup()
	p0, p1 := w.pcs[0], w.pcs[1]
	old := p0.active()
	w.fill(old, 95)
	w.within("pc00 switches", 15*time.Minute, func() string {
		if p0.active() == old {
			return "pc00 is still on " + old
		}
		return ""
	})
	if got := w.claims(old); len(got) != 1 || got[0] != "pc00:draining" {
		w.find("the old sign-in is %v on the share, want [pc00:draining]", got)
	}
	w.view(func(sw *sim.World) { sw.SetUsage(sw.Accounts[old], 10, sw.Accounts[old].Week) })
	w.fill(p1.active(), 95) // pc01 would like the old sign-in now, but it drains
	w.run(30 * time.Minute)
	if p1.active() == old {
		w.find("pc01 took %s while pc00's open session still uses it", old)
	}
	if err := p0.work(0, 0); err != nil { // the open window goes on with the old sign-in
		w.find("pc00's open window cannot work while its sign-in drains: %v", err)
	}
	p0.restartClaude()
	w.within("the old sign-in is given back after the session ended", 2*time.Minute, func() string {
		for _, c := range w.claims(old) {
			if strings.HasPrefix(c, "pc00:") {
				return "pc00 still holds it: " + c
			}
		}
		return ""
	})
	w.settle()
}

// Exclusive sign-ins, scenario 13. A session stays open after a switch until
// the access token of the old sign-in has expired, so the sign-in is retired
// when the session ends. The test that follows finds out whether the session
// renewed it: if not, it is used again; if so, it is dead, and it is deleted
// after a day because the account has another sign-in.
func TestSimExclusiveRetiredSignInIsTested(t *testing.T) {
	t.Parallel()
	for _, renews := range []bool{false, true} {
		t.Run(fmt.Sprintf("renewed=%v", renews), func(t *testing.T) {
			t.Parallel()
			w := newSimWorld(t, simDefaults(2, 3))
			w.setup()
			p0 := w.pcs[0]
			old := p0.active()
			id := ""
			for _, e := range w.sharePool().Credentials {
				if simKey(e) == old {
					id = e.ID
				}
			}
			w.fill(old, 95)
			w.within("pc00 switches", 15*time.Minute, func() string {
				if p0.active() == old {
					return "pc00 is still on " + old
				}
				return ""
			})
			w.run(9 * time.Hour)
			if renews {
				if err := p0.work(0, 0); err != nil {
					w.find("the open window cannot renew its sign-in: %v", err)
				}
			}
			p0.restartClaude()
			w.run(2 * time.Minute)
			if err := p0.work(0, 0); err != nil { // renews the active one, so that it is measured
				w.find("pc00 cannot work after the restart: %v", err)
			}
			want := ""
			if renews {
				want = reasonRefused
			}
			w.within("the retired sign-in is tested", 15*time.Minute, func() string {
				if e := w.sharePool().byID(id); e == nil || e.InvalidReason != want {
					return fmt.Sprintf("it is %+v", e)
				}
				return ""
			})
			if renews {
				w.pcs[1].login(old) // the account gets another sign-in
				w.run(25 * time.Hour)
				if w.sharePool().byID(id) != nil {
					w.find("the refused sign-in was not deleted")
				}
			}
			w.settle()
		})
	}
}

// Exclusive sign-ins, scenario 8. A PC that is silent keeps its sign-in:
// asleep with Claude open, or switched off hard. Nobody takes it. -release
// from another PC frees the sign-in of the switched-off PC, which empties
// its credential file and says so when it comes back.
func TestSimExclusiveSilentPC(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 2))
	w.setup()
	p1, p2 := w.pcs[1], w.pcs[2]
	held := p1.active()

	p1.shutdown() // asleep: Claude stays open, the rotator does not run
	w.run(day)
	if p2.active() != "" {
		w.find("pc02 took %s while pc01 was asleep with Claude open", p2.active())
	}
	p1.boot()
	if err := p1.work(1, 0); err != nil {
		w.find("pc01 cannot work after waking up: %v", err)
	}
	w.run(10 * time.Minute)
	if p1.active() != held {
		w.find("pc01 is on %q after waking up, want %s", p1.active(), held)
	}

	p1.powerOff() // switched off hard
	w.run(time.Hour)
	if p2.active() != "" {
		w.find("pc02 took %s while pc01 was switched off", p2.active())
	}
	var out strings.Builder
	p2.run.Lock()
	err := runRelease(&out, p2.r, "pc01")
	p2.run.Unlock()
	if err != nil || !strings.Contains(out.String(), "released") || !strings.Contains(out.String(), "must not be running on pc01") {
		w.find("-release pc01 from pc02: %v %q", err, out.String())
	}
	w.within("pc02 takes the released sign-in", 2*time.Minute, func() string {
		if p2.active() != held {
			return "pc02 is on " + fmt.Sprintf("%q", p2.active())
		}
		return ""
	})
	p1.boot()
	if p1.active() != "" {
		w.find("pc01 still has %s in its credential file after its sign-in was released", p1.active())
	}
	if !p1.warned("no longer holds") {
		w.find("pc01 did not say that it no longer holds its sign-in: %q", p1.warnings())
	}
	w.settle()
}

// Exclusive sign-ins, scenario 10. Two PCs ask for the last free sign-in at
// the same moment: exactly one gets it, the other is told.
func TestSimExclusiveRaceForLastSignIn(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 2))
	w.setup()
	p0, p1, p2 := w.pcs[0], w.pcs[1], w.pcs[2]
	free := p1.active()
	// pc02 waits with Claude open; close it, let pc01 give its sign-in
	// back, then start Claude on pc01 and pc02 at once.
	p2.closeClaude()
	p1.closeClaude()
	w.within("pc01 gives its sign-in back", 15*time.Minute, func() string {
		if c := w.claims(free); len(c) > 0 {
			return fmt.Sprint(c)
		}
		return ""
	})
	if p2.active() != "" {
		w.find("pc02 took %s although Claude was closed", p2.active())
	}
	p1.openWindow()
	p2.openWindow()
	var wg sync.WaitGroup
	for _, p := range []*simPC{p1, p2} {
		wg.Add(1)
		go func(p *simPC) { defer wg.Done(); p.tick() }(p)
	}
	wg.Wait()
	w.checkExclusive()
	got := 0
	for _, p := range []*simPC{p1, p2} {
		if p.active() == free {
			got++
		} else if !p.warned("no sign-in is free") {
			w.find("%s did not get the sign-in and was not told", p.name())
		}
	}
	if got != 1 {
		w.find("%d PCs got the last free sign-in, want 1: %v", got, w.claims(free))
	}
	_ = p0
	w.settle()
}

// Exclusive sign-ins, scenario 12. Two PCs upgrade from version 1 at
// different times. Both had the same sign-in in their credential file, as
// before this version. The first to upgrade keeps it; the second finds it
// held, empties its file and says so, and takes the other sign-in.
func TestSimExclusiveMigrationFromVersion1(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 2))
	w.setup()
	p0, p1 := w.pcs[0], w.pcs[1]
	for _, p := range w.pcs {
		p.powerOff()
	}
	// Turn every pool into a version 1 pool, as the previous version left
	// it, and give pc01 the same credential file as pc00.
	toV1 := func(dir string) {
		data, err := os.ReadFile(filepath.Join(dir, poolFileName))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		m["version"] = 1
		for _, c := range m["credentials"].([]any) {
			e := c.(map[string]any)
			for _, f := range []string{"id", "rev", "claim", "claimRev"} {
				delete(e, f)
			}
		}
		data, _ = json.Marshal(m)
		os.WriteFile(filepath.Join(dir, poolFileV1), data, 0o600)
		os.Remove(filepath.Join(dir, poolFileName))
	}
	for _, dir := range []string{w.share, p0.dir, p1.dir} {
		toV1(dir)
	}
	cred, err := os.ReadFile(filepath.Join(p0.dir, activeFileName))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(p1.dir, activeFileName), cred, 0o600)
	shared := p0.active()

	p0.boot()
	p0.startClaude()
	w.run(time.Hour) // pc01 is upgraded an hour later
	if p0.active() != shared {
		w.find("pc00 is on %q after upgrading, want %s", p0.active(), shared)
	}
	p1.boot()
	if p1.active() == shared {
		w.find("pc01 kept %s, which pc00 holds", shared)
	}
	if !p1.warned("pc00 holds it") {
		w.find("pc01 did not say that its sign-in is held by pc00: %q", p1.warnings())
	}
	p1.startClaude()
	if a := p1.active(); a == "" || a == shared {
		w.find("pc01 is on %q after starting Claude, want the other sign-in", a)
	}
	for _, dir := range []string{w.share, p0.dir, p1.dir} {
		if _, err := os.Stat(filepath.Join(dir, poolFileV1)); err != nil {
			w.find("the version 1 pool in %s was removed: %v", dir, err)
		}
	}
	if sp := w.sharePool(); sp == nil || len(sp.Credentials) != 2 {
		w.find("the share has %v sign-ins after the migration, want 2", sp)
	}
	w.settle()
}
