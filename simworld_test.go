package main

// End-to-end simulation: several PCs, each running the real rotator code
// against its own config directory and one shared folder, with the `claude`
// CLI and Anthropic's service replaced by claude-rotate/e2e/sim. Everything
// runs on one virtual clock, so a month takes seconds and no test waits.
// See e2e/README.md for the strategy.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"claude-rotate/e2e/sim"
)

// vclock is the virtual clock of one simulated installation.
type vclock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *vclock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *vclock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// Set moves the clock forward to t; it never moves it back.
func (c *vclock) Set(t time.Time) {
	c.mu.Lock()
	if t.After(c.t) {
		c.t = t
	}
	c.mu.Unlock()
}

const checkEvery = 5 * time.Minute // the service's default -interval

type simOpts struct {
	pcs, licenses int
	cfg           sim.Config
	// concurrent runs the checks of all PCs that are due in the same minute
	// in parallel, together with what the users do in that minute. With
	// herd, all PCs check in the same minute.
	concurrent, herd bool
	seed             int64
}

func simDefaults(pcs, licenses int) simOpts {
	return simOpts{pcs: pcs, licenses: licenses, cfg: sim.Defaults(), seed: 1}
}

type simWorld struct {
	t     testing.TB
	o     simOpts
	clock *vclock
	srv   *sim.Server
	dir   string
	share string
	keys  []string // account keys in login order
	pcs   []*simPC
	rng   *rand.Rand

	// onMinute is what the users do, called once per simulated minute.
	onMinute func(minute int)
	minute   int

	mu       sync.Mutex
	findings []string
}

type simPC struct {
	w    *simWorld
	i    int
	dir  string
	r    *rotator
	on   bool
	next time.Time // next check

	run sync.Mutex // held by a check, and while the rotator is replaced

	mu    sync.Mutex
	lines []string // the log
	warns []string // desktop notifications
}

// find records a violation without stopping the scenario, so that one run
// reports everything it sees.
func (w *simWorld) find(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	msg := fmt.Sprintf(format, args...)
	for _, f := range w.findings {
		if f == msg {
			return
		}
	}
	w.findings = append(w.findings, msg)
}

func newSimWorld(t testing.TB, o simOpts) *simWorld {
	t.Helper()
	base := ""
	if st, err := os.Stat("/dev/shm"); err == nil && st.IsDir() {
		base = "/dev/shm" // memory-backed: the rotator syncs every file it writes
	}
	dir, err := os.MkdirTemp(base, "claude-rotate-sim-")
	if err != nil {
		t.Fatal(err)
	}
	w := &simWorld{t: t, o: o, dir: dir, share: filepath.Join(dir, "share"), rng: rand.New(rand.NewSource(o.seed)),
		clock: &vclock{t: time.Date(2027, 1, 4, 8, 0, 0, 0, time.UTC)}}
	if err := os.Mkdir(w.share, 0o700); err != nil {
		t.Fatal(err)
	}
	w.srv = sim.New(o.cfg, func() int64 { return w.clock.Now().UnixMilli() },
		func(ms int64) { w.clock.Advance(time.Duration(ms) * time.Millisecond) })
	w.srv.Update(func(sw *sim.World) error {
		for i := 0; i < o.licenses; i++ {
			// Every fourth license is the previous account in another
			// organization: one account id, two sets of limits.
			acct, org := fmt.Sprintf("%08x-acct", i+1), fmt.Sprintf("%08x-org", 1+i%3)
			if i%4 == 3 {
				acct, org = fmt.Sprintf("%08x-acct", i), fmt.Sprintf("%08x-org", 11+(i-1)%3)
			}
			// A week figure no other account starts with makes a mix-up visible.
			sw.AddAccount(acct, org, "user"+acct[:8]+"@example.com", "Org "+org[:8], 0, 1+i)
			w.keys = append(w.keys, sim.Key(acct, org))
		}
		return nil
	})
	for i := 0; i < o.pcs; i++ {
		p := &simPC{w: w, i: i, dir: filepath.Join(dir, fmt.Sprintf("pc%02d", i))}
		if err := os.Mkdir(p.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		w.pcs = append(w.pcs, p)
	}
	t.Cleanup(func() {
		w.mu.Lock()
		sort.Strings(w.findings)
		for _, f := range w.findings {
			t.Errorf("FINDING: %s", f)
		}
		w.mu.Unlock()
		if t.Failed() && os.Getenv("SIM_KEEP") != "" {
			for _, p := range w.pcs {
				os.WriteFile(filepath.Join(p.dir, "log.txt"), []byte(p.log()), 0o600)
			}
			t.Logf("kept %s", dir)
			return
		}
		os.RemoveAll(dir)
	})
	return w
}

func (p *simPC) name() string { return fmt.Sprintf("pc%02d", p.i) }

func (p *simPC) logf(format string, args ...any) {
	line := p.w.clock.Now().Format("01-02 15:04:05 ") + fmt.Sprintf(format, args...)
	p.mu.Lock()
	p.lines = append(p.lines, line)
	p.mu.Unlock()
}

func (p *simPC) log() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.lines, "\n")
}

// boot starts the rotator on this PC, as the service does at logon. What
// the rotator keeps in memory is new after every boot.
func (p *simPC) boot() {
	p.run.Lock()
	defer p.run.Unlock()
	w := p.w
	c := cli{
		run: func(_ context.Context, dir string) ([]byte, error) { return []byte(sim.CLIUsage(w.srv, dir)), nil },
		now: w.clock.Now,
	}
	p.r = &rotator{
		dir: p.dir, threshold: 90, now: w.clock.Now, logf: p.logf,
		measure: cliMeasure(c, p.dir), idleMeasure: cliMeasureIdle(c, p.dir), idleEvery: time.Hour,
		purgeAfter: 60 * 24 * time.Hour,
		warn: func(msg string) {
			p.logf("WARNING: %s", msg)
			p.mu.Lock()
			p.warns = append(p.warns, msg)
			p.mu.Unlock()
		},
	}
	p.r.share = newShare(w.share, false, 5*time.Second)
	p.r.share.lockRetry = time.Millisecond
	p.on = true
	p.next = w.clock.Now()
	if !w.o.herd {
		p.next = p.next.Add(time.Duration(w.rng.Int63n(int64(checkEvery))))
	}
	p.logf("started")
}

// shutdown stops the rotator. Nothing on disk changes.
func (p *simPC) shutdown() {
	p.run.Lock()
	defer p.run.Unlock()
	p.on = false
	p.logf("stopped")
}

// check runs one check, as the service does every five minutes.
func (p *simPC) check() {
	p.run.Lock()
	defer p.run.Unlock()
	if !p.on {
		return
	}
	if err := p.r.cycle(context.Background()); err != nil {
		p.logf("error: %v", err)
	}
}

func (p *simPC) login(key string) {
	if err := sim.CLILogin(p.w.srv, p.dir, key); err != nil {
		p.w.t.Fatalf("%s login %s: %v", p.name(), key, err)
	}
	p.logf("USER: /login as %s", key)
}

func (p *simPC) logout() {
	p.logf("USER: /logout from %s", p.active())
	sim.CLILogout(p.w.srv, p.dir)
}

// work is a Claude Code session on this PC consuming usage.
func (p *simPC) work(session, week int) error { return sim.CLIWork(p.w.srv, p.dir, session, week) }

// active is the account the credential file holds, "" if none.
func (p *simPC) active() string {
	c, err := sim.ReadCredential(p.dir)
	if err != nil {
		return ""
	}
	return sim.CredKey(c)
}

func simKey(e *Entry) string { k := e.key(); return sim.Key(k.Account, k.Org) }

func tokens(e *Entry) (access, refresh string) {
	var m oauthMeta
	json.Unmarshal(e.OAuth, &m)
	return m.AccessToken, m.RefreshToken
}

func poolGet(p *Pool, key string) *Entry {
	if p == nil {
		return nil
	}
	for _, e := range p.Credentials {
		if simKey(e) == key {
			return e
		}
	}
	return nil
}

// pool reads this PC's pool file. A file that cannot be parsed is a finding:
// it is only ever replaced atomically.
func (p *simPC) pool() *Pool {
	pl, err := loadPool(p.dir)
	if err != nil {
		p.w.find("%s: pool file unreadable: %v", p.name(), err)
		return &Pool{}
	}
	return pl
}

// sharePool reads the share file; nil while the share is away.
func (w *simWorld) sharePool() *Pool {
	data, err := os.ReadFile(filepath.Join(w.share, poolFileName))
	if err != nil {
		return nil
	}
	pl := &Pool{}
	if err := json.Unmarshal(data, pl); err != nil {
		w.find("share file is not valid JSON (%v): %.80q", err, data)
		return nil
	}
	return pl
}

func (w *simWorld) view(fn func(sw *sim.World)) {
	w.srv.Update(func(sw *sim.World) error { fn(sw); return nil })
}

// fill sets the true 5-hour usage of an account.
func (w *simWorld) fill(key string, session int) {
	w.view(func(sw *sim.World) { a := sw.Accounts[key]; sw.SetUsage(a, session, a.Week) })
}

func (w *simWorld) truth(key string) (session, week int) {
	w.view(func(sw *sim.World) { session, week = sw.Accounts[key].Session, sw.Accounts[key].Week })
	return
}

// step simulates one minute: what the users do, and the checks that are due.
func (w *simWorld) step() {
	w.clock.Set(w.clock.Now().Truncate(time.Minute).Add(time.Minute))
	now := w.clock.Now()
	var due []*simPC
	for _, p := range w.pcs {
		if p.on && !p.next.After(now) {
			due = append(due, p)
			if p.next = p.next.Add(checkEvery); !p.next.After(now) {
				p.next = now.Add(checkEvery)
			}
		}
	}
	w.minute++
	if !w.o.concurrent {
		if w.onMinute != nil {
			w.onMinute(w.minute)
		}
		w.rng.Shuffle(len(due), func(i, j int) { due[i], due[j] = due[j], due[i] })
		for _, p := range due {
			p.check()
		}
		return
	}
	var wg sync.WaitGroup
	if w.onMinute != nil {
		wg.Add(1)
		go func() { defer wg.Done(); w.onMinute(w.minute) }()
	}
	for _, p := range due {
		wg.Add(1)
		go func(p *simPC) { defer wg.Done(); p.check() }(p)
	}
	wg.Wait()
}

// run simulates d.
func (w *simWorld) run(d time.Duration) {
	for end := w.clock.Now().Add(d); w.clock.Now().Before(end); {
		w.step()
	}
}

// within simulates up to d, until cond returns "". Its last complaint is
// recorded as a finding if it never does.
func (w *simWorld) within(what string, d time.Duration, cond func() string) bool {
	last := cond()
	for end := w.clock.Now().Add(d); last != "" && w.clock.Now().Before(end); last = cond() {
		w.step()
	}
	if last != "" {
		w.find("%s: %s", what, last)
	}
	return last == ""
}

// setup brings the installation into its normal state the way a user does:
// the first PC logs in and creates the share file, then every license is
// logged in on some PC and captured. PCs beyond the number of licenses have
// no login of their own and take one from the share.
func (w *simWorld) setup() {
	w.t.Helper()
	p0 := w.pcs[0]
	p0.login(w.keys[0])
	p0.boot()
	p0.r.share.init = true // claude-rotate -once -share ... -share-init
	p0.check()
	p0.r.share.init = false
	if poolGet(w.sharePool(), w.keys[0]) == nil {
		w.t.Fatalf("the share was not created:\n%s", p0.log())
	}
	for _, p := range w.pcs[1:] {
		p.boot()
	}
	for _, p := range w.pcs[1:] {
		if p.i < len(w.keys) {
			p.login(w.keys[p.i])
		}
	}
	captured := func(n int) func() string {
		return func() string {
			sp := w.sharePool()
			for _, k := range w.keys[:n] {
				if poolGet(sp, k) == nil {
					return "account " + k + " is not in the share"
				}
			}
			return ""
		}
	}
	for next := len(w.pcs); next < len(w.keys); {
		w.within("setup", time.Hour, captured(min(next, len(w.keys))))
		for _, p := range w.pcs { // one more /login per PC
			if next < len(w.keys) {
				p.login(w.keys[next])
				next++
			}
		}
	}
	w.within("setup", time.Hour, captured(len(w.keys)))
	w.within("setup", time.Hour, func() string {
		for _, p := range w.pcs {
			if p.active() == "" {
				return p.name() + " is not logged in"
			}
		}
		return ""
	})
}

func (w *simWorld) logs() string {
	var b strings.Builder
	for _, p := range w.pcs {
		b.WriteString(p.log())
		b.WriteByte('\n')
	}
	return b.String()
}
