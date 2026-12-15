package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// errMeasure marks a failure of the usage measurement itself, as opposed to
// a failure to read or store credentials around it.
var errMeasure = errors.New("measure usage")

const (
	sessionWindow = 5 * time.Hour
	weekWindow    = 7 * 24 * time.Hour
	warnEvery     = time.Hour
)

// score is the figure compared with the threshold: the higher of the 5-hour
// and weekly percentages. A stored figure older than its own window has
// reset since, so it counts as 0; so does a credential never measured.
func score(u *Usage, now time.Time) int {
	if u == nil {
		return 0
	}
	s, w := u.SessionPct, u.WeekPct
	age := now.Sub(u.MeasuredAt)
	if age > sessionWindow {
		s = 0
	}
	if age > weekWindow {
		w = 0
	}
	return max(s, w)
}

// candidates lists the other pool indexes in rotation order: the entries
// after the active one, wrapping around to the start.
func candidates(n, active int) []int {
	var out []int
	for step := 1; step < n; step++ {
		out = append(out, (active+step)%n)
	}
	return out
}

// lowest returns the index of the valid entry with the lowest score; the
// active entry wins ties.
func lowest(p *Pool, active int, now time.Time) int {
	best := active
	for _, i := range candidates(len(p.Credentials), active) {
		if p.Credentials[i].Invalid {
			continue
		}
		if score(p.Credentials[i].Usage, now) < score(p.Credentials[best].Usage, now) {
			best = i
		}
	}
	return best
}

type rotator struct {
	dir       string
	threshold int
	dryRun    bool
	measure   measureFunc
	now       func() time.Time
	logf      func(format string, args ...any)
	warn      func(msg string) // called when every credential is exhausted
	lastWarn  time.Time

	purgeAfter time.Duration // delete entries invalid for longer than this; 0 = never

	// Accounts that are not active here are measured when their figure,
	// from this machine or through the share from another, is older than
	// idleEvery. idleMeasure nil or idleEvery 0 turns this off.
	idleMeasure idleMeasureFunc
	idleEvery   time.Duration
	idleTried   map[acctKey]time.Time // last attempt, so a failing check is not repeated every cycle

	share      *share // nil when no network share is configured
	shareState string
}

// capture copies the active credential into the pool and returns its key.
func (r *rotator) capture(p *Pool) (acctKey, error) {
	p.learnNames(statePath(r.dir))
	raw, meta, err := readActive(r.dir)
	if errors.Is(err, errNoActive) {
		return acctKey{}, err
	}
	if err != nil {
		return acctKey{}, fmt.Errorf("read active credential: %w", err)
	}
	// The pool can hold a newer copy of the active account than the
	// credential file: another machine refreshed it or logged in again and
	// the share delivered it. Hand that copy to Claude Code.
	if i := p.find(meta.key()); i >= 0 && meta.AccountUUID != "" {
		e := p.Credentials[i]
		var pm oauthMeta
		if !e.Invalid && json.Unmarshal(e.OAuth, &pm) == nil && pm.validate(r.now()) == nil && pm.newer(meta) {
			if r.dryRun {
				r.logf("dry run: would update the active credential of account %s with the newer copy in the pool", e.label())
			} else {
				if err := writeActive(r.dir, e.OAuth); err != nil {
					return acctKey{}, fmt.Errorf("update active credential: %w", err)
				}
				r.logf("updated the active credential of account %s with the newer copy in the pool", e.label())
				return e.key(), nil
			}
		}
	}
	if err := meta.validate(r.now()); err != nil {
		return acctKey{}, fmt.Errorf("%w: the active credential is not valid: %v", errNoActive, err)
	}
	if p.upsert(raw, meta, r.now()) {
		p.learnNames(statePath(r.dir))
		r.logf("captured new account %s (%s), pool now has %d", p.label(meta.key()), meta.SubscriptionType, len(p.Credentials))
	}
	return meta.key(), nil
}

// bootstrap logs a machine in that has no usable active credential (never
// logged in, logged out, or its sign-in has expired), using the valid pool
// entry with the lowest usage; the first such entry wins ties. cause is the
// error that showed there is nothing to work with.
func (r *rotator) bootstrap(p *Pool, cause error) (acctKey, error) {
	var best *Entry
	for _, e := range p.Credentials {
		if !e.Invalid && (best == nil || score(e.Usage, r.now()) < score(best.Usage, r.now())) {
			best = e
		}
	}
	if best == nil {
		return acctKey{}, fmt.Errorf("%w, and the pool has no usable credential to log in with", cause)
	}
	if r.dryRun {
		r.logf("dry run: would log in with account %s from the pool", best.label())
		return acctKey{}, cause
	}
	if err := switchActive(r.dir, best.OAuth); err != nil {
		return acctKey{}, fmt.Errorf("log in with account %s: %w", best.key(), err)
	}
	r.logf("%v; logged in with account %s from the pool", cause, best.label())
	return best.key(), nil
}

// ago formats the age of a measurement for the log.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// logUsage writes one line with the last-known usage of every account in the
// pool, so the log file shows how usage develops over time. Only the active
// account was measured in this cycle; the other figures come from earlier
// cycles or, through the share, from the machines those accounts are active on.
func (r *rotator) logUsage(p *Pool) {
	if len(p.Credentials) == 0 {
		return
	}
	var active acctKey
	if _, meta, err := readActive(r.dir); err == nil {
		active = meta.key()
	}
	parts := make([]string, 0, len(p.Credentials))
	for _, e := range p.Credentials {
		s := e.label()
		if e.Usage == nil {
			s += " not measured yet"
		} else {
			s += fmt.Sprintf(" 5h %d%% week %d%% (%s)", e.Usage.SessionPct, e.Usage.WeekPct, ago(r.now().Sub(e.Usage.MeasuredAt)))
		}
		if e.key() == active {
			s += " active"
		}
		if e.Invalid {
			s += " invalid"
		}
		parts = append(parts, s)
	}
	r.logf("usage: %s", strings.Join(parts, " | "))
}

// purge deletes long-invalid entries from the pool and logs each one.
func (r *rotator) purge(p *Pool) {
	for _, e := range p.purgeInvalid(r.now(), r.purgeAfter) {
		r.logf("deleted account %s: invalid for more than %s", e.label(), r.purgeAfter)
	}
}

func (r *rotator) save(p *Pool) error {
	if r.dryRun {
		return nil
	}
	return savePool(r.dir, p)
}

// measureActive measures the active credential, stores the figure on its pool
// entry and re-captures it, because the CLI may have refreshed the token.
func (r *rotator) measureActive(ctx context.Context, p *Pool, uuid acctKey) (Usage, error) {
	u, err := r.measure(ctx)
	if err != nil {
		return u, fmt.Errorf("%w: %w", errMeasure, err)
	}
	after, err := r.capture(p)
	if err != nil {
		return u, err
	}
	if after != uuid {
		return u, fmt.Errorf("active account changed from %s to %s during measurement", uuid, after)
	}
	e := p.Credentials[p.find(uuid)]
	e.Usage = &u
	e.Invalid, e.InvalidReason, e.InvalidAt = false, "", nil // it just worked
	return u, nil
}

// measureIdle measures the valid accounts other than the active one whose
// last figure is older than idleEvery. An account that is active on another
// machine gets a fresh figure through the share every few minutes, so this
// reaches only accounts that no machine is measuring. A credential the CLI
// cannot sign in with is marked invalid; any other failure is only logged.
func (r *rotator) measureIdle(ctx context.Context, p *Pool, active acctKey) {
	if r.idleMeasure == nil || r.idleEvery <= 0 {
		return
	}
	for _, e := range append([]*Entry(nil), p.Credentials...) {
		key := e.key()
		if ctx.Err() != nil {
			return
		}
		if e.Invalid || key == active {
			continue
		}
		if e.Usage != nil && r.now().Sub(e.Usage.MeasuredAt) < r.idleEvery {
			continue
		}
		if t, ok := r.idleTried[key]; ok && r.now().Sub(t) < r.idleEvery {
			continue
		}
		if r.dryRun {
			r.logf("dry run: would measure account %s, which is not active", e.label())
			continue
		}
		if r.idleTried == nil {
			r.idleTried = map[acctKey]time.Time{}
		}
		r.idleTried[key] = r.now()
		u, after, err := r.idleMeasure(ctx, e.OAuth)
		// Keep a renewed credential even when the measurement failed: the
		// copy in the pool may no longer be accepted.
		renewed := r.storeRenewed(p, e, after)
		if renewed {
			r.logf("account %s (not active): its sign-in was renewed during the check; stored the new copy", e.label())
		}
		if err != nil {
			// The active account was measured a moment ago, so the CLI and
			// the network work. If the CLI could not sign in with this
			// credential and did not renew it either, the server has
			// refused it. Should another machine have renewed it at the
			// same moment, its newer copy arrives through the share and
			// brings its own validity with it.
			if errors.Is(err, errSignedOut) && !renewed && ctx.Err() == nil {
				e.markInvalid(err.Error(), r.now())
				r.logf("account %s (not active) marked invalid and will not be used: %v", e.label(), err)
				continue
			}
			r.logf("account %s (not active): usage not measured: %v", e.label(), err)
			continue
		}
		e.Usage = &u
		r.logf("account %s (not active): 5h %d%%, week %d%%", e.label(), u.SessionPct, u.WeekPct)
	}
}

// replaceSignedOut deals with an active credential the CLI cannot sign in
// with, for example after a /logout elsewhere ended the sign-in. That alone
// proves nothing: a CLI that changed what it prints would look the same. So
// the other accounts are measured on the side, and the first one that
// answers is the witness that the CLI works. Only then is the active
// credential marked invalid and the witness made the active account.
func (r *rotator) replaceSignedOut(ctx context.Context, p *Pool, active acctKey, cause error) (acctKey, Usage, error) {
	if r.idleMeasure == nil || r.dryRun {
		return active, Usage{}, cause
	}
	dead := p.Credentials[p.find(active)]
	var order []*Entry
	for _, e := range p.Credentials {
		if e != dead && !e.Invalid {
			order = append(order, e)
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return score(order[i].Usage, r.now()) < score(order[j].Usage, r.now()) })
	for _, e := range order {
		if ctx.Err() != nil {
			break
		}
		u, after, err := r.idleMeasure(ctx, e.OAuth)
		r.storeRenewed(p, e, after)
		if err != nil {
			continue
		}
		e.Usage = &u
		dead.markInvalid(cause.Error(), r.now())
		r.logf("account %s marked invalid and will not be used: %v", dead.label(), cause)
		if err := switchActive(r.dir, e.OAuth); err != nil {
			return active, u, fmt.Errorf("switch to account %s: %w", e.label(), err)
		}
		r.logf("switched to account %s", e.label())
		return e.key(), u, nil
	}
	return active, Usage{}, cause
}

// storeRenewed keeps the credential the CLI left behind after measuring e on
// the side, if it renewed the sign-in, and reports whether it did.
func (r *rotator) storeRenewed(p *Pool, e *Entry, after json.RawMessage) bool {
	var am, old oauthMeta
	if after == nil || json.Unmarshal(after, &am) != nil || am.key() != e.key() || am.validate(r.now()) != nil {
		return false
	}
	json.Unmarshal(e.OAuth, &old)
	if am.AccessToken == old.AccessToken && am.RefreshToken == old.RefreshToken {
		return false
	}
	p.upsert(after, am, r.now())
	return true
}

// cycle runs one capture / measure / rotate pass.
func (r *rotator) cycle(ctx context.Context) (err error) {
	sweep(r.dir)
	p, err := loadPool(r.dir)
	if err != nil {
		return err
	}
	// Whatever happens, keep what was captured and measured.
	defer func() {
		r.syncShare(p)
		r.logUsage(p)
		if serr := r.save(p); serr != nil {
			err = errors.Join(err, fmt.Errorf("save pool: %w", serr))
		}
	}()

	r.syncShare(p)
	for _, e := range p.checkEntries(r.now()) {
		r.logf("account %s marked invalid and will not be used: %s", e.label(), e.InvalidReason)
	}
	r.purge(p)

	active, err := r.capture(p)
	if errors.Is(err, errNoActive) {
		active, err = r.bootstrap(p, err)
	}
	if err != nil {
		return err
	}
	u, err := r.measureActive(ctx, p, active)
	if errors.Is(err, errSignedOut) {
		active, u, err = r.replaceSignedOut(ctx, p, active, err)
	}
	if err != nil {
		return err
	}
	r.logf("account %s: 5h %d%%, week %d%% (threshold %d%%)", p.label(active), u.SessionPct, u.WeekPct, r.threshold)
	// Before deciding: a rotation should see current figures of the others.
	r.measureIdle(ctx, p, active)
	if score(&u, r.now()) < r.threshold {
		r.lastWarn = time.Time{}
		return nil
	}

	// Rotate: try the following valid entries in order until one is below
	// the threshold. current is the account written to the credential file.
	orig, current := p.Credentials[p.find(active)], active
	for _, i := range candidates(len(p.Credentials), p.find(active)) {
		e := p.Credentials[i]
		if e.Invalid || score(e.Usage, r.now()) >= r.threshold {
			continue
		}
		if r.dryRun {
			r.logf("dry run: would switch to account %s", e.label())
			return nil
		}
		if err := switchActive(r.dir, e.OAuth); err != nil {
			return fmt.Errorf("switch to account %s: %w", e.key(), err)
		}
		current = e.key()
		r.logf("switched to account %s, checking its usage", e.label())
		cu, err := r.measureActive(ctx, p, e.key())
		switch {
		case err == nil:
		case errors.Is(err, errMeasure) && !errors.Is(err, errTransient) && ctx.Err() == nil:
			// The previous account was measured seconds ago, so the CLI and
			// the network work: this credential is the problem.
			e.markInvalid(err.Error(), r.now())
			r.logf("account %s marked invalid and will not be used: %v", e.label(), err)
			continue
		default:
			// Nothing learned about this credential; go back to the one that worked.
			if werr := switchActive(r.dir, orig.OAuth); werr != nil {
				return errors.Join(err, fmt.Errorf("switch back to account %s: %w", active, werr))
			}
			r.logf("switched back to account %s", p.label(active))
			return err
		}
		r.logf("account %s: 5h %d%%, week %d%%", e.label(), cu.SessionPct, cu.WeekPct)
		if score(&cu, r.now()) < r.threshold {
			r.lastWarn = time.Time{}
			return nil
		}
	}

	// Every valid credential is at or above the threshold: use the least-used one.
	valid := 0
	for _, e := range p.Credentials {
		if !e.Invalid {
			valid++
		}
	}
	be := p.Credentials[lowest(p, p.find(active), r.now())]
	if be.key() != current {
		if err := switchActive(r.dir, be.OAuth); err != nil {
			return fmt.Errorf("switch to account %s: %w", be.key(), err)
		}
		r.logf("switched to least-used account %s", be.label())
	} else if r.dryRun && be.key() != active {
		r.logf("dry run: would switch to least-used account %s", be.label())
	}
	if r.now().Sub(r.lastWarn) >= warnEvery {
		r.lastWarn = r.now()
		r.warn(fmt.Sprintf("all %d usable Claude credentials are at or above %d%% (%d invalid); using account %s at %d%%",
			valid, r.threshold, len(p.Credentials)-valid, be.label(), score(be.Usage, r.now())))
	}
	return nil
}
