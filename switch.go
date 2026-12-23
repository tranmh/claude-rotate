package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// switchFileName carries a -switch request to the rotator that runs for the
// config directory, and its answer back. It holds no tokens.
const switchFileName = ".credentials.rotation.switch.json"

const (
	// switchExpiry is how long a request counts. One that nobody picked up
	// must not switch the account hours later, when a rotator starts.
	switchExpiry = 5 * time.Minute
	// switchWait is how long -switch waits for the answer. The rotator looks
	// every two seconds, but not while a check measures.
	switchWait = 3 * time.Minute
)

// switchRequest asks for account Account/Org to become the active one.
// The rotator answers by setting Done.
type switchRequest struct {
	ID      string    `json:"id"`
	Account string    `json:"accountUuid"`
	Org     string    `json:"organizationUuid,omitempty"`
	At      time.Time `json:"at"`

	Done    bool   `json:"done,omitempty"`
	OK      bool   `json:"ok,omitempty"`
	Message string `json:"message,omitempty"`
}

func readSwitch(dir string) (*switchRequest, error) {
	data, err := os.ReadFile(filepath.Join(dir, switchFileName))
	if err != nil {
		return nil, err
	}
	q := &switchRequest{}
	if err := json.Unmarshal(data, q); err != nil {
		return nil, fmt.Errorf("%s: %w", switchFileName, err)
	}
	return q, nil
}

func writeSwitch(dir string, q *switchRequest) error {
	data, err := json.Marshal(q)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, switchFileName), append(data, '\n'))
}

// pick returns the sign-in with which the PC with id pc can use account k,
// and describes the account's state on that PC. The sign-in is nil when
// there is none. It is the one this PC has active, else one that still
// drains here, else a free one. The reasons why there is none name each
// sign-in, because an account can have several in different states; the
// invalid ones come last.
func (p *Pool) pick(k acctKey, pc string, now time.Time) (e *Entry, state string) {
	var draining, free *Entry
	var why, invalid []string
	for _, e := range p.entriesOf(k) {
		name := "sign-in " + short(e.ID)
		switch {
		case e.Invalid:
			if e.retired() {
				// The full reason is long; -status prints it.
				invalid = append(invalid, name+" is retired until it has been tested (see -status)")
			} else {
				invalid = append(invalid, name+" is invalid: "+e.InvalidReason)
			}
		case e.usable():
			if free == nil {
				free = e
			}
		case !e.heldBy(pc):
			why = append(why, fmt.Sprintf("%s is held by %s (%s)", name, e.Claim.Name, e.Claim.State))
		case e.Claim.State == claimActive:
			return e, "active on this PC"
		case e.Claim.State == claimMeasuring:
			// Free again as soon as this PC's check is done.
			free = e
		default:
			// An open session still has it. While its access token lives
			// nobody has renewed it, so the copy in the pool is good;
			// after that the copy may be spent, see endDrain.
			var m oauthMeta
			json.Unmarshal(e.OAuth, &m)
			if int64(m.ExpiresAt) > now.Add(renewMargin).UnixMilli() {
				draining = e
			} else {
				why = append(why, name+" is draining on this PC with an expired access token")
			}
		}
	}
	switch {
	case draining != nil:
		return draining, "available"
	case free != nil:
		return free, "available"
	}
	return nil, "not available: " + strings.Join(append(why, invalid...), "; ")
}

// viewPool returns the pool as this PC sees it: the local file, merged with
// the share when one is configured. It writes nothing.
func viewPool(w io.Writer, r *rotator) (*Pool, error) {
	p, err := loadPool(r.dir)
	if err != nil || r.share == nil {
		return p, err
	}
	remote, err := r.share.read()
	if err != nil {
		fmt.Fprintf(w, "share %s cannot be read (%v); showing this PC's last copy\n\n", r.share.path, err)
		return p, nil
	}
	mergePools(p, remote)
	return p, nil
}

// printAccounts lists the accounts of the pool with the numbers -switch
// takes: 1 is the account that comes first in the pool file. For each it
// shows the last-known usage and when the 5-hour and the weekly window end.
func printAccounts(w io.Writer, r *rotator, p *Pool) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NO.\tACCOUNT\t5H\t5H ENDS\tWEEK\tWEEK ENDS\tMEASURED\tSTATE")
	for i, k := range p.accounts() {
		_, state := p.pick(k, r.pcID, r.now())
		usage := "-\t-\t-\t-\tnot yet"
		if u := p.accountUsage(k); u != nil {
			usage = fmt.Sprintf("%d%%\t%s\t%d%%\t%s\t%s",
				u.SessionPct, windowEnd(u.SessionResets, u.MeasuredAt, r.now()),
				u.WeekPct, windowEnd(u.WeekResets, u.MeasuredAt, r.now()),
				ago(r.now().Sub(u.MeasuredAt)))
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", i+1, p.label(k), usage, state)
	}
	return tw.Flush()
}

// findAccount returns the account target means: its number in the list, or
// words that all occur in its label (ids, e-mail address, organization
// name), whatever their case. Words that fit several accounts are refused.
func findAccount(p *Pool, target string) (acctKey, error) {
	accts := p.accounts()
	// Longer digit strings can be the start of an account id.
	if n, err := strconv.Atoi(target); err == nil && len(target) < 4 {
		if n < 1 || n > len(accts) {
			return acctKey{}, fmt.Errorf("there is no account number %d", n)
		}
		return accts[n-1], nil
	}
	words := strings.Fields(strings.ToLower(target))
	if len(words) == 0 {
		return acctKey{}, errors.New("-switch needs an account number or name")
	}
	var found []acctKey
	var numbers []string
	for i, k := range accts {
		label, all := strings.ToLower(p.label(k)), true
		for _, word := range words {
			all = all && strings.Contains(label, word)
		}
		if all {
			found = append(found, k)
			numbers = append(numbers, strconv.Itoa(i+1))
		}
	}
	switch len(found) {
	case 0:
		return acctKey{}, fmt.Errorf("no account matches %q", target)
	case 1:
		return found[0], nil
	}
	return acctKey{}, fmt.Errorf("%q matches the accounts %s; use the number or more of the name", target, strings.Join(numbers, ", "))
}

// watchSwitch is the part of the fast check that carries out a -switch
// request. fileErr is what went wrong with the credential file, if anything.
func (r *rotator) watchSwitch(p *Pool, fileErr error) {
	q, err := readSwitch(r.dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil || r.now().Sub(q.At) > switchExpiry {
		os.Remove(filepath.Join(r.dir, switchFileName))
		return
	}
	if q.Done {
		return // waits for -switch to read it
	}
	msg, err := "", fileErr
	if err == nil {
		msg, err = r.forceSwitch(p, acctKey{q.Account, q.Org})
	}
	q.Done, q.OK, q.Message = true, err == nil, msg
	if err != nil {
		q.Message = err.Error()
		r.logf("-switch to account %s failed: %v", p.label(acctKey{q.Account, q.Org}), err)
	}
	if err := writeSwitch(r.dir, q); err != nil {
		// Unanswered, it would be carried out again every two seconds.
		os.Remove(filepath.Join(r.dir, switchFileName))
		r.logf("cannot answer -switch: %v", err)
	}
}

// forceSwitch makes account k the active one because the user asked for it,
// whatever its usage. Like assign it does not measure first; the next check
// does. The sign-in it replaces drains.
func (r *rotator) forceSwitch(p *Pool, k acctKey) (string, error) {
	r.syncShare(p) // the claims and accounts as they are now
	e, state := p.pick(k, r.pcID, r.now())
	if e == nil {
		return "", fmt.Errorf("account %s is %s", p.label(k), state)
	}
	old := r.activeHeld(p)
	if e == old && e.ID == r.fileID {
		return fmt.Sprintf("account %s is already active on this PC", p.label(k)), nil
	}
	id, wasFree := e.ID, e.Claim == nil
	if err := r.setClaim(p, id, claimActive); err != nil {
		return "", fmt.Errorf("take %s: %w", e.signIn(), err)
	}
	e = p.byID(id)
	if err := r.fill(e); err != nil {
		if wasFree {
			r.releaseClaim(p, e)
		}
		return "", err
	}
	delete(r.drains, id)
	r.lastClaude = r.now() // the user is at the PC: do not give it back at once
	r.lastWait = time.Time{}
	r.logf("switched to %s, as asked with -switch", e.signIn())
	if old != nil && old.ID != id {
		if o := p.byID(old.ID); o != nil && o.heldBy(r.pcID) {
			// Listed after the write, as in switchTo.
			pids, known := r.claudeProcs()
			r.drain(p, o, pids, known)
		}
	}
	msg := fmt.Sprintf("switched to account %s", p.label(k))
	if s := score(p.accountUsage(k), r.now()); s >= r.threshold {
		msg += fmt.Sprintf("\nIt is at %d%%, not below the threshold of %d%%: the next check switches away again if a less used account is free.", s, r.threshold)
	}
	return msg + "\nRestart open Claude Code sessions: until then they keep using the previous account.", nil
}

// awaitSwitch waits until the rotator has answered request id, and removes
// the answer. A request nobody answers is withdrawn.
func awaitSwitch(w io.Writer, dir, id string, wait time.Duration) (string, error) {
	path := filepath.Join(dir, switchFileName)
	told := false
	for start := time.Now(); ; time.Sleep(200 * time.Millisecond) {
		q, err := readSwitch(dir)
		switch {
		case err != nil:
			return "", fmt.Errorf("the request got no answer: %w", err)
		case q.ID != id:
			return "", errors.New("another -switch replaced this one")
		case q.Done:
			os.Remove(path)
			if !q.OK {
				return "", errors.New(q.Message)
			}
			return q.Message, nil
		case time.Since(start) >= wait:
			os.Remove(path)
			return "", fmt.Errorf("the running claude-rotate did not answer within %s; the request is withdrawn. If claude-rotate was updated, restart it", wait)
		case !told && time.Since(start) > 4*time.Second:
			told = true
			fmt.Fprintln(w, "waiting for the running claude-rotate to finish its check ...")
		}
	}
}

// sharedBefore reports whether this PC has synced its pool with a share.
func sharedBefore(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, shareSeenFileName))
	return err == nil
}
