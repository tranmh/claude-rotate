package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	activeFileName = ".credentials.json"
	poolFileName   = ".credentials.rotation.json"
	lockFileName   = ".credentials.rotation.lock"
	logFileName    = "credentials-rotation.log"
	oauthKey       = "claudeAiOauth"
)

// oauthMeta holds the few fields of the claudeAiOauth object the rotator
// needs. The object itself is always carried around verbatim.
type oauthMeta struct {
	AccessToken           string  `json:"accessToken"`
	RefreshToken          string  `json:"refreshToken"`
	ExpiresAt             float64 `json:"expiresAt"`             // access token expiry, ms since epoch
	RefreshTokenExpiresAt float64 `json:"refreshTokenExpiresAt"` // ms since epoch, 0 if absent
	SubscriptionType      string  `json:"subscriptionType"`
	AccountUUID           string  `json:"accountUuid"`
	OrganizationUUID      string  `json:"organizationUuid"`
}

// validate reports why a credential cannot be used, or nil if it can.
func (m oauthMeta) validate(now time.Time) error {
	switch {
	case m.AccessToken == "":
		return errors.New("accessToken is empty")
	case m.RefreshToken == "":
		return errors.New("refreshToken is empty")
	case m.AccountUUID == "":
		return errors.New("accountUuid is empty")
	case m.RefreshTokenExpiresAt != 0 && int64(m.RefreshTokenExpiresAt) <= now.UnixMilli():
		return errors.New("refresh token has expired")
	}
	return nil
}

// Usage is the last measurement taken for one credential.
type Usage struct {
	SessionPct    int       `json:"sessionPct"`
	WeekPct       int       `json:"weekPct"`
	SessionResets string    `json:"sessionResets,omitempty"`
	WeekResets    string    `json:"weekResets,omitempty"`
	MeasuredAt    time.Time `json:"measuredAt"`
}

// Entry is one credential in the rotation pool.
type Entry struct {
	AccountUUID      string          `json:"accountUuid"`
	OrganizationUUID string          `json:"organizationUuid,omitempty"`
	SubscriptionType string          `json:"subscriptionType,omitempty"`
	CapturedAt       time.Time       `json:"capturedAt"`
	OAuth            json.RawMessage `json:"claudeAiOauth"`
	Usage            *Usage          `json:"usage,omitempty"`

	// Who the account is, for the log: read from Claude Code's state file on
	// a machine that has been logged in with it, and passed on by the share.
	EmailAddress     string `json:"emailAddress,omitempty"`
	OrganizationName string `json:"organizationName,omitempty"`

	// An invalid entry stays in the file but is never activated. It becomes
	// valid again when the account is captured afresh (after a new /login).
	Invalid       bool       `json:"invalid,omitempty"`
	InvalidReason string     `json:"invalidReason,omitempty"`
	InvalidAt     *time.Time `json:"invalidAt,omitempty"`
}

// markInvalid flags the entry so the rotator will not use it.
func (e *Entry) markInvalid(reason string, now time.Time) {
	at := now.UTC()
	e.Invalid, e.InvalidReason, e.InvalidAt = true, reason, &at
}

// Pool is the content of .credentials.rotation.json.
type Pool struct {
	Version     int      `json:"version"`
	Credentials []*Entry `json:"credentials"`
}

// short returns a log-friendly label for an id. It is not a secret.
func short(uuid string) string {
	if len(uuid) > 8 {
		return uuid[:8]
	}
	return uuid
}

// acctKey identifies one pool entry. One account can belong to several
// organizations, each with its own credential and its own usage limits, so
// the account id alone is not enough.
type acctKey struct {
	Account, Org string
}

// String returns a log-friendly label such as "81dc3c0d/a19bd524".
func (k acctKey) String() string {
	if k.Org == "" {
		return short(k.Account)
	}
	return short(k.Account) + "/" + short(k.Org)
}

func (m oauthMeta) key() acctKey { return acctKey{m.AccountUUID, m.OrganizationUUID} }

// key falls back to the organization inside the credential itself for an
// entry that was stored without the organizationUuid field.
func (e *Entry) key() acctKey {
	k := acctKey{e.AccountUUID, e.OrganizationUUID}
	if k.Org == "" {
		var m oauthMeta
		if json.Unmarshal(e.OAuth, &m) == nil {
			k.Org = m.OrganizationUUID
		}
	}
	return k
}

// label names the entry for the log: its key and, when known, the e-mail
// address and organization a human knows the account by, such as
// "81dc3c0d/a19bd524 (jane@example.com, Example GmbH)".
func (e *Entry) label() string {
	s := e.key().String()
	switch {
	case e.EmailAddress != "" && e.OrganizationName != "":
		return s + " (" + e.EmailAddress + ", " + e.OrganizationName + ")"
	case e.EmailAddress != "" || e.OrganizationName != "":
		return s + " (" + e.EmailAddress + e.OrganizationName + ")"
	}
	return s
}

// label names the account k for the log, as Entry.label does when the pool
// holds it.
func (p *Pool) label(k acctKey) string {
	if i := p.find(k); i >= 0 {
		return p.Credentials[i].label()
	}
	return k.String()
}

// learnNames fills in the e-mail address and organization name of the pool's
// accounts from Claude Code's state file, which names the account that is
// logged in (oauthAccount) and those that were before (knownAccounts). It
// never fails: names are a convenience.
func (p *Pool) learnNames(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var state struct {
		OAuthAccount struct {
			AccountUUID      string `json:"accountUuid"`
			EmailAddress     string `json:"emailAddress"`
			OrganizationUUID string `json:"organizationUuid"`
			OrganizationName string `json:"organizationName"`
		} `json:"oauthAccount"`
		KnownAccounts map[string]struct {
			EmailAddress  string            `json:"emailAddress"`
			Organizations map[string]string `json:"organizations"`
		} `json:"knownAccounts"`
	}
	if json.Unmarshal(data, &state) != nil {
		return
	}
	emails, orgs := map[string]string{}, map[string]string{}
	for uuid, a := range state.KnownAccounts {
		emails[uuid] = a.EmailAddress
		for org, name := range a.Organizations {
			orgs[org] = name
		}
	}
	// The logged-in account is the most current source.
	if a := state.OAuthAccount; a.AccountUUID != "" {
		if a.EmailAddress != "" {
			emails[a.AccountUUID] = a.EmailAddress
		}
		if a.OrganizationUUID != "" && a.OrganizationName != "" {
			orgs[a.OrganizationUUID] = a.OrganizationName
		}
	}
	for _, e := range p.Credentials {
		k := e.key()
		if v := emails[k.Account]; v != "" {
			e.EmailAddress = v
		}
		if v := orgs[k.Org]; v != "" {
			e.OrganizationName = v
		}
	}
}

// errNoActive means this machine has nothing to work with: the active
// credential file does not exist, holds no credential, or holds one that
// cannot be used. A file that cannot be read or parsed is a different error.
var errNoActive = errors.New("no usable active credential")

// readActive returns the claudeAiOauth object of the active credential file.
func readActive(dir string) (json.RawMessage, oauthMeta, error) {
	var meta oauthMeta
	data, err := os.ReadFile(filepath.Join(dir, activeFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, meta, fmt.Errorf("%w: %s does not exist", errNoActive, activeFileName)
	}
	if err != nil {
		return nil, meta, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, meta, fmt.Errorf("%w: %s is empty", errNoActive, activeFileName)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, meta, fmt.Errorf("%s: %w", activeFileName, err)
	}
	raw, ok := top[oauthKey]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return nil, meta, fmt.Errorf("%w: %s has no %q key", errNoActive, activeFileName, oauthKey)
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, meta, fmt.Errorf("%s: %w", activeFileName, err)
	}
	return raw, meta, nil
}

// writeActive replaces only the claudeAiOauth key of the active credential
// file and keeps every other top-level key.
func writeActive(dir string, raw json.RawMessage) error {
	path := filepath.Join(dir, activeFileName)
	top := map[string]json.RawMessage{}
	if data, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &top); err != nil {
			return fmt.Errorf("%s: %w", activeFileName, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	top[oauthKey] = raw
	data, err := json.Marshal(top)
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

// stateFileName is Claude Code's own state file. Next to much else it holds
// who is logged in (oauthAccount) and a snapshot of that account's usage
// (cachedUsageUtilization) that `/usage` answers from for about a minute.
const stateFileName = ".claude.json"

// stateKeys are the entries of the state file that describe the logged-in
// account. Claude Code rebuilds both from the credential when they are missing.
var stateKeys = []string{"oauthAccount", "cachedUsageUtilization"}

// statePath returns where Claude Code keeps its state file for config
// directory dir: inside the directory when CLAUDE_CONFIG_DIR names it, and
// next to the default ~/.claude otherwise.
func statePath(dir string) string {
	if os.Getenv("CLAUDE_CONFIG_DIR") == "" {
		if home, err := os.UserHomeDir(); err == nil && filepath.Clean(dir) == filepath.Join(home, ".claude") {
			return filepath.Join(home, stateFileName)
		}
	}
	return filepath.Join(dir, stateFileName)
}

// forgetAccount removes what the state file remembers about the logged-in
// account. Without this, Claude Code goes on believing the previous account
// is logged in after a switch, and `/usage` reports that account's figures
// from its snapshot instead of asking for the new one's.
func forgetAccount(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(data)) == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	found := false
	for _, k := range stateKeys {
		if _, ok := top[k]; ok {
			delete(top, k)
			found = true
		}
	}
	if !found {
		return nil
	}
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, out)
}

// switchActive makes another account the active one: it writes the
// credential and makes Claude Code forget the account it replaces.
func switchActive(dir string, raw json.RawMessage) error {
	if err := writeActive(dir, raw); err != nil {
		return err
	}
	if err := forgetAccount(statePath(dir)); err != nil {
		return fmt.Errorf("clear the previous account from %s: %w", stateFileName, err)
	}
	return nil
}

// atomicWrite writes data to path with mode 600 through a temp file and a
// rename, so readers never see a half-written file.
func atomicWrite(path string, data []byte) error {
	return atomicWriteIf(path, data, nil)
}

// atomicWriteIf is atomicWrite with a last check just before the file is put
// in place; if check fails nothing changes.
func atomicWriteIf(path string, data []byte, check func() error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-rotation-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	// CreateTemp already creates the file with mode 600.
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return os.Rename(tmpName, path)
}

// tmpPattern names the temp files of atomicWrite.
const tmpPattern = ".tmp-rotation-*"

// sweep removes what a rotator that was killed in the middle of a check
// left in its config directory: half-written files, and the throwaway
// directory of a measurement, which holds a credential. Only one rotator
// runs per directory and it calls this between checks, so nothing found
// here is still in use.
func sweep(dir string) {
	for _, pattern := range []string{tmpPattern, idleDirPattern} {
		old, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, path := range old {
			os.RemoveAll(path)
		}
	}
}

func loadPool(dir string) (*Pool, error) {
	p := &Pool{Version: 1}
	data, err := os.ReadFile(filepath.Join(dir, poolFileName))
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, p); err != nil {
		return nil, fmt.Errorf("%s: %w", poolFileName, err)
	}
	if p.Version == 0 {
		p.Version = 1
	}
	return p, nil
}

func marshalPool(p *Pool) ([]byte, error) {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func savePool(dir string, p *Pool) error {
	data, err := marshalPool(p)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, poolFileName), data)
}

// find returns the index of the entry for k, or -1.
func (p *Pool) find(k acctKey) int {
	for i, e := range p.Credentials {
		if e != nil && e.key() == k {
			return i
		}
	}
	return -1
}

// upsert stores a copy of a credential and reports whether the account
// (in that organization) is new to the pool. Existing usage figures are kept. Storing a copy with
// different tokens (a refresh or a new login) clears an invalid flag.
func (p *Pool) upsert(raw json.RawMessage, meta oauthMeta, now time.Time) (added bool) {
	i := p.find(meta.key())
	if i < 0 {
		p.Credentials = append(p.Credentials, &Entry{AccountUUID: meta.AccountUUID, OrganizationUUID: meta.OrganizationUUID})
		i = len(p.Credentials) - 1
		added = true
	}
	e := p.Credentials[i]
	var old oauthMeta
	json.Unmarshal(e.OAuth, &old)
	if !added && old.AccessToken == meta.AccessToken && old.RefreshToken == meta.RefreshToken {
		return false
	}
	e.OrganizationUUID = meta.OrganizationUUID
	e.SubscriptionType = meta.SubscriptionType
	e.CapturedAt = now.UTC()
	e.OAuth = append(json.RawMessage(nil), raw...)
	e.Invalid, e.InvalidReason, e.InvalidAt = false, "", nil
	return added
}

// checkEntries flags every stored credential that fails the structural
// checks (unreadable, missing token or account id, refresh token expired) and
// returns the entries it newly flagged.
func (p *Pool) checkEntries(now time.Time) []*Entry {
	var flagged []*Entry
	for _, e := range p.Credentials {
		if e.Invalid {
			continue
		}
		var meta oauthMeta
		err := json.Unmarshal(e.OAuth, &meta)
		if err == nil {
			err = meta.validate(now)
		}
		if err == nil && meta.AccountUUID != e.AccountUUID {
			err = errors.New("accountUuid does not match the stored credential")
		}
		if err == nil && meta.OrganizationUUID != e.key().Org {
			err = errors.New("organizationUuid does not match the stored credential")
		}
		if err != nil {
			e.markInvalid(err.Error(), now)
			flagged = append(flagged, e)
		}
	}
	return flagged
}

// purgeInvalid deletes entries that have been invalid for longer than maxAge
// and returns them. maxAge 0 disables purging. Every machine
// applies the same rule after every merge, so a purged entry that a lagging
// machine brings back is deleted again instead of spreading.
func (p *Pool) purgeInvalid(now time.Time, maxAge time.Duration) []*Entry {
	if maxAge <= 0 {
		return nil
	}
	var removed []*Entry
	kept := p.Credentials[:0]
	for _, e := range p.Credentials {
		if e.Invalid && e.InvalidAt != nil && now.Sub(*e.InvalidAt) > maxAge {
			removed = append(removed, e)
			continue
		}
		kept = append(kept, e)
	}
	p.Credentials = kept
	return removed
}
