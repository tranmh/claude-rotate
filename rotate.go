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

	// retestEvery is how long to wait after a test of a retired sign-in
	// that showed nothing.
	retestEvery = time.Hour

	defaultParkAfter  = 10 * time.Minute
	defaultShareEvery = 30 * time.Second

	// renewMargin: an access token that expires within this time is left
	// for Claude Code to renew while it runs, see claudeRenews.
	renewMargin = 5 * time.Minute
)

// reasonStaleDrain is why a sign-in is retired when it drained for longer
// than its access token lived, see endDrain.
const reasonStaleDrain = "its access token expired while Claude processes that held it were still running; one of them may have renewed it without saving the new tokens, and the copy in the pool would end the sign-in if it were used"

// reasonRefused is the verdict on a retired sign-in that failed its test,
// see testRetired. Both reasons are compared as text, also by other PCs
// through the share: do not reword them.
const reasonRefused = "its access token expired while Claude processes that held it were still running, and the server refused it when it was tested afterwards"

// score is the figure compared with the threshold: the higher of the 5-hour
// and weekly percentages. A stored figure older than its own window has
// reset since, so it counts as 0; so does an account never measured.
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

// candidates lists the other indexes in rotation order: the ones after
// active, wrapping around to the start.
func candidates(n, active int) []int {
	var out []int
	for step := 1; step < n; step++ {
		out = append(out, (active+step)%n)
	}
	return out
}

type rotator struct {
	dir       string
	threshold int
	dryRun    bool
	measure   measureFunc
	now       func() time.Time
	logf      func(format string, args ...any)
	warn      func(msg string) // a log line and a desktop notification
	lastWarn  time.Time        // last warning that every account is full

	purgeAfter time.Duration // delete entries invalid for longer than this; 0 = never

	// Accounts that are not active here are measured when their figure,
	// from this machine or through the share from another, is older than
	// idleEvery. idleEvery 0 turns this off. idleMeasure also measures the
	// candidates of a rotation and the witness for a signed-out sign-in.
	idleMeasure idleMeasureFunc
	idleEvery   time.Duration
	idleTried   map[acctKey]time.Time // last attempt, so a failing check is not repeated every cycle

	share      *share // nil when no network share is configured
	shareState string

	// procs lists the Claude Code processes of this user, without the ones
	// the rotator started itself. ok is false when the list cannot be read.
	procs func() (pids []int, ok bool)

	pcID, pcName string        // who this PC is in claims; read from idFileName when empty
	parkAfter    time.Duration // give the sign-in back after this long without a Claude process; 0 = 10 minutes, negative = never
	shareEvery   time.Duration // the fast check reads the share at most this often; 0 = 30 seconds

	started    bool                 // the start-up checks have run
	knowFile   bool                 // the credential file has been looked at since the start
	fileID     string               // the sign-in this PC has in its credential file
	emptied    bool                 // the rotator emptied the credential file itself
	lastShare  time.Time            // when the share was last read
	lastClaude time.Time            // when a Claude process was last seen
	drains     map[string][]int     // draining sign-in -> the processes that may still hold it
	lastWait   time.Time            // last warning that no sign-in is free
	measured   map[string]time.Time // sign-in -> last successful measurement on the side
	waitRenew  string               // the active sign-in is not measured until Claude renews it
	retested   map[string]time.Time // retired sign-in -> last test of it
	emptiedID  string               // the sign-in that was in the credential file when this rotator emptied it
}

// parkDelay returns how long Claude must not have run before the sign-in is
// given back; negative means never.
func (r *rotator) parkDelay() time.Duration {
	if r.parkAfter != 0 {
		return r.parkAfter
	}
	return defaultParkAfter
}

func (r *rotator) shareInterval() time.Duration {
	if r.shareEvery > 0 {
		return r.shareEvery
	}
	return defaultShareEvery
}

// ensureIdentity reads or creates the identity of this PC.
func (r *rotator) ensureIdentity() error {
	if r.pcID != "" {
		if r.pcName == "" {
			r.pcName = r.pcID
		}
		return nil
	}
	id, err := loadIdentity(r.dir)
	if err != nil {
		return fmt.Errorf("identity of this PC: %w", err)
	}
	r.pcID, r.pcName = id.ID, id.Name
	return nil
}

// claudeProcs returns the Claude processes of this user. Without a way to
// list them, ok is false and Claude counts as running.
func (r *rotator) claudeProcs() (pids []int, ok bool) {
	if r.procs == nil {
		return nil, false
	}
	return r.procs()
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
	accts := p.accounts()
	if len(accts) == 0 {
		return
	}
	var active acctKey
	if e := r.activeHeld(p); e != nil && e.ID == r.fileID {
		active = e.key()
	}
	parts := make([]string, 0, len(accts))
	for _, k := range accts {
		s := p.label(k)
		if u := p.accountUsage(k); u == nil {
			s += " not measured yet"
		} else {
			s += fmt.Sprintf(" 5h %d%% week %d%% (%s)", u.SessionPct, u.WeekPct, ago(r.now().Sub(u.MeasuredAt)))
		}
		if k == active {
			s += " active"
		}
		invalid := true
		for _, e := range p.entriesOf(k) {
			invalid = invalid && e.Invalid
		}
		if invalid {
			s += " invalid"
		}
		parts = append(parts, s)
	}
	r.logf("usage: %s", strings.Join(parts, " | "))
}

// purge deletes long-invalid entries from the pool and logs each one.
func (r *rotator) purge(p *Pool) {
	for _, e := range p.purgeInvalid(r.now(), r.purgeAfter) {
		r.logf("deleted %s: invalid for more than %s", e.signIn(), r.purgeAfter)
	}
}

func (r *rotator) save(p *Pool) error {
	if r.dryRun {
		return nil
	}
	return savePool(r.dir, p)
}

// activeHeld returns the sign-in this PC holds as active, preferring the one
// in its credential file, or nil.
func (r *rotator) activeHeld(p *Pool) *Entry {
	var found *Entry
	for _, e := range p.held(r.pcID) {
		if e.Claim.State == claimActive {
			if e.ID == r.fileID {
				return e
			}
			if found == nil {
				found = e
			}
		}
	}
	return found
}

// freeSignIn returns a sign-in of account k that may be handed out, or nil.
func (r *rotator) freeSignIn(p *Pool, k acctKey) *Entry {
	for _, e := range p.entriesOf(k) {
		if e.usable() {
			return e
		}
	}
	return nil
}

// releaseClaim gives sign-in e back and logs it.
func (r *rotator) releaseClaim(p *Pool, e *Entry) error {
	err := r.setClaim(p, e.ID, "")
	switch {
	case err == nil:
		r.logf("released %s", e.signIn())
		delete(r.drains, e.ID)
	case errors.Is(err, errDryRun):
		r.logf("dry run: would release %s", e.signIn())
	default:
		r.logf("could not release %s, will retry: %v", e.signIn(), err)
	}
	return err
}

// emptyFile takes the sign-in out of the credential file: its claudeAiOauth
// key is removed and Claude Code forgets the account. A PC that holds no
// claim must hold no credential.
func (r *rotator) emptyFile(why string) error {
	if r.dryRun {
		r.logf("dry run: would empty the credential file: %s", why)
		return nil
	}
	if err := clearActive(r.dir); err != nil {
		return fmt.Errorf("empty the credential file: %w", err)
	}
	r.emptiedID, r.fileID, r.emptied = r.fileID, "", true
	r.logf("emptied the credential file: %s", why)
	return nil
}

// fill writes sign-in e, which this PC holds, into the credential file.
func (r *rotator) fill(e *Entry) error {
	if r.dryRun {
		r.logf("dry run: would write %s into the credential file", e.signIn())
		return nil
	}
	if err := switchActive(r.dir, e.OAuth); err != nil {
		return fmt.Errorf("write %s into the credential file: %w", e.signIn(), err)
	}
	r.fileID, r.emptied = e.ID, false
	return nil
}

// watch is the fast check, run every two seconds and at the start of every
// check. It never runs the CLI. It compares the credential file and the
// Claude processes of this PC with the claims in the pool and acts on what
// changed: it stores a renewed sign-in at once, captures a new /login,
// gives a PC on which Claude starts a free sign-in, carries out a -switch,
// gives a sign-in back when Claude has not run for a while, and ends draining.
func (r *rotator) watch() (err error) {
	if err := r.ensureIdentity(); err != nil {
		return err
	}
	p, err := loadPool(r.dir)
	if err != nil {
		return err
	}
	defer func() {
		if p.changed() {
			if serr := r.save(p); serr != nil {
				err = errors.Join(err, fmt.Errorf("save pool: %w", serr))
			}
		}
	}()
	return r.watchPool(p, false)
}

// watchPool is the fast check on pool p; synced says that p was merged with
// the share a moment ago.
func (r *rotator) watchPool(p *Pool, synced bool) error {
	now := r.now()
	pids, known := r.claudeProcs()
	if !known || len(pids) > 0 || !r.started {
		r.lastClaude = now
	}
	if !synced && (!r.started || (r.share != nil && now.Sub(r.lastShare) >= r.shareInterval())) {
		r.syncShare(p)
	}
	if !r.started {
		r.startup(p)
		r.started = true
	}
	err := r.watchFile(p, pids, known)
	r.knowFile = r.knowFile || err == nil
	r.watchSwitch(p, err)
	r.watchClaims(p, pids, known)
	return err
}

// startup runs at the first fast check after the rotator started. A
// measuring claim of this PC is left over from a check that was cut short.
// A credential file that holds a sign-in of the pool is kept only if the
// pool, which has just been merged with the share if it could be read,
// shows this PC's claim on it; otherwise the claim was released while the
// rotator was not running and the file is emptied.
func (r *rotator) startup(p *Pool) {
	for _, e := range p.held(r.pcID) {
		if e.Claim.State == claimMeasuring {
			r.releaseClaim(p, e)
		}
	}
	_, meta, err := readActive(r.dir)
	if err != nil {
		return
	}
	e := p.byTokens(meta.AccessToken, meta.RefreshToken)
	switch {
	case e == nil:
		return // unknown tokens: watchFile decides what they are
	case e.heldBy(r.pcID):
		r.fileID = e.ID
		return
	case e.Claim == nil && e.ClaimRev == 0:
		// Never held by any PC, as after the migration from version 1:
		// the fast check takes it like any free sign-in in the file.
		return
	}
	holder := "no PC holds it any more"
	if e.Claim != nil {
		holder = e.Claim.Name + " holds it"
	}
	msg := fmt.Sprintf("this PC no longer holds %s, which is in its credential file (%s)", e.signIn(), holder)
	if r.emptyFile(msg) == nil {
		r.warn(msg + "; emptied the file. Restart Claude Code on this PC.")
	}
}

// watchFile compares the credential file with the pool.
func (r *rotator) watchFile(p *Pool, pids []int, known bool) error {
	raw, meta, err := readActive(r.dir)
	if errors.Is(err, errNoActive) {
		return r.watchEmpty(p, pids, known)
	}
	if err != nil {
		return fmt.Errorf("read active credential: %w", err)
	}
	if e := p.byTokens(meta.AccessToken, meta.RefreshToken); e != nil {
		return r.knownInFile(p, e, pids, known)
	}
	if err := meta.validate(r.now()); err != nil {
		// Nothing that can be used or stored: like an empty file, but
		// not a /logout.
		if !r.emptied {
			r.logf("the credential in %s cannot be used: %v", activeFileName, err)
		}
		r.emptied = true
		return r.watchEmpty(p, pids, known)
	}
	mine := r.activeHeld(p)
	if mine != nil && mine.key() == meta.key() {
		// Claude Code renewed the sign-in this PC holds, or a /login as
		// the same account replaced it: either way it is this PC's.
		var old oauthMeta
		json.Unmarshal(mine.OAuth, &old)
		what := "renewed"
		if old.RefreshTokenExpiresAt != meta.RefreshTokenExpiresAt {
			what = "replaced by a new /login"
		}
		if r.dryRun {
			r.logf("dry run: would store %s, %s on this PC", mine.signIn(), what)
			return nil
		}
		mine.store(raw, meta, r.now())
		r.fileID, r.emptied = mine.ID, false
		r.logf("%s was %s on this PC; stored it", mine.signIn(), what)
		r.syncShare(p)
		return nil
	}
	if fe := p.byID(r.fileID); fe != nil && !fe.heldBy(r.pcID) && fe.key() == meta.key() {
		// Claude Code renewed a sign-in that was taken from this PC.
		return r.releasedHere(fe)
	}
	// A sign-in nobody knows: a /login as an account this PC does not hold.
	if r.dryRun {
		r.logf("dry run: would capture a new sign-in of account %s", meta.key())
		return nil
	}
	e, err := r.addClaimed(p, p.newSignIn(raw, meta, r.now()))
	if err != nil {
		return err
	}
	p.learnNames(statePath(r.dir))
	r.fileID, r.emptied = e.ID, false
	r.lastClaude = r.now() // the user is at the PC and about to use it
	r.logf("captured new %s (%s), held by this PC; the pool now has %d sign-ins", e.signIn(), meta.SubscriptionType, len(p.Credentials))
	if mine != nil {
		r.drain(p, mine, pids, known)
	}
	return nil
}

// knownInFile handles a credential file that holds sign-in e of the pool.
func (r *rotator) knownInFile(p *Pool, e *Entry, pids []int, known bool) error {
	switch {
	case e.heldBy(r.pcID) && e.Invalid:
		r.fileID = e.ID
		return r.dropActive(p, e, pids, known)
	case e.heldBy(r.pcID):
		r.fileID, r.emptied = e.ID, false
		if e.Claim.State != claimActive {
			r.setClaim(p, e.ID, claimActive)
		}
		return nil
	case e.Claim != nil:
		msg := fmt.Sprintf("%s is in this PC's credential file, but %s holds it", e.signIn(), e.Claim.Name)
		if err := r.emptyFile(msg); err != nil {
			return err
		}
		r.warn(msg + "; emptied the file, so the sign-in is used on one PC only")
		return r.watchEmpty(p, pids, known)
	case e.ID == r.fileID:
		return r.releasedHere(e)
	case e.Invalid:
		if err := r.emptyFile(fmt.Sprintf("%s is invalid: %s", e.signIn(), e.InvalidReason)); err != nil {
			return err
		}
		return r.watchEmpty(p, pids, known)
	}
	// A free sign-in in the file, for example after the migration from
	// version 1: this PC may have it if the share confirms the claim.
	err := r.setClaim(p, e.ID, claimActive)
	var held *heldError
	switch {
	case err == nil:
		r.fileID, r.emptied = e.ID, false
		r.logf("took %s, which is in the credential file and was free", e.signIn())
		if old := r.activeHeld(p); old != nil && old.ID != e.ID {
			r.drain(p, old, pids, known)
		}
		return nil
	case errors.Is(err, errDryRun):
		r.logf("dry run: would take %s, which is in the credential file", e.signIn())
		return nil
	case errors.As(err, &held):
		msg := fmt.Sprintf("%s is in this PC's credential file, but %s holds it", e.signIn(), held.claim.Name)
		if err := r.emptyFile(msg); err != nil {
			return err
		}
		r.warn(msg + "; emptied the file, so the sign-in is used on one PC only")
	default:
		if err := r.emptyFile(fmt.Sprintf("%s is in the credential file, but this PC's claim on it cannot be confirmed: %v", e.signIn(), err)); err != nil {
			return err
		}
	}
	return r.watchEmpty(p, pids, known)
}

// releasedHere deals with a sign-in that was taken from this PC with
// -release while it was in the credential file: it is emptied, and the user
// is told, because an open Claude window may still use the sign-in.
func (r *rotator) releasedHere(e *Entry) error {
	msg := fmt.Sprintf("the claim of this PC on %s was released from another PC (claude-rotate -release)", e.signIn())
	if err := r.emptyFile(msg); err != nil {
		return err
	}
	delete(r.drains, e.ID)
	r.warn(msg + "; emptied the credential file. Restart Claude Code on this PC.")
	return nil
}

// watchEmpty handles a credential file that holds no usable credential.
func (r *rotator) watchEmpty(p *Pool, pids []int, known bool) error {
	running := !known || len(pids) > 0
	// Normally this PC holds at most one sign-in as active; after releases
	// that failed while the share was away it can be several. Only the one
	// known to have been in the file can have been signed out.
	var held []*Entry
	for _, e := range p.held(r.pcID) {
		if e.Claim.State == claimActive {
			held = append(held, e)
		}
	}
	for _, mine := range held {
		inFile := mine.ID == r.fileID && r.knowFile
		switch {
		case mine.ID == r.emptiedID && r.emptied && running && !mine.Invalid:
			// This PC gave the sign-in back but could not release the
			// claim, and Claude has started again: it may have it back.
			if err := r.fill(mine); err != nil {
				return err
			}
			r.logf("Claude started again; put %s back into the credential file", mine.signIn())
			return nil
		case r.emptied || mine.Invalid:
			r.releaseClaim(p, mine)
		case !inFile:
			// Emptied while the rotator was not running, by a /logout or
			// by hand, or left over from a release that failed; there is
			// no telling which.
			r.logf("the credential file holds no sign-in, but this PC holds %s", mine.signIn())
			r.releaseClaim(p, mine)
		default:
			// A /logout on this PC ended the sign-in.
			mine.markInvalid("signed out with /logout on "+r.pcName, r.now())
			r.logf("%s was signed out with /logout on this PC and is marked invalid", mine.signIn())
			r.releaseClaim(p, mine)
		}
	}
	if r.activeHeld(p) != nil {
		return nil // the share is away: keep it until it is back
	}
	r.fileID = ""
	if !running {
		return nil
	}
	return r.assign(p)
}

// assign gives this PC, on which Claude runs and which holds no sign-in,
// the best free sign-in: of the accounts below the threshold the one with
// the lowest usage, else the least used one. It is not measured first,
// because the fast check never runs the CLI; the next check measures it.
func (r *rotator) assign(p *Pool) error {
	for _, id := range r.preferred(p) {
		e := p.byID(id)
		if e == nil || !e.usable() {
			continue
		}
		err := r.setClaim(p, id, claimActive)
		var held *heldError
		switch {
		case err == nil:
		case errors.Is(err, errDryRun):
			r.logf("dry run: would take %s", e.signIn())
			return nil
		case errors.As(err, &held) || errors.Is(err, errGone):
			continue // another PC took it a moment ago
		default:
			return nil // the share is away: nobody takes anything
		}
		e = p.byID(id)
		if err := r.fill(e); err != nil {
			r.releaseClaim(p, e)
			return err
		}
		r.logf("Claude is running and this PC held no sign-in; took %s", e.signIn())
		r.lastWait = time.Time{}
		return nil
	}
	r.waitWarning(p)
	return nil
}

// preferred returns the ids of the usable sign-ins, best first: accounts
// below the threshold before the others, then by lowest usage.
func (r *rotator) preferred(p *Pool) []string {
	now := r.now()
	type cand struct {
		id    string
		score int
	}
	var cs []cand
	for _, e := range p.Credentials {
		if e.usable() {
			cs = append(cs, cand{e.ID, score(p.accountUsage(e.key()), now)})
		}
	}
	sort.SliceStable(cs, func(i, j int) bool {
		fi, fj := cs[i].score < r.threshold, cs[j].score < r.threshold
		if fi != fj {
			return fi
		}
		return cs[i].score < cs[j].score
	})
	ids := make([]string, len(cs))
	for i, c := range cs {
		ids[i] = c.id
	}
	return ids
}

// waitWarning tells the user, at most once an hour, that Claude runs on
// this PC but every sign-in is held elsewhere, who holds what, and which
// account one more /login would help most.
func (r *rotator) waitWarning(p *Pool) {
	if r.now().Sub(r.lastWait) < warnEvery {
		return
	}
	r.lastWait = r.now()
	var held []string
	for _, e := range p.Credentials {
		if e.Claim != nil {
			held = append(held, fmt.Sprintf("%s holds %s (%s)", e.Claim.Name, e.signIn(), e.Claim.State))
		}
	}
	msg := "Claude is running on this PC, but no sign-in is free"
	if len(held) > 0 {
		msg += ": " + strings.Join(held, "; ")
	}
	best, found := acctKey{}, false
	for _, k := range p.accounts() {
		if !found || score(p.accountUsage(k), r.now()) < score(p.accountUsage(best), r.now()) {
			best, found = k, true
		}
	}
	if found {
		msg += fmt.Sprintf(". Run /login as account %s once more on this PC to add a sign-in for it", p.label(best))
	} else {
		msg += ". Run /login on this PC to add a sign-in"
	}
	r.warn(msg)
}

// drain marks sign-in e, which this PC has just replaced in its credential
// file, as draining: Claude processes that were running when it was
// replaced may still hold it in memory, so it stays claimed until all of
// them have exited. Without any, it is released at once.
func (r *rotator) drain(p *Pool, e *Entry, pids []int, known bool) {
	if known && len(pids) == 0 {
		r.releaseClaim(p, e)
		return
	}
	if err := r.setClaim(p, e.ID, claimDraining); err != nil {
		r.logf("%s stays active for now: %v", e.signIn(), err)
		return
	}
	if known {
		if r.drains == nil {
			r.drains = map[string][]int{}
		}
		r.drains[e.ID] = pids
	}
	r.logf("%s drains: this PC keeps it until the %d Claude processes that were running have exited", e.signIn(), len(pids))
}

// watchClaims goes through the claims of this PC: leftover measuring
// claims are released, a replaced active sign-in drains, the sign-in in the
// credential file is given back when Claude has not run for a while, and a
// draining sign-in is released once its processes have exited.
func (r *rotator) watchClaims(p *Pool, pids []int, known bool) {
	now := r.now()
	var ids []string
	for _, e := range p.held(r.pcID) {
		ids = append(ids, e.ID)
	}
	for _, id := range ids {
		e := p.byID(id)
		if e == nil || !e.heldBy(r.pcID) {
			continue
		}
		switch e.Claim.State {
		case claimMeasuring:
			// No measurement runs between checks.
			r.releaseClaim(p, e)
		case claimActive:
			switch {
			case r.fileID != "" && e.ID != r.fileID:
				r.drain(p, e, pids, known)
			case e.ID == r.fileID && known && len(pids) == 0 && r.parkDelay() > 0 && now.Sub(r.lastClaude) >= r.parkDelay():
				r.park(p, e)
			}
		case claimDraining:
			if !known {
				continue
			}
			live, ok := r.drains[e.ID]
			if !ok {
				// After a restart nobody knows which processes held it:
				// assume all that run now.
				live = pids
			}
			var still []int
			for _, pid := range live {
				for _, q := range pids {
					if pid == q {
						still = append(still, pid)
						break
					}
				}
			}
			if r.drains == nil {
				r.drains = map[string][]int{}
			}
			r.drains[e.ID] = still
			if len(still) == 0 {
				r.endDrain(p, e)
			}
		}
	}
}

// park gives the sign-in in the credential file back after Claude has not
// run for parkAfter. The file is emptied first, so a Claude that starts in
// between finds nothing rather than a sign-in that is about to go.
func (r *rotator) park(p *Pool, e *Entry) {
	if r.emptyFile(fmt.Sprintf("Claude has not run on this PC for %s; giving %s back", r.parkDelay(), e.signIn())) != nil {
		return
	}
	r.releaseClaim(p, e)
}

// endDrain releases a sign-in whose processes have all exited. If its
// access token expired while they ran, one of them may have renewed it and
// kept the new tokens to itself: the refresh token in the pool may then be
// spent, and using it would end the sign-in. Such a sign-in is retired; the
// next check tests it once, see testRetired.
func (r *rotator) endDrain(p *Pool, e *Entry) {
	var m oauthMeta
	json.Unmarshal(e.OAuth, &m)
	if !e.Invalid && m.ExpiresAt > 0 && int64(m.ExpiresAt) <= r.now().UnixMilli() {
		e.markInvalid(reasonStaleDrain, r.now())
		r.logf("%s is retired: %s", e.signIn(), reasonStaleDrain)
	}
	if r.releaseClaim(p, e) == nil {
		delete(r.drains, e.ID)
	}
}

// dropActive takes an invalid sign-in that this PC holds out of use: the
// file is emptied, the claim released, and Claude, if it runs, gets
// another sign-in.
func (r *rotator) dropActive(p *Pool, e *Entry, pids []int, known bool) error {
	if err := r.emptyFile(fmt.Sprintf("%s is invalid: %s", e.signIn(), e.InvalidReason)); err != nil {
		return err
	}
	return r.watchEmpty(p, pids, known)
}

// claudeRenews reports whether the CLI must not be run with the active
// sign-in right now: its access token has expired, or is about to, and a
// Claude process is running. The CLI would renew the sign-in, and an open
// Claude session that still holds the old refresh token would then use a
// spent one, which ends the sign-in. Claude renews it itself, and the fast
// check stores the result.
func (r *rotator) claudeRenews(e *Entry) bool {
	var m oauthMeta
	json.Unmarshal(e.OAuth, &m)
	if int64(m.ExpiresAt) > r.now().Add(renewMargin).UnixMilli() {
		return false
	}
	pids, known := r.claudeProcs()
	return !known || len(pids) > 0
}

// measureActive measures the sign-in in the credential file, stores the
// figure for its account and keeps the credential the CLI left behind,
// because the CLI may have renewed it.
func (r *rotator) measureActive(ctx context.Context, p *Pool, act *Entry) (Usage, error) {
	u, err := r.measure(ctx)
	if err != nil {
		return u, fmt.Errorf("%w: %w", errMeasure, err)
	}
	raw, meta, err := readActive(r.dir)
	if err != nil {
		return u, fmt.Errorf("read active credential: %w", err)
	}
	if meta.key() != act.key() {
		return u, fmt.Errorf("active account changed from %s to %s during measurement", act.key(), meta.key())
	}
	if a, rt := act.tokens(); (a != meta.AccessToken || rt != meta.RefreshToken) && meta.validate(r.now()) == nil {
		act.store(raw, meta, r.now())
		r.logf("%s was renewed during the check; stored it", act.signIn())
	}
	p.setUsage(act.key(), u)
	act.checked(r.now()) // it just worked
	return u, nil
}

// measureFree measures a free sign-in on the side: it claims it as
// measuring, measures it in a throwaway directory and keeps the credential
// the CLI renewed. If the claim cannot be taken, e is nil and err says why.
// Otherwise the claim stays for the caller to change or release, also when
// the measurement failed.
func (r *rotator) measureFree(ctx context.Context, p *Pool, id string) (e *Entry, u Usage, renewed bool, err error) {
	if err := r.setClaim(p, id, claimMeasuring); err != nil {
		return nil, Usage{}, false, err
	}
	e = p.byID(id)
	// Measured a moment ago in the same check: the figure is current and
	// the sign-in known to work, so the CLI need not run again.
	if t, ok := r.measured[id]; ok && r.now().Sub(t) < time.Minute {
		if u := p.accountUsage(e.key()); u != nil {
			return e, *u, false, nil
		}
	}
	u, after, err := r.idleMeasure(ctx, e.OAuth)
	// Keep a renewed credential even when the measurement failed: the
	// copy in the pool may no longer be accepted.
	if renewed = r.storeRenewed(e, after); renewed {
		r.logf("%s was renewed during the check; stored the new copy", e.signIn())
	}
	if err == nil {
		if r.measured == nil {
			r.measured = map[string]time.Time{}
		}
		r.measured[id] = r.now()
		e.checked(r.now())
	}
	return e, u, renewed, err
}

// measureIdle measures the accounts other than the active one whose last
// figure is older than idleEvery and that have a free sign-in to measure
// with. An account that is active on another machine gets a fresh figure
// through the share every few minutes, so this reaches only accounts that
// no machine is measuring. A sign-in the CLI cannot sign in with is marked
// invalid; any other failure is only logged.
func (r *rotator) measureIdle(ctx context.Context, p *Pool, active acctKey) {
	if r.idleMeasure == nil || r.idleEvery <= 0 {
		return
	}
	for _, k := range p.accounts() {
		if ctx.Err() != nil {
			return
		}
		if k == active {
			continue
		}
		if u := p.accountUsage(k); u != nil && r.now().Sub(u.MeasuredAt) < r.idleEvery {
			continue
		}
		if t, ok := r.idleTried[k]; ok && r.now().Sub(t) < r.idleEvery {
			continue
		}
		free := r.freeSignIn(p, k)
		if free == nil {
			continue
		}
		if r.dryRun {
			r.logf("dry run: would measure account %s, which is not active", p.label(k))
			continue
		}
		if r.idleTried == nil {
			r.idleTried = map[acctKey]time.Time{}
		}
		r.idleTried[k] = r.now()
		e, u, renewed, err := r.measureFree(ctx, p, free.ID)
		if e == nil {
			if errors.Is(err, errShareAway) {
				return
			}
			continue
		}
		switch {
		case err == nil:
			p.setUsage(k, u)
			r.logf("account %s (not active): 5h %d%%, week %d%%", p.label(k), u.SessionPct, u.WeekPct)
		case errors.Is(err, errSignedOut) && !renewed && ctx.Err() == nil:
			// The active account was measured a moment ago, so the CLI and
			// the network work. If the CLI could not sign in with this
			// sign-in and did not renew it either, the server has refused it.
			e.markInvalid(err.Error(), r.now())
			r.logf("%s (not active) marked invalid and will not be used: %v", e.signIn(), err)
		default:
			r.logf("account %s (not active): usage not measured: %v", p.label(k), err)
		}
		r.releaseClaim(p, e)
	}
}

// testRetired tries each retired sign-in (see endDrain) once. The processes
// that held it have exited and no PC holds it, so nobody can be hurt if its
// refresh token turns out to be spent. If the CLI can sign in with it, the
// renewed copy is stored and the sign-in is free again. If the server
// refuses it, only a new /login helps, and purgeInvalid deletes it soon. A
// test that shows neither is repeated after retestEvery. The caller has just
// measured the active account, which proves that the CLI and the network work.
func (r *rotator) testRetired(ctx context.Context, p *Pool) {
	if r.idleMeasure == nil {
		return
	}
	var ids []string
	for _, e := range p.Credentials {
		if e.retired() && e.Claim == nil {
			ids = append(ids, e.ID)
		}
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if t, ok := r.retested[id]; ok && r.now().Sub(t) < retestEvery {
			continue
		}
		if r.dryRun {
			r.logf("dry run: would test the retired %s", p.byID(id).signIn())
			continue
		}
		e, u, renewed, err := r.measureFree(ctx, p, id)
		if e == nil {
			if errors.Is(err, errShareAway) {
				return
			}
			continue // another PC tests it, or has done so
		}
		if r.retested == nil {
			r.retested = map[string]time.Time{}
		}
		r.retested[id] = r.now()
		if err == nil {
			p.setUsage(e.key(), u)
		}
		switch {
		case err == nil || renewed:
			r.logf("the retired %s still works and can be used again", e.signIn())
		case errors.Is(err, errSignedOut) && ctx.Err() == nil:
			e.markInvalid(reasonRefused, r.now())
			r.logf("the retired %s was tested and refused; the account needs a new /login if it has no other sign-in: %v", e.signIn(), err)
		default:
			r.logf("the retired %s could not be tested, will retry: %v", e.signIn(), err)
		}
		r.releaseClaim(p, e)
	}
}

// replaceSignedOut deals with an active sign-in the CLI cannot sign in
// with, for example after a /logout elsewhere ended it. That alone proves
// nothing: a CLI that changed what it prints would look the same. So free
// sign-ins of other accounts are measured on the side, and the first one
// that answers is the witness that the CLI works. Only then is the active
// sign-in marked invalid and the witness made the active one.
func (r *rotator) replaceSignedOut(ctx context.Context, p *Pool, act *Entry, cause error) (*Entry, Usage, error) {
	if r.idleMeasure == nil || r.dryRun {
		return act, Usage{}, cause
	}
	now := r.now()
	var ids []string
	for _, e := range p.Credentials {
		if e.ID != act.ID && e.usable() {
			ids = append(ids, e.ID)
		}
	}
	sort.SliceStable(ids, func(i, j int) bool {
		return score(p.accountUsage(p.byID(ids[i]).key()), now) < score(p.accountUsage(p.byID(ids[j]).key()), now)
	})
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		e, u, _, err := r.measureFree(ctx, p, id)
		if e == nil {
			if errors.Is(err, errShareAway) {
				break
			}
			continue
		}
		if err != nil {
			r.releaseClaim(p, e)
			continue
		}
		p.setUsage(e.key(), u)
		if a := p.byID(act.ID); a != nil {
			act = a
		}
		act.markInvalid(cause.Error(), now)
		r.logf("%s marked invalid and will not be used: %v", act.signIn(), cause)
		if err := r.switchTo(p, e, act); err != nil {
			return act, u, err
		}
		return p.byID(e.ID), u, nil
	}
	return act, Usage{}, cause
}

// storeRenewed keeps the credential the CLI left behind after measuring e
// on the side, if it renewed the sign-in, and reports whether it did.
func (r *rotator) storeRenewed(e *Entry, after json.RawMessage) bool {
	var am oauthMeta
	if after == nil || json.Unmarshal(after, &am) != nil || am.key() != e.key() || am.validate(r.now()) != nil {
		return false
	}
	if a, rt := e.tokens(); am.AccessToken == a && am.RefreshToken == rt {
		return false
	}
	e.store(after, am, r.now())
	return true
}

// switchTo makes sign-in e, which this PC holds as measuring and has just
// found below the threshold, the active one: its claim becomes active, it
// is written into the credential file, and the sign-in it replaces drains.
func (r *rotator) switchTo(p *Pool, e, old *Entry) error {
	if err := r.setClaim(p, e.ID, claimActive); err != nil {
		r.releaseClaim(p, e)
		return fmt.Errorf("switch to %s: %w", e.signIn(), err)
	}
	e = p.byID(e.ID)
	if err := r.fill(e); err != nil {
		return err
	}
	r.logf("switched to %s", e.signIn())
	// Listed after the write: a process that starts later reads the new
	// sign-in.
	pids, known := r.claudeProcs()
	if o := p.byID(old.ID); o != nil && o.heldBy(r.pcID) {
		if o.Invalid {
			r.releaseClaim(p, o)
		} else {
			r.drain(p, o, pids, known)
		}
	}
	return nil
}

// cycle runs one check: the fast check, a sync with the share, and, if this
// PC holds a sign-in, measuring and rotating.
func (r *rotator) cycle(ctx context.Context) (err error) {
	sweep(r.dir)
	if err := r.ensureIdentity(); err != nil {
		return err
	}
	p, err := loadPool(r.dir)
	if err != nil {
		return err
	}
	// Whatever happens, keep what was measured.
	defer func() {
		r.syncShare(p)
		r.logUsage(p)
		if p.changed() {
			if serr := r.save(p); serr != nil {
				err = errors.Join(err, fmt.Errorf("save pool: %w", serr))
			}
		}
	}()

	r.syncShare(p)
	if err := r.watchPool(p, true); err != nil {
		return err
	}
	p.learnNames(statePath(r.dir))
	for _, e := range p.checkEntries(r.now()) {
		r.logf("%s marked invalid and will not be used: %s", e.signIn(), e.InvalidReason)
	}
	r.purge(p)

	act := r.activeHeld(p)
	if act == nil || act.ID != r.fileID {
		return nil // parked, or waiting for a free sign-in; the fast check deals with it
	}
	if act.Invalid {
		pids, known := r.claudeProcs()
		return r.dropActive(p, act, pids, known)
	}
	if r.claudeRenews(act) {
		if r.waitRenew != act.ID {
			r.waitRenew = act.ID
			r.logf("%s is not measured until Claude Code renews it: its access token has expired, and renewing it here would leave the running Claude with a spent refresh token", act.signIn())
		}
		r.measureIdle(ctx, p, act.key())
		return nil
	}
	r.waitRenew = ""
	u, err := r.measureActive(ctx, p, act)
	if errors.Is(err, errSignedOut) {
		act, u, err = r.replaceSignedOut(ctx, p, act, err)
	}
	if err != nil {
		return err
	}
	r.logf("account %s: 5h %d%%, week %d%% (threshold %d%%)", p.label(act.key()), u.SessionPct, u.WeekPct, r.threshold)
	// Before deciding: a rotation should see current figures of the others.
	r.testRetired(ctx, p)
	r.measureIdle(ctx, p, act.key())
	if score(&u, r.now()) < r.threshold {
		r.lastWarn = time.Time{}
		return nil
	}
	return r.rotate(ctx, p, act, u)
}

// rotate switches away from an account at or above the threshold. The
// other accounts are tried in pool order after the active one; one is
// switched to only if it has a free sign-in that, measured on the side
// under a measuring claim, is below the threshold. Nothing unmeasured is
// written into the credential file.
func (r *rotator) rotate(ctx context.Context, p *Pool, act *Entry, u Usage) error {
	now := r.now()
	accts := p.accounts()
	cur := 0
	for i, k := range accts {
		if k == act.key() {
			cur = i
		}
	}
	var heldBack []acctKey // below the threshold, but every sign-in is held elsewhere
	for _, i := range candidates(len(accts), cur) {
		k := accts[i]
		if score(p.accountUsage(k), now) >= r.threshold {
			continue
		}
		free := r.freeSignIn(p, k)
		if free == nil {
			for _, e := range p.entriesOf(k) {
				if !e.Invalid && !e.heldBy(r.pcID) {
					heldBack = append(heldBack, k)
					break
				}
			}
			continue
		}
		if r.dryRun {
			r.logf("dry run: would switch to %s", free.signIn())
			return nil
		}
		e, cu, renewed, err := r.measureFree(ctx, p, free.ID)
		if e == nil {
			if errors.Is(err, errShareAway) {
				return fmt.Errorf("not rotating while the share is away: %w", err)
			}
			continue
		}
		switch {
		case err == nil:
			p.setUsage(k, cu)
			r.logf("account %s: 5h %d%%, week %d%%", p.label(k), cu.SessionPct, cu.WeekPct)
		case errors.Is(err, errTransient) || ctx.Err() != nil:
			// Nothing learned about this sign-in; stay where we are.
			r.releaseClaim(p, e)
			return fmt.Errorf("%w: %w", errMeasure, err)
		default:
			// The active sign-in was measured seconds ago, so the CLI and
			// the network work: this sign-in is the problem.
			if !renewed {
				e.markInvalid(err.Error(), now)
				r.logf("%s marked invalid and will not be used: %v", e.signIn(), err)
			}
			r.releaseClaim(p, e)
			continue
		}
		if score(&cu, now) >= r.threshold {
			r.releaseClaim(p, e)
			continue
		}
		if err := r.switchTo(p, e, act); err != nil {
			return err
		}
		r.lastWarn = time.Time{}
		return nil
	}

	// No other account is free and below the threshold. Use the least-used
	// account that has a free sign-in, if it is used less than this one.
	curScore := score(&u, now)
	best, found := acctKey{}, false
	for _, k := range accts {
		if k != act.key() && r.freeSignIn(p, k) != nil && (!found || score(p.accountUsage(k), now) < score(p.accountUsage(best), now)) {
			best, found = k, true
		}
	}
	using := act
	if found && score(p.accountUsage(best), now) < curScore && !r.dryRun {
		e, bu, _, err := r.measureFree(ctx, p, r.freeSignIn(p, best).ID)
		switch {
		case e == nil:
		case err == nil && score(&bu, now) < curScore:
			p.setUsage(best, bu)
			if err := r.switchTo(p, e, act); err != nil {
				return err
			}
			r.logf("switched to the least-used account %s", p.label(best))
			using, curScore = p.byID(e.ID), score(&bu, now)
		default:
			if err == nil {
				p.setUsage(best, bu)
			}
			r.releaseClaim(p, e)
		}
	}
	if r.now().Sub(r.lastWarn) < warnEvery {
		return nil
	}
	r.lastWarn = r.now()
	if len(heldBack) > 0 {
		var names []string
		for _, k := range heldBack {
			var holders []string
			for _, e := range p.entriesOf(k) {
				if e.Claim != nil {
					holders = append(holders, e.Claim.Name)
				}
			}
			names = append(names, fmt.Sprintf("%s (held by %s)", p.label(k), strings.Join(holders, ", ")))
		}
		verb := "is"
		if len(names) > 1 {
			verb = "are"
		}
		r.warn(fmt.Sprintf("account %s is at %d%%; %s %s below the threshold, but every sign-in of it is held by another PC. Run /login once more as such an account on this PC to add a sign-in",
			p.label(using.key()), curScore, strings.Join(names, " and "), verb))
		return nil
	}
	valid, invalid := 0, 0
	for _, k := range accts {
		ok := false
		for _, e := range p.entriesOf(k) {
			ok = ok || !e.Invalid
		}
		if ok {
			valid++
		} else {
			invalid++
		}
	}
	r.warn(fmt.Sprintf("all %d usable Claude accounts are at or above %d%% (%d invalid); using account %s at %d%%",
		valid, r.threshold, invalid, p.label(using.key()), curScore))
	return nil
}
