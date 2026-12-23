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
	track            bool // the PCs remember the share, as the real program does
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

	// loginOn says on which PC setup logs license i in; nil means the PCs
	// in turn.
	loginOn func(i int) *simPC

	mu       sync.Mutex
	findings []string

	reuseOK map[int]bool // sign-ins that only the test of a retired sign-in ended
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

	wmu     sync.Mutex
	wins    []simWin // open Claude Code windows, oldest first
	nextPID int

	seen string // what the last fast check saw, see quietTick
}

// simWin is an open Claude Code window and the process id it has in the
// process list the rotator sees.
type simWin struct {
	w   *sim.Window
	pid int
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
		// The PC's identity, named after the PC rather than the host all
		// simulated PCs share.
		id := fmt.Sprintf(`{"id":"id-%s","name":"%s"}`, p.name(), p.name())
		if err := os.WriteFile(filepath.Join(p.dir, idFileName), []byte(id), 0o600); err != nil {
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
		if os.Getenv("SIM_LOG") != "" {
			t.Log("\n" + w.logs())
		}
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

func (p *simPC) warnings() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.warns...)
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
		run: func(_ context.Context, dir string) ([]byte, error) {
			// The moment a measuring directory exists is one the oracle
			// must see too.
			w.checkExclusive()
			return []byte(sim.CLIUsage(w.srv, dir)), nil
		},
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
		procs: p.procs,
	}
	p.r.share = newShare(w.share, false, 5*time.Second)
	p.r.share.lockRetry = time.Millisecond
	if w.o.track {
		p.r.share.track(p.dir)
	}
	p.on = true
	p.next = w.clock.Now()
	if !w.o.herd {
		p.next = p.next.Add(time.Duration(w.rng.Int63n(int64(checkEvery))))
	}
	p.logf("started")
	// The service's first fast check runs at once, before the user can
	// start Claude.
	if err := p.r.watch(); err != nil {
		p.logf("error: %v", err)
	}
}

// shutdown stops the rotator. Nothing on disk changes.
func (p *simPC) shutdown() {
	p.run.Lock()
	defer p.run.Unlock()
	p.on = false
	p.logf("stopped")
}

// powerOff switches the PC off: the rotator stops and every Claude window
// is gone. Nothing on disk changes.
func (p *simPC) powerOff() {
	p.closeClaude()
	p.shutdown()
}

// tick is the rotator's fast check, every two seconds in reality and once a
// simulated minute here, and right after user actions that need it.
func (p *simPC) tick() {
	p.run.Lock()
	defer p.run.Unlock()
	if !p.on {
		return
	}
	if err := p.r.watch(); err != nil {
		p.logf("error: %v", err)
	}
}

// quietTick is the fast check of a simulated minute in which nothing the
// check reads has changed: the credential file, this PC's pool, the share
// file, the process list and the hour (for hourly warnings). Such a check
// would find what the previous one found, so it is skipped, which keeps
// long scenarios fast. It always runs while the PC holds a credential
// without a Claude process, because then the passing of time alone gives
// the sign-in back.
func (p *simPC) quietTick() {
	stat := func(path string) string {
		info, err := os.Stat(path)
		if err != nil {
			return "-"
		}
		return fmt.Sprint(info.ModTime().UnixNano(), info.Size())
	}
	cred, _ := os.ReadFile(filepath.Join(p.dir, activeFileName))
	pids, _ := p.procs()
	now := p.w.clock.Now()
	seen := fmt.Sprint(string(cred), stat(filepath.Join(p.dir, poolFileName)), stat(filepath.Join(p.w.share, poolFileName)), pids, now.Truncate(time.Hour))
	parking := len(pids) == 0 && p.active() != ""
	if seen == p.seen && !parking {
		return
	}
	// What was read before the check, not after: a user may change
	// something while the check runs, and the next check must see that.
	// What the check itself changes costs one more check.
	p.seen = seen
	p.tick()
}

// startClaude opens a Claude Code window. Its process appears in the list
// before it reads the credential file, as a real process does. The rotator
// notices it within two seconds.
func (p *simPC) startClaude() *sim.Window {
	win := p.openWindow()
	p.tick()
	return win
}

// openWindow is startClaude without the fast check that follows it.
func (p *simPC) openWindow() *sim.Window {
	p.wmu.Lock()
	p.nextPID++
	pid := 1000 + p.nextPID
	sw := &simWin{pid: pid}
	p.wins = append(p.wins, *sw)
	p.wmu.Unlock()
	win := sim.StartWindow(p.w.srv, p.dir)
	p.wmu.Lock()
	for i := range p.wins {
		if p.wins[i].pid == pid {
			p.wins[i].w = win
		}
	}
	p.wmu.Unlock()
	p.logf("USER: starts Claude")
	return win
}

// closeClaude closes every Claude window of this PC.
func (p *simPC) closeClaude() {
	p.wmu.Lock()
	n := len(p.wins)
	p.wins = nil
	p.wmu.Unlock()
	if n > 0 {
		p.logf("USER: closes Claude (%d windows)", n)
	}
}

// closeOldest closes the oldest Claude window.
func (p *simPC) closeOldest() {
	p.wmu.Lock()
	if len(p.wins) > 0 {
		p.wins = p.wins[1:]
	}
	p.wmu.Unlock()
	p.logf("USER: closes a Claude window")
}

// restartClaude closes Claude and starts it again, as a user does after a
// switch or when a window says it is not logged in.
func (p *simPC) restartClaude() *sim.Window {
	p.closeClaude()
	return p.startClaude()
}

// procs is the process list the rotator sees: one process per window.
func (p *simPC) procs() ([]int, bool) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	var pids []int
	for _, sw := range p.wins {
		pids = append(pids, sw.pid)
	}
	return pids, true
}

// windows returns the open windows, oldest first.
func (p *simPC) windows() []*sim.Window {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	var out []*sim.Window
	for _, sw := range p.wins {
		if sw.w != nil {
			out = append(out, sw.w)
		}
	}
	return out
}

// claudeOpen reports whether a Claude window is open on this PC.
func (p *simPC) claudeOpen() bool {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	return len(p.wins) > 0
}

// window returns the newest open window, starting Claude if none is open.
func (p *simPC) window() *sim.Window {
	if ws := p.windows(); len(ws) > 0 {
		return ws[len(ws)-1]
	}
	return p.startClaude()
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

// login is /login as account key: typed into the newest Claude window, which
// then uses the new sign-in, or with `claude /login` when no window is open.
// The user's actions are seconds apart, so the rotator's fast check sees
// what happened before and what the /login did.
func (p *simPC) login(key string) {
	p.tick()
	var err error
	if ws := p.windows(); len(ws) > 0 {
		err = ws[len(ws)-1].Login(key)
	} else {
		err = sim.CLILogin(p.w.srv, p.dir, key)
	}
	if err != nil {
		p.w.t.Fatalf("%s login %s: %v", p.name(), key, err)
	}
	p.logf("USER: /login as %s", key)
	p.tick()
}

// logout is /logout typed into the newest Claude window, or with
// `claude /logout` when no window is open.
func (p *simPC) logout() {
	p.tick()
	p.logf("USER: /logout from %s", p.active())
	if ws := p.windows(); len(ws) > 0 {
		ws[len(ws)-1].Logout()
	} else {
		sim.CLILogout(p.w.srv, p.dir)
	}
	p.tick()
}

// work is the user working in the newest Claude window of this PC; Claude
// is started first if no window is open.
func (p *simPC) work(session, week int) error { return p.window().Work(session, week) }

// workOrRestart is a user who restarts Claude when the window says it has
// reached a limit or is not logged in, as after a switch: an open window
// keeps the sign-in it started with.
func (p *simPC) workOrRestart(session, week int) error {
	if err := p.work(session, week); err == nil {
		return nil
	}
	p.restartClaude()
	return p.work(session, week)
}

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

// poolGet returns the first sign-in of account key in pool p, or nil.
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

// poolValid returns a sign-in of account key that is not marked invalid.
func poolValid(p *Pool, key string) *Entry {
	if p == nil {
		return nil
	}
	for _, e := range p.Credentials {
		if simKey(e) == key && !e.Invalid {
			return e
		}
	}
	return nil
}

// heldElsewhere returns the accounts of which every valid sign-in is held
// by a PC other than p, according to the share.
func (w *simWorld) heldElsewhere(p *simPC) map[string]bool {
	held := map[string]bool{}
	sp := w.sharePool()
	if sp == nil {
		return held
	}
	free := map[string]bool{}
	for _, e := range sp.Credentials {
		k := simKey(e)
		if e.Invalid {
			continue
		}
		if e.Claim == nil || e.Claim.PC == "id-"+p.name() {
			free[k] = true
		} else if !free[k] {
			held[k] = true
		}
	}
	for k := range free {
		delete(held, k)
	}
	return held
}

// claims returns, for every sign-in of account key on the share that is
// claimed, "pc:state", sorted.
func (w *simWorld) claims(key string) []string {
	var out []string
	if sp := w.sharePool(); sp != nil {
		for _, e := range sp.Credentials {
			if simKey(e) == key && e.Claim != nil {
				out = append(out, e.Claim.Name+":"+e.Claim.State)
			}
		}
	}
	sort.Strings(out)
	return out
}

// warned reports whether p was sent a warning that contains text.
func (p *simPC) warned(text string) bool {
	for _, msg := range p.warnings() {
		if strings.Contains(msg, text) {
			return true
		}
	}
	return false
}

// holder returns the name of the PC that holds a sign-in of account key on
// the share as active, or "".
func (w *simWorld) holder(key string) string {
	sp := w.sharePool()
	if sp == nil {
		return ""
	}
	for _, e := range sp.Credentials {
		if simKey(e) == key && e.Claim != nil && e.Claim.State == claimActive {
			return e.Claim.Name
		}
	}
	return ""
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
	// A check begins with the fast check; the PCs not due run only that.
	isDue := map[*simPC]bool{}
	for _, p := range due {
		isDue[p] = true
	}
	order := append([]*simPC(nil), w.pcs...)
	w.rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
	run := func(p *simPC) {
		if isDue[p] {
			p.check()
		} else {
			p.quietTick()
		}
	}
	if !w.o.concurrent {
		if w.onMinute != nil {
			w.onMinute(w.minute)
		}
		for _, p := range order {
			run(p)
		}
		w.checkExclusive()
		return
	}
	var wg sync.WaitGroup
	if w.onMinute != nil {
		wg.Add(1)
		go func() { defer wg.Done(); w.onMinute(w.minute) }()
	}
	for _, p := range order {
		wg.Add(1)
		go func(p *simPC) { defer wg.Done(); run(p) }(p)
	}
	wg.Wait()
	w.checkExclusive()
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
// logged in once, on the PCs in turn, before anybody opens Claude. Then
// Claude is started on every PC. PCs beyond the number of licenses have no
// login of their own and take a free sign-in from the pool if there is one.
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
	for i := 1; i < len(w.keys); i++ {
		p := w.pcs[i%len(w.pcs)]
		if w.loginOn != nil {
			p = w.loginOn(i)
		}
		p.login(w.keys[i])
	}
	w.within("setup", time.Hour, func() string {
		sp := w.sharePool()
		for _, k := range w.keys {
			if poolGet(sp, k) == nil {
				return "account " + k + " is not in the share"
			}
		}
		return ""
	})
	for _, p := range w.pcs {
		p.startClaude()
	}
	w.within("setup", time.Hour, func() string {
		holding := 0
		for _, p := range w.pcs {
			if p.active() != "" {
				holding++
			}
		}
		if want := min(len(w.pcs), len(w.keys)); holding < want {
			return fmt.Sprintf("%d PCs hold a sign-in, want %d", holding, want)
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
