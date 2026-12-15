package sim

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// This file simulates the parts of the `claude` CLI that claude-rotate
// depends on, as observed with Claude Code 2.1.347:
//
//   - the credential is read from .credentials.json in the config directory;
//   - an expired access token is renewed and the renewed credential is
//     written back;
//   - .claude.json remembers who is logged in (oauthAccount) and is not
//     corrected when the credential changes; it is rebuilt when missing;
//   - /usage answers from a snapshot (cachedUsageUtilization) while it is
//     young and tagged with the account in oauthAccount;
//   - a 429 from the usage endpoint prints the first line without figures,
//     and is remembered for a while;
//   - without a usable sign-in /usage prints a cost summary and exits 0.

const (
	credFile  = ".credentials.json"
	stateFile = ".claude.json"

	// SignedInLine is the first line of /usage for a subscription account.
	SignedInLine = "You are currently using your subscription to power your Claude Code usage"
	// CostSummary is what /usage prints when there is no usable sign-in.
	CostSummary = "Estimated cost:        $0.0000\nTotal duration (API):  0s\nTotal duration (wall): 0s\nTotal code changes:    0 lines added, 0 lines removed\nUsage:                 0 input, 0 output, 0 cache read, 0 cache write\n"
)

func readJSON(path string) (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	top := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, err
	}
	return top, nil
}

func writeJSON(path string, top map[string]json.RawMessage) error {
	data, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(path, data)
}

// ReadCredential returns the claudeAiOauth object of a config directory.
func ReadCredential(dir string) (Credential, error) {
	top, err := readJSON(filepath.Join(dir, credFile))
	if err != nil {
		return nil, err
	}
	raw, ok := top["claudeAiOauth"]
	if !ok {
		return nil, errors.New("no claudeAiOauth")
	}
	var c Credential
	if err := json.Unmarshal(raw, &c); err != nil || c == nil {
		return nil, errors.New("claudeAiOauth is not an object")
	}
	return c, nil
}

// WriteCredential stores c as the claudeAiOauth object, keeping other keys.
func WriteCredential(dir string, c Credential) error {
	path := filepath.Join(dir, credFile)
	top, err := readJSON(path)
	if err != nil {
		top = map[string]json.RawMessage{}
	}
	raw, _ := json.Marshal(c)
	top["claudeAiOauth"] = raw
	data, _ := json.Marshal(top)
	if err := WriteAtomic(path, data); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func str(c Credential, k string) string { s, _ := c[k].(string); return s }

func num(c Credential, k string) int64 {
	switch v := c[k].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	}
	return 0
}

// CredKey is the account and organization a credential names.
func CredKey(c Credential) string { return Key(str(c, "accountUuid"), str(c, "organizationUuid")) }

// renew exchanges the refresh token of the credential in dir and writes the
// renewed credential back, unless the file was given to another account in
// the meantime: then the file is left alone and the renewed credential is
// used by this process only.
func renew(srv *Server, dir string, c Credential) (Credential, error) {
	var fresh Credential
	err := srv.Update(func(w *World) (err error) {
		fresh, err = w.Refresh(str(c, "refreshToken"))
		return err
	})
	if err != nil {
		return nil, err
	}
	if now, err := ReadCredential(dir); err == nil && CredKey(now) == CredKey(c) {
		if err := WriteCredential(dir, fresh); err != nil {
			return nil, err
		}
	}
	return fresh, nil
}

// signIn returns a credential with an access token that has not expired,
// renewing the sign-in when needed.
func signIn(srv *Server, dir string) (Credential, error) {
	c, err := ReadCredential(dir)
	if err != nil {
		return nil, err
	}
	if num(c, "expiresAt") > srv.Now() {
		return c, nil
	}
	return renew(srv, dir, c)
}

type oauthAccount struct {
	AccountUUID      string `json:"accountUuid"`
	EmailAddress     string `json:"emailAddress"`
	OrganizationUUID string `json:"organizationUuid"`
	OrganizationName string `json:"organizationName"`
}

type known struct {
	EmailAddress  string            `json:"emailAddress"`
	Organizations map[string]string `json:"organizations"`
}

type snapshot struct {
	FetchedAtMs int64  `json:"fetchedAtMs"`
	AccountUUID string `json:"accountUuid"`
	Session     int    `json:"session"`
	Week        int    `json:"week"`
}

func loadState(dir string) map[string]json.RawMessage {
	top, err := readJSON(filepath.Join(dir, stateFile))
	if err != nil {
		return map[string]json.RawMessage{}
	}
	return top
}

func get[T any](top map[string]json.RawMessage, key string) (v T, ok bool) {
	raw, present := top[key]
	if !present || json.Unmarshal(raw, &v) != nil {
		return v, false
	}
	return v, true
}

func put(top map[string]json.RawMessage, key string, v any) {
	raw, _ := json.Marshal(v)
	top[key] = raw
}

// SetIdentity writes who is logged in to the state file, as /login does,
// and drops the usage snapshot of whoever was before.
func SetIdentity(dir string, a *Account) error {
	top := loadState(dir)
	put(top, "oauthAccount", oauthAccount{a.Account, a.Email, a.Org, a.OrgName})
	accounts, _ := get[map[string]known](top, "knownAccounts")
	if accounts == nil {
		accounts = map[string]known{}
	}
	k := accounts[a.Account]
	if k.Organizations == nil {
		k.Organizations = map[string]string{}
	}
	k.EmailAddress = a.Email
	k.Organizations[a.Org] = a.OrgName
	accounts[a.Account] = k
	put(top, "knownAccounts", accounts)
	delete(top, "cachedUsageUtilization")
	return writeJSON(filepath.Join(dir, stateFile), top)
}

// identity returns the account id the state file believes is logged in. A
// missing oauthAccount is rebuilt from the credential; a present one is
// trusted, also when it names another account.
func identity(srv *Server, dir string, c Credential) (string, error) {
	top := loadState(dir)
	if oa, ok := get[oauthAccount](top, "oauthAccount"); ok && oa.AccountUUID != "" {
		return oa.AccountUUID, nil
	}
	var a *Account
	err := srv.Update(func(w *World) (err error) {
		a, err = w.Profile(str(c, "accessToken"))
		return err
	})
	if err != nil {
		return "", err
	}
	if err := SetIdentity(dir, a); err != nil {
		return "", err
	}
	return a.Account, nil
}

func usageText(session, week int) string {
	return fmt.Sprintf("%s\n\nCurrent session: %d%% used · 1h of 5h · resets Dec 15, 3:20pm (Europe/Berlin)\n"+
		"Current week (all models): %d%% used · day 3 of 7 · resets Dec 20, 4am (Europe/Berlin)\n\n"+
		"What's contributing to your usage?\n", SignedInLine, session, week)
}

// CLIUsage is `claude -p /usage` for the config directory dir. It returns
// what the CLI prints; the exit status is always 0.
func CLIUsage(srv *Server, dir string) string {
	cfg := srv.Config()
	if srv.Advance != nil {
		srv.Advance(cfg.CLIRunMs)
	}
	c, err := signIn(srv, dir)
	if err != nil {
		return CostSummary
	}
	believed, err := identity(srv, dir, c)
	if err != nil {
		return CostSummary
	}
	noFigures := SignedInLine + "\n\nWhat's contributing to your usage?\n"

	top := loadState(dir)
	if s, ok := get[snapshot](top, "cachedUsageUtilization"); ok && s.AccountUUID == believed &&
		srv.Now()-s.FetchedAtMs < cfg.SnapshotTTLMs {
		return usageText(s.Session, s.Week)
	}
	bearer := str(c, "accessToken")
	if until, ok := get[map[string]int64](top, "sim429Until"); ok && until[bearer] > srv.Now() {
		return noFigures
	}
	var u Usage
	read := func() error {
		return srv.Update(func(w *World) (err error) {
			u, err = w.ReadUsage(str(c, "accessToken"))
			return err
		})
	}
	err = read()
	if errors.Is(err, Err401) {
		// The token was refused although it had not expired by the file:
		// renew once and ask again, as the CLI does.
		if c, err = renew(srv, dir, c); err == nil {
			err = read()
		}
	}
	switch {
	case errors.Is(err, Err429):
		top = loadState(dir)
		put(top, "sim429Until", map[string]int64{bearer: srv.Now() + cfg.Remember429Ms})
		writeJSON(filepath.Join(dir, stateFile), top)
		return noFigures
	case err != nil:
		return CostSummary
	}
	// The snapshot is tagged with the account the state file believes in,
	// not with the account the figures belong to.
	top = loadState(dir)
	put(top, "cachedUsageUtilization", snapshot{srv.Now(), believed, u.Session, u.Week})
	writeJSON(filepath.Join(dir, stateFile), top)
	return usageText(u.Session, u.Week)
}

// Window is an open Claude Code window. It reads the credential when it
// is opened and keeps it in memory from then on: a credential file that
// changes later is not noticed. It renews the sign-in with the refresh
// token it holds, and writes the renewed credential to the file if the
// file still belongs to the same account.
type Window struct {
	srv  *Server
	dir  string
	mu   sync.Mutex // guards cred, which the test's oracle reads
	cred Credential
}

// OpenWindow starts Claude Code in dir. It fails if nobody is logged in.
func OpenWindow(srv *Server, dir string) (*Window, error) {
	w := StartWindow(srv, dir)
	if w.Credential() == nil {
		return nil, errors.New("not logged in")
	}
	return w, nil
}

// StartWindow starts Claude Code in dir, also when nobody is logged in. A
// window without a credential shows "not logged in" and reads the
// credential file again when it is used, so a credential that claude-rotate
// writes a few seconds after the start is picked up. Whether the real
// Claude Code does this is not verified; it matters only for those seconds.
func StartWindow(srv *Server, dir string) *Window {
	w := &Window{srv: srv, dir: dir}
	w.load()
	return w
}

// load reads the credential file if the window holds no credential yet.
func (w *Window) load() Credential {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cred == nil {
		if c, err := ReadCredential(w.dir); err == nil && str(c, "accessToken") != "" {
			w.cred = c
		}
	}
	return w.cred
}

// Credential returns what the window holds in memory, nil if nothing.
func (w *Window) Credential() Credential {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cred
}

func (w *Window) set(c Credential) {
	w.mu.Lock()
	w.cred = c
	w.mu.Unlock()
}

// Login is /login typed into this window: the window uses the new sign-in.
func (w *Window) Login(key string) error {
	if err := CLILogin(w.srv, w.dir, key); err != nil {
		return err
	}
	c, err := ReadCredential(w.dir)
	w.set(c)
	return err
}

// Logout is /logout typed into this window: the sign-in the file holds ends
// and the window holds nothing any more.
func (w *Window) Logout() error {
	err := CLILogout(w.srv, w.dir)
	w.set(nil)
	return err
}

// Work consumes usage with the sign-in the window holds.
func (w *Window) Work(session, week int) error {
	c := w.load()
	if c == nil {
		return errors.New("not logged in")
	}
	if num(c, "expiresAt") <= w.srv.Now() {
		fresh, err := renew(w.srv, w.dir, c)
		if err != nil {
			return fmt.Errorf("not signed in: %w", err)
		}
		w.set(fresh)
		c = fresh
	}
	return w.srv.Update(func(sw *World) error { return sw.Consume(str(c, "accessToken"), session, week) })
}

// CLIWork is an interactive Claude Code session doing work in dir: it uses
// the credential that is there now, renews it if needed and consumes usage.
func CLIWork(srv *Server, dir string, session, week int) error {
	c, err := signIn(srv, dir)
	if err != nil {
		return fmt.Errorf("not signed in: %w", err)
	}
	return srv.Update(func(w *World) error { return w.Consume(str(c, "accessToken"), session, week) })
}

// CLILogin is /login as account key in dir: a new sign-in is written to the
// credential file and the state file names the account.
func CLILogin(srv *Server, dir, key string) error {
	var c Credential
	var a *Account
	err := srv.Update(func(w *World) (err error) {
		c, err = w.Login(key)
		a = w.Accounts[key]
		return err
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := WriteCredential(dir, c); err != nil {
		return err
	}
	return SetIdentity(dir, a)
}

// CLILogout is /logout in dir: the sign-in ends on the server, and the
// credential file and the account in the state file are removed.
func CLILogout(srv *Server, dir string) error {
	c, err := ReadCredential(dir)
	if err != nil {
		return err
	}
	if err := srv.Update(func(w *World) error {
		w.Logout(str(c, "accessToken"), str(c, "refreshToken"))
		return nil
	}); err != nil {
		return err
	}
	os.Remove(filepath.Join(dir, credFile))
	top := loadState(dir)
	delete(top, "oauthAccount")
	delete(top, "cachedUsageUtilization")
	return writeJSON(filepath.Join(dir, stateFile), top)
}
