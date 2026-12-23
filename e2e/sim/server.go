// Package sim simulates what claude-rotate talks to: Anthropic's accounts,
// sign-ins and usage limits (this file) and the `claude` CLI (cli.go). All
// of it runs on a clock the test owns, so days pass in milliseconds.
package sim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Config holds the knobs of the simulated service, in milliseconds.
type Config struct {
	SnapshotTTLMs int64 // how long the CLI answers /usage from its snapshot
	AccessTTLMs   int64 // lifetime of an access token
	SignInTTLMs   int64 // lifetime of a sign-in; its end date never moves
	Remember429Ms int64 // how long the CLI does not ask again after a 429
	CLIRunMs      int64 // how long one run of the CLI takes
	SessionMs     int64 // length of the 5-hour window
	WeekMs        int64 // length of the weekly window

	// StrictRefresh makes a refresh token single-use: renewing a sign-in
	// invalidates the refresh token that was used. This is the worst case
	// for a tool that keeps copies of credentials on several machines.
	StrictRefresh bool

	// ReuseEndsSignIn ends a whole sign-in when a refresh token that was
	// already exchanged is presented again, as OAuth services commonly do.
	// It is what ended a sign-in on two PCs on 2026-12-15.
	ReuseEndsSignIn bool

	Force429     bool  // the usage endpoint answers 429 to everyone
	RateMax      int   // more usage reads than this per account ...
	RateWindowMs int64 // ... within this window answer 429 (0 = no limit)
}

// Defaults are the values observed or documented for the real service.
func Defaults() Config {
	const min, hour = 60_000, 3_600_000
	return Config{
		SnapshotTTLMs: 1 * min, AccessTTLMs: 8 * hour, SignInTTLMs: 30 * 24 * hour,
		Remember429Ms: 1 * hour, CLIRunMs: 2000, SessionMs: 5 * hour, WeekMs: 7 * 24 * hour,
		StrictRefresh: true, ReuseEndsSignIn: true,
	}
}

// Point is the true usage of an account from time T on.
type Point struct {
	T             int64 // ms since epoch
	Session, Week int
}

// Session is one sign-in (one /login) of an account.
type Session struct {
	ID      int
	Refresh string           // the refresh token that is valid now
	Access  map[string]int64 // access token -> expiry, ms since epoch
	Revoked bool             // ended by /logout or by token reuse
	Ends    int64            // the sign-in cannot be renewed after this
	Spent   map[string]bool  // refresh tokens that were exchanged already
}

// Account is one account in one organization, with its own limits.
type Account struct {
	Account, Org   string
	Email, OrgName string
	Session, Week  int   // true usage now, in percent
	SessionStart   int64 // start of the running 5-hour window, 0 = none
	WeekStart      int64 // start of the running weekly window, 0 = none
	Blocked        int   // work refused because a limit was reached
	History        []Point
	Sessions       []*Session
	LastExpiry     int64   // expiry of the newest access token; only grows
	Fetches        []int64 // times of recent usage reads, for the rate limit
	Refreshes      int     // how often a sign-in was renewed
	UsageReads     int     // how often the usage endpoint was really asked
}

// ReuseEnd is a sign-in that was ended by refresh token reuse.
type ReuseEnd struct {
	ID  int    // the sign-in
	Key string // its account
}

// World is the whole state of the simulated service.
type World struct {
	Config   Config
	Accounts map[string]*Account // by Key
	NextID   int
	// ReuseEnds lists the sign-ins that were ended because a replaced
	// refresh token was used again: two parties held one sign-in.
	ReuseEnds []ReuseEnd
	Now       func() int64 // ms since epoch, by the test's clock
}

// Key names an account in an organization.
func Key(account, org string) string { return account + "/" + org }

// Server guards a World that the PCs of a test share.
type Server struct {
	mu sync.Mutex
	w  World
	// Advance lets time pass, for what takes time in reality: a CLI run.
	Advance func(ms int64)
}

// New returns a service with no accounts that reads the time from now.
func New(cfg Config, now func() int64, advance func(ms int64)) *Server {
	return &Server{w: World{Config: cfg, Accounts: map[string]*Account{}, Now: now}, Advance: advance}
}

// Update runs fn on the state under the lock. Usage windows that have
// ended are reset first, so fn always sees the truth of this moment.
func (s *Server) Update(fn func(w *World) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.w.Accounts {
		s.w.roll(a)
	}
	return fn(&s.w)
}

// Now is the service's time in ms since the epoch.
func (s *Server) Now() int64 { return s.w.Now() }

// Config returns the current settings.
func (s *Server) Config() (c Config) {
	s.Update(func(w *World) error { c = w.Config; return nil })
	return
}

// WriteAtomic replaces path through a temp file and a rename.
func WriteAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sim-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

var tokenSeq struct {
	sync.Mutex
	n int
}

// token returns a new secret. Tokens are numbered, not random, so that a
// test run is repeatable.
func token(kind string) string {
	tokenSeq.Lock()
	defer tokenSeq.Unlock()
	tokenSeq.n++
	return fmt.Sprintf("sk-sim-%s-%08d", kind, tokenSeq.n)
}

// Errors of the simulated API, named after the HTTP status they stand for.
var (
	Err400 = errors.New("400 refresh token not accepted")
	Err401 = errors.New("401 access token not accepted")
	Err429 = errors.New("429 too many requests")
	// ErrLimit is the refusal of work on an account that is at 100%.
	ErrLimit = errors.New("usage limit reached")
)

// Credential is the claudeAiOauth object the CLI stores.
type Credential map[string]any

func (a *Account) credential(s *Session, access string) Credential {
	return Credential{
		"accessToken":            access,
		"refreshToken":           s.Refresh,
		"expiresAt":              s.Access[access],
		"refreshTokenExpiresAt":  s.Ends,
		"scopes":                 []string{"user:inference", "user:profile"},
		"subscriptionType":       "team",
		"subscriptionTypeSource": "sign_in",
		"rateLimitTier":          "default_claude_max_5x",
		"accountUuid":            a.Account,
		"organizationUuid":       a.Org,
	}
}

// mint adds a fresh access token to s. Expiry grows strictly per account,
// as claude-rotate orders copies of a credential by it.
func (w *World) mint(a *Account, s *Session) string {
	exp := w.Now() + w.Config.AccessTTLMs
	if exp <= a.LastExpiry {
		exp = a.LastExpiry + 1
	}
	a.LastExpiry = exp
	t := token("at")
	s.Access[t] = exp
	return t
}

func (a *Account) record(t int64) {
	if n := len(a.History); n > 0 && a.History[n-1].Session == a.Session && a.History[n-1].Week == a.Week {
		return
	}
	a.History = append(a.History, Point{t, a.Session, a.Week})
}

// roll resets the windows of a that have ended, at the moment they ended.
func (w *World) roll(a *Account) {
	now := w.Now()
	if end := a.SessionStart + w.Config.SessionMs; a.SessionStart > 0 && now >= end {
		a.Session, a.SessionStart = 0, 0
		a.record(end)
	}
	if end := a.WeekStart + w.Config.WeekMs; a.WeekStart > 0 && now >= end {
		a.Week, a.WeekStart = 0, 0
		a.record(end)
	}
}

// AddAccount creates an account with the given true usage.
func (w *World) AddAccount(account, org, email, orgName string, session, week int) *Account {
	a := &Account{Account: account, Org: org, Email: email, OrgName: orgName}
	w.Accounts[Key(account, org)] = a
	w.SetUsage(a, session, week)
	a.record(w.Now())
	return a
}

// SetUsage changes the true usage of an account. A window starts with its
// first use and resets when it has run its length.
func (w *World) SetUsage(a *Account, session, week int) {
	a.Session, a.Week = min(session, 100), min(week, 100)
	if a.Session > 0 && a.SessionStart == 0 {
		a.SessionStart = w.Now()
	}
	if a.Week > 0 && a.WeekStart == 0 {
		a.WeekStart = w.Now()
	}
	if a.Session == 0 {
		a.SessionStart = 0
	}
	if a.Week == 0 {
		a.WeekStart = 0
	}
	a.record(w.Now())
}

// Login starts a new sign-in, as /login does. Earlier sign-ins stay valid.
func (w *World) Login(key string) (Credential, error) {
	a := w.Accounts[key]
	if a == nil {
		return nil, fmt.Errorf("no account %s", key)
	}
	w.NextID++
	s := &Session{ID: w.NextID, Refresh: token("rt"), Access: map[string]int64{}, Ends: w.Now() + w.Config.SignInTTLMs}
	a.Sessions = append(a.Sessions, s)
	return a.credential(s, w.mint(a, s)), nil
}

func (w *World) byAccess(access string) (*Account, *Session) {
	for _, a := range w.Accounts {
		for _, s := range a.Sessions {
			if _, ok := s.Access[access]; ok {
				return a, s
			}
		}
	}
	return nil, nil
}

func (w *World) byRefresh(refresh string) (*Account, *Session) {
	for _, a := range w.Accounts {
		for _, s := range a.Sessions {
			if s.Refresh == refresh {
				return a, s
			}
		}
	}
	return nil, nil
}

func (w *World) bySpent(refresh string) (*Account, *Session) {
	for _, a := range w.Accounts {
		for _, s := range a.Sessions {
			if s.Spent[refresh] {
				return a, s
			}
		}
	}
	return nil, nil
}

// SignIn returns the id of the sign-in a credential belongs to, whether its
// tokens are current or were replaced since, and 0 if it is unknown.
func (w *World) SignIn(access, refresh string) int {
	if _, s := w.byAccess(access); s != nil {
		return s.ID
	}
	if _, s := w.byRefresh(refresh); s != nil {
		return s.ID
	}
	if _, s := w.bySpent(refresh); s != nil {
		return s.ID
	}
	return 0
}

// auth returns the account an access token belongs to, or Err401.
func (w *World) auth(access string) (*Account, error) {
	a, s := w.byAccess(access)
	if a == nil || s.Revoked || s.Access[access] <= w.Now() {
		return nil, Err401
	}
	return a, nil
}

// Refresh renews a sign-in. With StrictRefresh the refresh token changes
// and the old one is dead; access tokens issued earlier live on until they
// expire, as they do in OAuth.
func (w *World) Refresh(refresh string) (Credential, error) {
	a, s := w.byRefresh(refresh)
	if a == nil {
		if a, s := w.bySpent(refresh); a != nil && w.Config.ReuseEndsSignIn && !s.Revoked {
			s.Revoked = true
			w.ReuseEnds = append(w.ReuseEnds, ReuseEnd{s.ID, Key(a.Account, a.Org)})
		}
		return nil, Err400
	}
	if s.Revoked || w.Now() >= s.Ends {
		return nil, Err400
	}
	if w.Config.StrictRefresh {
		if s.Spent == nil {
			s.Spent = map[string]bool{}
		}
		s.Spent[s.Refresh] = true
		s.Refresh = token("rt")
	}
	a.Refreshes++
	return a.credential(s, w.mint(a, s)), nil
}

// Logout ends the sign-in an access or refresh token belongs to.
func (w *World) Logout(access, refresh string) {
	_, s := w.byAccess(access)
	if s == nil {
		_, s = w.byRefresh(refresh)
	}
	if s != nil {
		s.Revoked = true
	}
}

// Usage is the answer of the usage endpoint.
type Usage struct {
	Account, Org  string
	Session, Week int
}

// ReadUsage is the usage endpoint.
func (w *World) ReadUsage(access string) (Usage, error) {
	a, err := w.auth(access)
	if err != nil {
		return Usage{}, err
	}
	now := w.Now()
	if w.Config.Force429 {
		return Usage{}, Err429
	}
	if w.Config.RateWindowMs > 0 {
		keep := a.Fetches[:0]
		for _, t := range a.Fetches {
			if now-t < w.Config.RateWindowMs {
				keep = append(keep, t)
			}
		}
		a.Fetches = keep
		if len(a.Fetches) >= w.Config.RateMax {
			return Usage{}, Err429
		}
		a.Fetches = append(a.Fetches, now)
	}
	a.UsageReads++
	return Usage{a.Account, a.Org, a.Session, a.Week}, nil
}

// Profile is the profile endpoint: who an access token belongs to.
func (w *World) Profile(access string) (*Account, error) { return w.auth(access) }

// Consume is the model endpoint: work done with an access token counts
// against that account's limits, and is refused once a limit is reached.
func (w *World) Consume(access string, session, week int) error {
	a, err := w.auth(access)
	if err != nil {
		return err
	}
	if a.Session >= 100 || a.Week >= 100 {
		a.Blocked++
		return ErrLimit
	}
	w.SetUsage(a, a.Session+session, a.Week+week)
	return nil
}

// Alive reports whether a credential can still be used: its access token is
// accepted, or its refresh token can renew the sign-in.
func (w *World) Alive(access, refresh string) bool {
	if _, err := w.auth(access); err == nil {
		return true
	}
	a, s := w.byRefresh(refresh)
	return a != nil && !s.Revoked && w.Now() < s.Ends
}

// SignedIn reports whether the account's most recent /login is still good:
// not ended by /logout and not run out. An earlier sign-in that a later
// /login replaced in the pool does not count; nobody holds it any more.
func (a *Account) SignedIn(now int64) bool {
	if len(a.Sessions) == 0 {
		return false
	}
	s := a.Sessions[len(a.Sessions)-1]
	return !s.Revoked && now < s.Ends
}

// TruthBetween returns every true usage value the account had at some
// moment in [from, to].
func (a *Account) TruthBetween(from, to int64) []Point {
	var out []Point
	for i, p := range a.History {
		end := int64(1<<62 - 1)
		if i+1 < len(a.History) {
			end = a.History[i+1].T
		}
		if p.T <= to && end >= from {
			out = append(out, p)
		}
	}
	return out
}
