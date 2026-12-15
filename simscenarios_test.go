package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// 3. Everything full: the least-used account is used and a warning is sent,
// at most once an hour per PC.
func TestSimAllAccountsFullWarns(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 3))
	w.setup()
	for i, k := range w.keys {
		w.fill(k, 92+2*i) // keys[0] is the least used
	}
	w.run(3 * time.Hour)
	for _, p := range w.pcs {
		if n := len(p.warns); n < 1 || n > 4 {
			w.find("%s sent %d warnings in 3 hours of everything being full, want 1 to 4", p.name(), n)
		}
		if p.active() != w.keys[0] {
			w.find("%s is on %s, the least used is %s", p.name(), p.active(), w.keys[0])
		}
	}
	w.checkNow()
}

// 4. One PC is off for a night: the other takes over measuring its account
// and hands back when it returns.
func TestSimShutdownAndReturn(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(2, 3))
	w.setup()
	p0, p1 := w.pcs[0], w.pcs[1]
	theirs := p1.active()
	p1.shutdown()
	w.fill(theirs, 40)
	w.within("the running PC measures the absent PC's account", 90*time.Minute, func() string {
		if e := poolGet(p0.pool(), theirs); e == nil || e.Usage == nil || e.Usage.SessionPct != 40 {
			return "pc00 has not measured " + theirs + " at 40%"
		}
		return ""
	})
	w.run(14 * time.Hour) // longer than an access token lives
	p1.boot()
	w.run(6 * time.Minute) // its first check
	if err := p1.work(1, 0); err != nil {
		w.find("pc01 cannot work after its first check on returning: %v", err)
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
	w.within("the account is valid everywhere after a new login", time.Hour, func() string {
		for _, q := range w.pcs {
			if e := poolGet(q.pool(), gone); e == nil || e.Invalid {
				return q.name() + " still has " + gone + " as invalid"
			}
		}
		return ""
	})
	w.settle()
}

// 6. A new PC needs the share but no login of its own.
func TestSimNewPCLogsInFromShare(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(5, 2))
	w.setup()
	for _, p := range w.pcs {
		if err := p.work(1, 0); err != nil {
			w.find("%s cannot work: %v", p.name(), err)
		}
	}
	w.settle()
}

// 7. The share is away for hours and comes back.
func TestSimShareOutage(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t, simDefaults(3, 4))
	w.setup()
	away := w.share + ".away"
	if err := os.Rename(w.share, away); err != nil {
		t.Fatal(err)
	}
	before := w.pcs[0].active()
	w.fill(before, 95)
	w.within("a PC rotates without the share", 15*time.Minute, func() string {
		if w.pcs[0].active() == before {
			return "pc00 is still on " + before
		}
		return ""
	})
	w.onMinute = func(m int) {
		if m%20 == 0 {
			for _, p := range w.pcs {
				p.work(2, 0)
			}
		}
	}
	w.run(12 * time.Hour)
	if _, err := os.Stat(w.share); err == nil {
		w.find("a PC created the share folder itself while the share was away")
	}
	if err := os.Rename(away, w.share); err != nil {
		t.Fatal(err)
	}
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

// 10. More PCs than licenses for days: several PCs share one account and
// each renews its sign-in. Nobody may end up logged out.
func TestSimManyPCsOneAccount(t *testing.T) {
	t.Parallel()
	for _, concurrent := range []bool{false, true} {
		o := simDefaults(4, 1)
		o.concurrent, o.herd = concurrent, concurrent
		w := newSimWorld(t, o)
		w.setup()
		failed := 0
		w.onMinute = func(m int) {
			if m%10 == 0 {
				for _, p := range w.pcs {
					if p.work(0, 0) != nil {
						failed++
					}
				}
			}
		}
		w.run(3 * day)
		t.Logf("concurrent=%v: %d of %d work attempts failed", concurrent, failed, 3*144*4)
		w.onMinute = nil
		w.run(15 * time.Minute)
		for _, p := range w.pcs {
			if err := p.work(0, 0); err != nil {
				w.find("concurrent=%v: %s cannot work after three days on a shared account: %v", concurrent, p.name(), err)
			}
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
	w.view(func(sw *sim.World) { sw.SetUsage(sw.Accounts[first], 5, 93) })
	w.within("switch away at 93% of the week", 15*time.Minute, func() string {
		if p.active() == first {
			return "still on " + first
		}
		return ""
	})
	second := p.active()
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
			if e := poolGet(p.pool(), kept); e == nil || e.Invalid {
				return p.name() + " still has " + kept + " as invalid"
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
			err := p.work(3, 0) // 100% in 100 minutes
			if err == nil {
				blockedFor[i] = 0
				continue
			}
			free := false
			w.view(func(sw *sim.World) {
				for _, k := range w.keys {
					if a := sw.Accounts[k]; a.Session < 90 && a.Week < 90 {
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
					for _, k := range w.keys {
						e := poolGet(p.pool(), k)
						t.Logf("   %s truth %d/%d  believed %d/%d measured %s invalid=%v", k, sw.Accounts[k].Session, sw.Accounts[k].Week, e.Usage.SessionPct, e.Usage.WeekPct, e.Usage.MeasuredAt.Format("15:04"), e.Invalid)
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
	// A /login is captured at the next check. A second /login on the same
	// PC before that replaces the first one unseen, which is documented, so
	// the simulated users leave six minutes between two.
	lastLogin := map[*simPC]int{}
	login := func(p *simPC, m int, key string) bool {
		if last, ok := lastLogin[p]; ok && m-last < 6 {
			return false
		}
		lastLogin[p] = m
		p.check() // see TestSimKnownLimitRenewalLostByQuickLogin
		p.login(key)
		return true
	}
	w.onMinute = func(m int) {
		for _, p := range w.pcs {
			if p.on && r.Intn(4) == 0 {
				p.work(1+r.Intn(6), r.Intn(8)/7)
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
				p.shutdown()
			} else {
				p.boot()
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
				p.check() // see TestSimKnownLimitRenewalLostByQuickLogin
				p.logout()
				loggedOut[k] = true
			}
		case x < 26:
			for _, k := range w.keys { // in a fixed order, for repeatable runs
				if loggedOut[k] {
					if login(p, m, k) {
						delete(loggedOut, k)
					}
					break
				}
			}
		case x < 29:
			login(p, m, w.keys[r.Intn(len(w.keys))])
		case x < 33:
			w.fill(w.keys[r.Intn(len(w.keys))], 85+r.Intn(15))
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

// Known limit. Claude Code renews a sign-in about every eight hours and
// writes the renewed credential to the credential file; the rotator copies
// it into the pool at its next check. A /login as another account before
// that check replaces the file, and the renewed credential is gone. If the
// service accepts a refresh token only once, the copy in the pool is dead
// and the account needs a new /login.
func TestSimKnownLimitRenewalLostByQuickLogin(t *testing.T) {
	if !knownLimits() {
		t.Skip("known limit; run with SIM_KNOWN=1")
	}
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
	p.login(other) // within the same five minutes
	w.settle()
}
