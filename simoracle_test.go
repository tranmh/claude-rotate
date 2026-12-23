package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"claude-rotate/e2e/sim"
)

// The oracle compares what the PCs believe with what the simulated service
// knows. checkNow must hold at every moment; settle must hold once the
// installation has been left alone for a while.

// checkNow verifies the invariants that hold at every moment.
func (w *simWorld) checkNow() {
	w.checkExclusive()
	for _, p := range w.pcs {
		if strings.Contains(p.log(), "sk-sim-") {
			w.find("%s: a token was written to the log", p.name())
		}
		w.checkFigures(p.pool(), p.name()+" pool")
	}
	w.checkFigures(w.sharePool(), "share")
}

// checkExclusive verifies the rule the whole design rests on: a sign-in is
// present on at most one PC, counting its credential file, the measuring
// directories of its rotator and the memory of its open Claude windows; and
// no sign-in was ever ended because a replaced refresh token was used again,
// which is what happens when two parties hold one sign-in.
func (w *simWorld) checkExclusive() {
	type held struct {
		pc, what string
		c        sim.Credential
	}
	var all []held
	for _, p := range w.pcs {
		// The credential file of a PC that is switched off is used by
		// nobody: its rotator checks it at start, before the user can
		// start Claude. (After -release it may hold a sign-in that
		// another PC took meanwhile.) The windows of a PC that sleeps
		// count, because they go on when it wakes up.
		if c, err := sim.ReadCredential(p.dir); err == nil && p.on {
			all = append(all, held{p.name(), "credential file", c})
		}
		dirs, _ := filepath.Glob(filepath.Join(p.dir, ".rotation-measure-*"))
		for _, d := range dirs {
			if c, err := sim.ReadCredential(d); err == nil {
				all = append(all, held{p.name(), "measuring directory", c})
			}
		}
		for i, win := range p.windows() {
			if c := win.Credential(); c != nil {
				all = append(all, held{p.name(), fmt.Sprintf("window %d", i+1), c})
			}
		}
	}
	w.view(func(sw *sim.World) {
		where := map[int][]string{}
		pcs := map[int]map[string]bool{}
		for _, h := range all {
			id := sw.SignIn(cs(h.c, "accessToken"), cs(h.c, "refreshToken"))
			if id == 0 {
				continue
			}
			if pcs[id] == nil {
				pcs[id] = map[string]bool{}
			}
			pcs[id][h.pc] = true
			where[id] = append(where[id], h.pc+" "+h.what)
		}
		for id, on := range pcs {
			if len(on) > 1 {
				sort.Strings(where[id])
				w.find("sign-in %d of %s is on %d PCs at once: %s", id, signInKey(sw, id), len(on), strings.Join(where[id], ", "))
			}
		}
		for _, e := range sw.ReuseEnds {
			if w.reuseOK[e.ID] {
				continue
			}
			if w.testedRetired(sw, e.ID) {
				// Only touched here, under the lock of view.
				if w.reuseOK == nil {
					w.reuseOK = map[int]bool{}
				}
				w.reuseOK[e.ID] = true
				continue
			}
			w.find("sign-in ended because a replaced refresh token was used again: %s (sign-in %d)", e.Key, e.ID)
		}
	})
}

// testedRetired reports whether sign-in id was ended by the test of a
// retired sign-in (see testRetired), which harms nobody: a pool has it as
// retired or refused, and no open window holds it.
func (w *simWorld) testedRetired(sw *sim.World, id int) bool {
	for _, p := range w.pcs {
		for _, win := range p.windows() {
			if c := win.Credential(); c != nil && sw.SignIn(cs(c, "accessToken"), cs(c, "refreshToken")) == id {
				return false
			}
		}
	}
	for _, p := range w.pcs {
		pl := p.pool()
		if pl == nil {
			continue
		}
		for _, e := range pl.Credentials {
			if a, r := e.tokens(); sw.SignIn(a, r) == id && (e.retired() || e.InvalidReason == reasonRefused) {
				return true
			}
		}
	}
	return false
}

// signInKey names the account that sign-in id belongs to.
func signInKey(sw *sim.World, id int) string {
	for k, a := range sw.Accounts {
		for _, s := range a.Sessions {
			if s.ID == id {
				return k
			}
		}
	}
	return "?"
}

// checkFigures verifies that every stored usage figure is one the account
// really had around the time it claims to have been measured.
func (w *simWorld) checkFigures(pl *Pool, where string) {
	if pl == nil {
		return
	}
	// A figure may come from the CLI's snapshot, and time passes while
	// other PCs run their CLI.
	slack := w.o.cfg.SnapshotTTLMs + w.o.cfg.CLIRunMs*int64(4*len(w.pcs)+4) + 60_000
	w.view(func(sw *sim.World) {
		for _, e := range pl.Credentials {
			if e.Usage == nil {
				continue
			}
			key := simKey(e)
			a := sw.Accounts[key]
			if a == nil {
				w.find("%s holds an account the service does not know: %s", where, key)
				continue
			}
			at := e.Usage.MeasuredAt.UnixMilli()
			match := func(acc *sim.Account) bool {
				for _, pt := range acc.TruthBetween(at-slack, at+1000) {
					if pt.Session == e.Usage.SessionPct && pt.Week == e.Usage.WeekPct {
						return true
					}
				}
				return false
			}
			if match(a) {
				continue
			}
			whose := ""
			for k, other := range sw.Accounts {
				if k != key && match(other) {
					whose = "; these are the figures of " + k
				}
			}
			w.find("wrong usage figure: account %s is recorded with 5h %d%% week %d%%, which it did not have when measured%s",
				key, e.Usage.SessionPct, e.Usage.WeekPct, whose)
		}
	})
}

// settle leaves the installation alone and then verifies what must hold
// once nothing changes any more: all PCs agree, nothing usable is benched,
// nothing dead is trusted, nobody sits on a full account while a free one
// exists, and nothing was left lying around.
func (w *simWorld) settle() {
	w.checkNow()
	// The users stay and use Claude a little now and then, so that it
	// renews its sign-in: a sign-in whose access token has run out is not
	// measured while Claude is running, and is therefore not rotated.
	w.onMinute = func(m int) {
		if m%30 != 0 {
			return
		}
		for _, p := range w.pcs {
			if p.on && p.claudeOpen() {
				p.workOrRestart(0, 0)
			}
		}
	}
	defer func() { w.onMinute = nil }()
	// Long enough for the hourly check of idle accounts to come round and
	// for its result to reach every PC.
	w.run(2*time.Hour + 30*time.Minute)
	w.within("after settling", 2*time.Hour, w.settled)
	w.checkNow()
	for _, p := range w.pcs {
		w.leftovers(p.dir, p.name())
	}
	w.leftovers(w.share, "share")
	if _, err := os.Stat(filepath.Join(w.share, poolFileName+lockSuffix)); err == nil {
		w.find("the share lock was left behind")
	}
}

// settled returns the first thing that is not as it should be, or "".
func (w *simWorld) settled() (complaint string) {
	sp := w.sharePool()
	if sp == nil {
		return "the share file cannot be read"
	}
	var on []*simPC
	for _, p := range w.pcs {
		if p.on {
			on = append(on, p)
		}
	}
	pools := map[*simPC]*Pool{}
	for _, p := range w.pcs {
		pools[p] = p.pool()
	}
	type window struct {
		pc string
		c  sim.Credential
	}
	var wins []window
	for _, p := range w.pcs {
		for _, win := range p.windows() {
			if c := win.Credential(); c != nil {
				wins = append(wins, window{p.name(), c})
			}
		}
	}
	w.view(func(sw *sim.World) {
		now := sw.Now()
		alive := func(e *Entry) bool { return sw.Alive(tokens(e)) }
		score := func(k string) int { return max(sw.Accounts[k].Session, sw.Accounts[k].Week) }
		aliveAnywhere := func(key string) bool {
			for _, pl := range append([]*Pool{sp}, poolsOf(pools)...) {
				for _, e := range pl.Credentials {
					if simKey(e) == key && alive(e) {
						return true
					}
				}
			}
			for _, p := range w.pcs {
				if c, err := sim.ReadCredential(p.dir); err == nil && sim.CredKey(c) == key && sw.Alive(cs(c, "accessToken"), cs(c, "refreshToken")) {
					return true
				}
			}
			for _, win := range wins {
				if sim.CredKey(win.c) == key && sw.Alive(cs(win.c, "accessToken"), cs(win.c, "refreshToken")) {
					return true
				}
			}
			return false
		}
		usable, free, freeLow := 0, "", ""
		for _, e := range sp.Credentials {
			if !e.Invalid && alive(e) {
				usable++
				if e.Claim == nil {
					free = simKey(e)
					if score(simKey(e)) < 90 && freeLow == "" {
						freeLow = simKey(e)
					}
				}
			}
		}
		for _, se := range sp.Credentials {
			k := simKey(se)
			for _, p := range on {
				pe := pools[p].byID(se.ID)
				if pe == nil {
					complaint = fmt.Sprintf("%s does not know %s", p.name(), se.signIn())
					return
				}
				if pa, pr := tokens(pe); pe.Rev != se.Rev || pa != tokens1(se) || pr != tokens2(se) {
					complaint = fmt.Sprintf("not converged: %s and the share hold different copies of %s (rev %d and %d, alive %v and %v, claim %+v)", p.name(), se.signIn(), pe.Rev, se.Rev, alive(pe), alive(se), se.Claim)
					return
				}
				if pe.Invalid != se.Invalid {
					complaint = fmt.Sprintf("not converged: %s says invalid=%v for %s, the share says %v", p.name(), pe.Invalid, se.signIn(), se.Invalid)
					return
				}
				if pe.ClaimRev != se.ClaimRev || claimKey(pe.Claim) != claimKey(se.Claim) {
					complaint = fmt.Sprintf("not converged: %s and the share disagree about the claim on %s", p.name(), se.signIn())
					return
				}
				if pe.EmailAddress != se.EmailAddress || pe.OrganizationName != se.OrganizationName {
					complaint = fmt.Sprintf("not converged: %s and the share name %s differently", p.name(), k)
					return
				}
			}
			a := sw.Accounts[k]
			if a == nil {
				complaint = "the share holds an account the service does not know: " + k
				return
			}
			if se.EmailAddress != a.Email || se.OrganizationName != a.OrgName {
				complaint = fmt.Sprintf("account %s is named %q / %q, should be %q / %q", k, se.EmailAddress, se.OrganizationName, a.Email, a.OrgName)
				return
			}
			// A sign-in retired after a long drain may still work until it
			// is tested, see testRetired.
			if se.Invalid && alive(se) && se.InvalidReason != reasonStaleDrain {
				complaint = fmt.Sprintf("usable sign-in benched: %s is marked invalid (%s) but its credential works", se.signIn(), se.InvalidReason)
				return
			}
			// With no working sign-in left there is no witness that the CLI
			// itself works, and the rotator rightly condemns nothing. A
			// draining sign-in is still in use by a Claude session that may
			// have renewed it without saving: the pool's copy is behind,
			// and the drain decides at its end (see reasonStaleDrain).
			draining := se.Claim != nil && se.Claim.State == claimDraining
			if !se.Invalid && !alive(se) && usable > 0 && !draining {
				complaint = fmt.Sprintf("dead credential trusted: %s is not marked invalid, but the service refuses it", se.signIn())
				return
			}
			if se.Claim != nil && se.Claim.State == claimMeasuring {
				complaint = fmt.Sprintf("%s is still claimed for a measurement by %s", se.signIn(), se.Claim.Name)
				return
			}
		}
		// A sign-in retired after a long drain (reasonStaleDrain) is a
		// known limit: the Claude session that renewed it kept the new
		// tokens to itself, and they ended with it. The account needs
		// another /login, which the rotator says.
		retired := map[string]bool{}
		for _, e := range sp.Credentials {
			if e.retired() || e.InvalidReason == reasonRefused {
				retired[simKey(e)] = true
			}
		}
		for _, k := range w.keys {
			if a := sw.Accounts[k]; a.SignedIn(now) && !aliveAnywhere(k) && !retired[k] {
				complaint = fmt.Sprintf("account lost: the last /login of %s is still good on the service, but every copy of it is dead", k)
				return
			}
		}
		for _, p := range on {
			act := p.active()
			var holds *Entry
			for _, e := range sp.Credentials {
				if e.Claim != nil && e.Claim.Name == p.name() && e.Claim.State == claimActive {
					holds = e
				}
			}
			if act == "" {
				if holds != nil {
					complaint = fmt.Sprintf("%s holds %s but its credential file is empty", p.name(), holds.signIn())
					return
				}
				if p.claudeOpen() && free != "" {
					complaint = fmt.Sprintf("%s has Claude open and no sign-in, although a sign-in of %s is free", p.name(), free)
					return
				}
				continue
			}
			c, _ := sim.ReadCredential(p.dir)
			if holds == nil || holds.OAuth == nil || tokens1(holds) != cs(c, "accessToken") {
				complaint = fmt.Sprintf("%s has %s in its credential file without holding that sign-in", p.name(), act)
				return
			}
			if !p.claudeOpen() {
				complaint = fmt.Sprintf("%s has had no Claude open for hours but still holds %s", p.name(), holds.signIn())
				return
			}
			if !sw.Alive(cs(c, "accessToken"), cs(c, "refreshToken")) {
				if usable > 0 {
					complaint = fmt.Sprintf("%s is logged in with a dead credential of %s although the pool has a usable sign-in", p.name(), act)
					return
				}
				continue
			}
			if score(act) >= 90 && freeLow != "" {
				complaint = fmt.Sprintf("%s stays on %s at %d%% although a sign-in of %s is free at %d%%", p.name(), act, score(act), freeLow, score(freeLow))
				return
			}
		}
	})
	return complaint
}

func poolsOf(m map[*simPC]*Pool) []*Pool {
	var out []*Pool
	for _, p := range m {
		out = append(out, p)
	}
	return out
}

func tokens1(e *Entry) string { a, _ := tokens(e); return a }
func tokens2(e *Entry) string { _, r := tokens(e); return r }

// leftovers reports files the rotator must not leave lying in dir.
func (w *simWorld) leftovers(dir, where string) {
	names, _ := os.ReadDir(dir)
	for _, n := range names {
		if strings.HasPrefix(n.Name(), ".rotation-measure-") || strings.HasPrefix(n.Name(), ".tmp-rotation-") {
			w.find("%s: %s was left behind", where, n.Name())
		}
	}
}

func cs(c sim.Credential, k string) string { s, _ := c[k].(string); return s }
