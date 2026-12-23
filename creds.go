package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	activeFileName = ".credentials.json"
	poolFileName   = ".credentials.rotation.v2.json"
	poolFileV1     = ".credentials.rotation.json" // read once for the migration, never written
	idFileName     = ".credentials.rotation.id"
	lockFileName   = ".credentials.rotation.lock"
	logFileName    = "credentials-rotation.log"
	oauthKey       = "claudeAiOauth"
	poolVersion    = 2
)

// The states of a claim.
const (
	claimActive    = "active"    // in the credential file of the PC that holds it
	claimDraining  = "draining"  // replaced, but Claude processes that were running may still use it
	claimMeasuring = "measuring" // in a throwaway directory for a usage check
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

// Claim says which PC holds a sign-in. Only that PC writes the sign-in into
// its credential file or runs the CLI with it, and only that PC changes its
// tokens.
type Claim struct {
	PC    string    `json:"pc"`   // the id of the PC
	Name  string    `json:"name"` // the PC's host name, for people
	Since time.Time `json:"since"`
	State string    `json:"state"` // claimActive, claimDraining or claimMeasuring
}

// Entry is one sign-in (one /login) in the rotation pool. An account can
// have several; usage, e-mail address and organization name belong to the
// account and are kept on each of its entries.
type Entry struct {
	ID  string `json:"id"`
	Rev int    `json:"rev"` // raised by the holder whenever it stores changed tokens

	AccountUUID      string          `json:"accountUuid"`
	OrganizationUUID string          `json:"organizationUuid,omitempty"`
	SubscriptionType string          `json:"subscriptionType,omitempty"`
	CapturedAt       time.Time       `json:"capturedAt"`
	OAuth            json.RawMessage `json:"claudeAiOauth"`
	Usage            *Usage          `json:"usage,omitempty"`

	// CheckedAt is when this sign-in last worked: captured, renewed or
	// measured successfully. Usage belongs to the account, so it proves
	// nothing about one sign-in; this does.
	CheckedAt *time.Time `json:"checkedAt,omitempty"`

	// Who the account is, for the log: read from Claude Code's state file on
	// a machine that has been logged in with it, and passed on by the share.
	EmailAddress     string `json:"emailAddress,omitempty"`
	OrganizationName string `json:"organizationName,omitempty"`

	// An invalid entry stays in the file but is never activated. It becomes
	// valid again when the account is captured afresh (after a new /login).
	Invalid       bool       `json:"invalid,omitempty"`
	InvalidReason string     `json:"invalidReason,omitempty"`
	InvalidAt     *time.Time `json:"invalidAt,omitempty"`

	// Claim is nil while no PC holds the sign-in. ClaimRev is raised by
	// every change of the claim, its release included, so the newer claim
	// wins when pools are merged.
	Claim    *Claim `json:"claim,omitempty"`
	ClaimRev int    `json:"claimRev,omitempty"`

	tc tokenCache // the tokens of OAuth, parsed once
}

// tokenCache holds the tokens parsed from an entry's OAuth. It belongs to
// the very byte slice it was parsed from: a copied entry or one whose OAuth
// was replaced parses again.
type tokenCache struct {
	first           *byte
	n               int
	access, refresh string
}

// markInvalid flags the entry so the rotator will not use it.
func (e *Entry) markInvalid(reason string, now time.Time) {
	at := now.UTC()
	e.Invalid, e.InvalidReason, e.InvalidAt = true, reason, &at
}

// Pool is the content of .credentials.rotation.v2.json.
type Pool struct {
	Version     int      `json:"version"`
	Credentials []*Entry `json:"credentials"`

	fromV1 bool   // migrated from a version 1 file just now, not stored yet
	raw    []byte // the file as it was read, to tell whether anything changed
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

// signIn names the sign-in for the log, such as "sign-in 3f2a19c0 of
// account 81dc3c0d/a19bd524 (jane@example.com, Example GmbH)".
func (e *Entry) signIn() string { return "sign-in " + short(e.ID) + " of account " + e.label() }

// label names the account k for the log, as Entry.label does when the pool
// holds it.
func (p *Pool) label(k acctKey) string {
	best := ""
	for _, e := range p.Credentials {
		if e.key() == k && len(e.label()) > len(best) {
			best = e.label()
		}
	}
	if best == "" {
		return k.String()
	}
	return best
}

// tokens returns the access and refresh token of the stored credential.
func (e *Entry) tokens() (access, refresh string) {
	if len(e.OAuth) == 0 {
		return "", ""
	}
	if e.tc.first != &e.OAuth[0] || e.tc.n != len(e.OAuth) {
		var m oauthMeta
		json.Unmarshal(e.OAuth, &m)
		e.tc = tokenCache{&e.OAuth[0], len(e.OAuth), m.AccessToken, m.RefreshToken}
	}
	return e.tc.access, e.tc.refresh
}

// heldBy reports whether the PC with id pc holds the sign-in.
func (e *Entry) heldBy(pc string) bool { return e.Claim != nil && e.Claim.PC == pc }

// usable reports whether the sign-in may be handed to a PC: no PC holds it
// and nothing is known against it.
func (e *Entry) usable() bool { return e.Claim == nil && !e.Invalid }

// retired reports whether the sign-in was retired after a long drain and has
// not been tested since, see testRetired.
func (e *Entry) retired() bool { return e.Invalid && e.InvalidReason == reasonStaleDrain }

// store replaces the tokens of the sign-in with a copy the holder found in
// its credential file or got back from the CLI. Storing new tokens clears an
// invalid flag: they were just issued.
func (e *Entry) store(raw json.RawMessage, meta oauthMeta, now time.Time) {
	e.OrganizationUUID = meta.OrganizationUUID
	e.SubscriptionType = meta.SubscriptionType
	e.CapturedAt = now.UTC()
	e.OAuth = append(json.RawMessage(nil), raw...)
	e.Rev++
	e.checked(now)
}

// checked records that sign-in e worked at now, which also clears an
// invalid verdict.
func (e *Entry) checked(now time.Time) {
	at := now.UTC()
	e.CheckedAt = &at
	e.Invalid, e.InvalidReason, e.InvalidAt = false, "", nil
}

// newID returns a random id for a sign-in or a PC.
func newID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		panic(err) // crypto/rand does not fail on supported systems
	}
	return hex.EncodeToString(buf)
}

// migratedID is the id a version 1 entry gets. It depends only on account
// and organization, so PCs that migrate on their own agree on it.
func migratedID(k acctKey) string {
	sum := sha256.Sum256([]byte(k.Account + "\x00" + k.Org))
	return hex.EncodeToString(sum[:8])
}

// newSignIn returns a pool entry for a sign-in the pool does not know yet.
// It starts with the account's usage figure and names, which are the same
// for every sign-in of the account.
func (p *Pool) newSignIn(raw json.RawMessage, meta oauthMeta, now time.Time) *Entry {
	e := &Entry{ID: newID(), AccountUUID: meta.AccountUUID}
	e.store(raw, meta, now)
	e.Rev = 1
	if u := p.accountUsage(meta.key()); u != nil {
		c := *u
		e.Usage = &c
	}
	for _, o := range p.entriesOf(meta.key()) {
		if e.EmailAddress == "" {
			e.EmailAddress = o.EmailAddress
		}
		if e.OrganizationName == "" {
			e.OrganizationName = o.OrganizationName
		}
	}
	return e
}

// byID returns the entry with the given id, or nil.
func (p *Pool) byID(id string) *Entry {
	for _, e := range p.Credentials {
		if e.ID == id {
			return e
		}
	}
	return nil
}

// byTokens returns the entry whose stored credential has exactly these
// tokens, or nil.
func (p *Pool) byTokens(access, refresh string) *Entry {
	for _, e := range p.Credentials {
		if a, r := e.tokens(); a == access && r == refresh {
			return e
		}
	}
	return nil
}

// entriesOf returns the sign-ins of account k.
func (p *Pool) entriesOf(k acctKey) []*Entry {
	var out []*Entry
	for _, e := range p.Credentials {
		if e.key() == k {
			out = append(out, e)
		}
	}
	return out
}

// accounts returns the accounts of the pool in the order they first appear.
func (p *Pool) accounts() []acctKey {
	var out []acctKey
	seen := map[acctKey]bool{}
	for _, e := range p.Credentials {
		if k := e.key(); !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// accountUsage returns the most recent usage figure of account k from any of
// its sign-ins, or nil.
func (p *Pool) accountUsage(k acctKey) *Usage {
	var best *Usage
	for _, e := range p.entriesOf(k) {
		if e.Usage != nil && (best == nil || e.Usage.MeasuredAt.After(best.MeasuredAt)) {
			best = e.Usage
		}
	}
	return best
}

// setUsage stores a figure on every sign-in of account k.
func (p *Pool) setUsage(k acctKey, u Usage) {
	for _, e := range p.entriesOf(k) {
		c := u
		e.Usage = &c
	}
}

// held returns the sign-ins the PC with id pc holds.
func (p *Pool) held(pc string) []*Entry {
	var out []*Entry
	for _, e := range p.Credentials {
		if e.heldBy(pc) {
			out = append(out, e)
		}
	}
	return out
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

// clearActive removes the claudeAiOauth key from the active credential file,
// keeping every other key, and makes Claude Code forget the account. A
// missing file is left missing.
func clearActive(dir string) error {
	path := filepath.Join(dir, activeFileName)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return forgetAccount(statePath(dir))
	}
	if err != nil {
		return err
	}
	top := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &top); err != nil {
			return fmt.Errorf("%s: %w", activeFileName, err)
		}
	}
	if _, ok := top[oauthKey]; ok {
		delete(top, oauthKey)
		out, err := json.Marshal(top)
		if err != nil {
			return err
		}
		if err := atomicWrite(path, out); err != nil {
			return err
		}
	}
	return forgetAccount(statePath(dir))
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

// loadPool reads the pool of config directory dir. Without a version 2
// file, the version 1 file is migrated if there is one; the result is
// written as version 2 by the next save, and the version 1 file is left
// alone from then on.
func loadPool(dir string) (*Pool, error) {
	data, err := os.ReadFile(filepath.Join(dir, poolFileName))
	if err == nil {
		return parsePool(data, poolFileName)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	data, err = os.ReadFile(filepath.Join(dir, poolFileV1))
	if errors.Is(err, os.ErrNotExist) {
		return &Pool{Version: poolVersion}, nil
	}
	if err != nil {
		return nil, err
	}
	return parsePool(data, poolFileV1)
}

// parsePool reads a pool file of either version and returns it as version 2.
func parsePool(data []byte, name string) (*Pool, error) {
	p := &Pool{}
	if err := json.Unmarshal(data, p); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if p.Version < poolVersion {
		return migrate(p), nil
	}
	p.raw = data
	return p, nil
}

// changed reports whether p differs from the file it was read from.
func (p *Pool) changed() bool {
	data, err := marshalPool(p)
	return err == nil && (p.fromV1 || !bytes.Equal(data, p.raw))
}

// migrate turns a version 1 pool, one entry per account, into a version 2
// pool: every entry becomes a sign-in with an id derived from its account,
// revision 1 and no claim. Should two entries get the same id, the newer
// credential copy wins.
func migrate(old *Pool) *Pool {
	p := &Pool{Version: poolVersion, fromV1: true}
	for _, e := range old.Credentials {
		if e == nil || e.AccountUUID == "" {
			continue
		}
		c := cloneEntry(e)
		c.ID, c.Rev, c.Claim, c.ClaimRev = migratedID(e.key()), 1, nil, 0
		if c.Usage != nil && c.CheckedAt == nil {
			// A version 1 entry was the account's only sign-in: its last
			// measurement was taken with it.
			at := c.Usage.MeasuredAt
			c.CheckedAt = &at
		}
		if d := p.byID(c.ID); d != nil {
			if compareCopies(c.OAuth, d.OAuth) > 0 {
				*d = *c
			}
			continue
		}
		p.Credentials = append(p.Credentials, c)
	}
	return p
}

func marshalPool(p *Pool) ([]byte, error) {
	p.Version = poolVersion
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

// find returns the index of the first entry of account k, or -1.
func (p *Pool) find(k acctKey) int {
	for i, e := range p.Credentials {
		if e != nil && e.key() == k {
			return i
		}
	}
	return -1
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

// refusedKeep is how long a retired sign-in that the server refused stays in
// the pool when its account has another valid one. It is not deleted at once
// so that the other PCs learn the verdict: one that still had the sign-in as
// merely retired would bring it back and test it again.
const refusedKeep = 24 * time.Hour

// purgeInvalid deletes entries that have been invalid for longer than maxAge,
// or than refusedKeep where that applies, and returns them. maxAge 0
// disables purging. Every machine
// applies the same rule after every merge, so a purged entry that a lagging
// machine brings back is deleted again instead of spreading.
func (p *Pool) purgeInvalid(now time.Time, maxAge time.Duration) []*Entry {
	if maxAge <= 0 {
		return nil
	}
	valid := map[acctKey]bool{}
	for _, e := range p.Credentials {
		if !e.Invalid {
			valid[e.key()] = true
		}
	}
	var removed []*Entry
	kept := p.Credentials[:0]
	for _, e := range p.Credentials {
		keep := maxAge
		if e.InvalidReason == reasonRefused && valid[e.key()] {
			keep = min(keep, refusedKeep)
		}
		if e.Invalid && e.InvalidAt != nil && now.Sub(*e.InvalidAt) > keep {
			removed = append(removed, e)
			continue
		}
		kept = append(kept, e)
	}
	p.Credentials = kept
	return removed
}

// pcIdentity names this PC in the claims it takes. The id is random and
// never changes; the name is the host name, for people reading -status.
type pcIdentity struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// loadIdentity reads the identity of this PC from config directory dir and
// creates it on first use.
func loadIdentity(dir string) (pcIdentity, error) {
	path := filepath.Join(dir, idFileName)
	var id pcIdentity
	data, err := os.ReadFile(path)
	if err == nil && json.Unmarshal(data, &id) == nil && id.ID != "" {
		return id, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	id.ID = newID()
	if id.Name, _ = os.Hostname(); id.Name == "" {
		id.Name = "pc-" + id.ID[:4]
	}
	data, err = json.Marshal(id)
	if err != nil {
		return id, err
	}
	return id, atomicWrite(path, append(data, '\n'))
}
