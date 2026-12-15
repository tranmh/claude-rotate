package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"claude-rotate/e2e/sim"
)

// The oracle compares what the PCs believe with what the simulated service
// knows. checkNow must hold at every moment; settle must hold once the
// installation has been left alone for a while.

// checkNow verifies the invariants that hold at every moment.
func (w *simWorld) checkNow() {
	for _, p := range w.pcs {
		if strings.Contains(p.log(), "sk-sim-") {
			w.find("%s: a token was written to the log", p.name())
		}
		w.checkFigures(p.pool(), p.name()+" pool")
	}
	w.checkFigures(w.sharePool(), "share")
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
	w.onMinute = nil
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
	w.view(func(sw *sim.World) {
		now := sw.Now()
		alive := func(e *Entry) bool { return sw.Alive(tokens(e)) }
		score := func(k string) int { return max(sw.Accounts[k].Session, sw.Accounts[k].Week) }
		aliveAnywhere := func(key string) bool {
			for _, p := range w.pcs {
				if e := poolGet(pools[p], key); e != nil && alive(e) {
					return true
				}
				if c, err := sim.ReadCredential(p.dir); err == nil && sim.CredKey(c) == key && sw.Alive(cs(c, "accessToken"), cs(c, "refreshToken")) {
					return true
				}
			}
			return false
		}
		usable, free := 0, ""
		for _, k := range w.keys {
			if e := poolGet(sp, k); e != nil && !e.Invalid && alive(e) {
				usable++
				if score(k) < 90 && free == "" {
					free = k
				}
			}
		}
		for _, k := range w.keys {
			se := poolGet(sp, k)
			if se == nil {
				continue // deleted after 60 days of being invalid; checked by the scenario
			}
			sa, sr := tokens(se)
			for _, p := range on {
				pe := poolGet(pools[p], k)
				if pe == nil {
					complaint = fmt.Sprintf("%s does not know account %s", p.name(), k)
					return
				}
				if pa, pr := tokens(pe); pa != sa || pr != sr {
					complaint = fmt.Sprintf("not converged: %s and the share hold different copies of %s", p.name(), k)
					return
				}
				if pe.Invalid != se.Invalid {
					complaint = fmt.Sprintf("not converged: %s says invalid=%v for %s, the share says %v", p.name(), pe.Invalid, k, se.Invalid)
					return
				}
				if pe.EmailAddress != se.EmailAddress || pe.OrganizationName != se.OrganizationName {
					complaint = fmt.Sprintf("not converged: %s and the share name %s differently", p.name(), k)
					return
				}
			}
			a := sw.Accounts[k]
			if se.EmailAddress != a.Email || se.OrganizationName != a.OrgName {
				complaint = fmt.Sprintf("account %s is named %q / %q, should be %q / %q", k, se.EmailAddress, se.OrganizationName, a.Email, a.OrgName)
				return
			}
			if se.Invalid && alive(se) {
				complaint = fmt.Sprintf("usable account benched: %s is marked invalid (%s) but its credential works", k, se.InvalidReason)
				return
			}
			// With no working account left there is no witness that the CLI
			// itself works, and the rotator rightly condemns nothing: it
			// logs an error at every check until somebody logs in.
			if !se.Invalid && !alive(se) && usable > 0 {
				complaint = fmt.Sprintf("dead credential trusted: %s is not marked invalid, but the service refuses its credential", k)
				return
			}
			if a.SignedIn(now) && !alive(se) && !aliveAnywhere(k) {
				complaint = fmt.Sprintf("account lost: the last /login of %s is still good on the service, but every stored copy of its credential is dead", k)
				return
			}
		}
		for _, p := range on {
			act := p.active()
			if act == "" {
				if usable > 0 {
					complaint = p.name() + " is not logged in although the pool has a usable account"
					return
				}
				continue
			}
			c, _ := sim.ReadCredential(p.dir)
			if !sw.Alive(cs(c, "accessToken"), cs(c, "refreshToken")) {
				if usable > 0 {
					complaint = fmt.Sprintf("%s is logged in with a dead credential of %s although the pool has a usable account", p.name(), act)
					return
				}
				continue
			}
			if score(act) >= 90 && free != "" {
				complaint = fmt.Sprintf("%s stays on %s at %d%% although %s is free at %d%%", p.name(), act, score(act), free, score(free))
				return
			}
		}
	})
	return complaint
}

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
