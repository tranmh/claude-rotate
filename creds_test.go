package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteActiveKeepsOtherKeysAndMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, activeFileName)
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":`+string(oauth("A"))+`,"otherKey":{"keep":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeActive(dir, oauth("B")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	if string(top["otherKey"]) != `{"keep":true}` {
		t.Fatalf("otherKey = %s", top["otherKey"])
	}
	if string(top[oauthKey]) != string(oauth("B")) {
		t.Fatalf("oauth object not stored verbatim: %s", top[oauthKey])
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".tmp-rotation-*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestPoolRoundTripKeepsUnknownFieldsAndMode(t *testing.T) {
	dir := t.TempDir()
	p := &Pool{Version: 1}
	var meta oauthMeta
	json.Unmarshal(oauth("A"), &meta)
	if !p.upsert(oauth("A"), meta, t0) {
		t.Fatal("first upsert should add")
	}
	p.Credentials[0].Usage = storedAt(1, 2, t0)
	if p.upsert(oauth("A"), meta, t0) {
		t.Fatal("second upsert should not add")
	}
	if p.Credentials[0].Usage == nil {
		t.Fatal("upsert dropped usage")
	}
	if err := savePool(dir, p); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(filepath.Join(dir, poolFileName))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	q, err := loadPool(dir)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	json.Unmarshal(q.Credentials[0].OAuth, &obj)
	if string(obj["futureField"]) == "" {
		t.Fatal("unknown field lost in round trip")
	}
}

func TestValidate(t *testing.T) {
	ok := oauthMeta{AccessToken: "a", RefreshToken: "r", AccountUUID: "u"}
	if err := ok.validate(t0); err != nil {
		t.Fatal(err)
	}
	expired := ok
	expired.RefreshTokenExpiresAt = float64(t0.Add(-time.Minute).UnixMilli())
	noRefresh := ok
	noRefresh.RefreshToken = ""
	noUUID := ok
	noUUID.AccountUUID = ""
	for name, m := range map[string]oauthMeta{"expired": expired, "noRefresh": noRefresh, "noUUID": noUUID} {
		if m.validate(t0) == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestCheckEntriesFlagsBadCredentialsAndKeepsThem(t *testing.T) {
	p := &Pool{Credentials: []*Entry{
		{AccountUUID: "A", OAuth: oauth("A")},
		{AccountUUID: "B", OAuth: json.RawMessage(`{"accessToken":"a","refreshToken":"r","accountUuid":"B","refreshTokenExpiresAt":1}`)},
		{AccountUUID: "C", OAuth: json.RawMessage(`{"accessToken":"a","accountUuid":"C"}`)},
		{AccountUUID: "D", OAuth: json.RawMessage(`not json`)},
		{AccountUUID: "E", OAuth: oauth("other")},
	}}
	flagged := p.checkEntries(t0)
	if len(flagged) != 4 || len(p.Credentials) != 5 {
		t.Fatalf("flagged = %d, kept = %d; want 4, 5", len(flagged), len(p.Credentials))
	}
	if p.Credentials[0].Invalid {
		t.Fatal("A should stay valid")
	}
	for _, e := range p.Credentials[1:] {
		if !e.Invalid || e.InvalidReason == "" || e.InvalidAt == nil {
			t.Errorf("%s: not flagged properly: %+v", e.AccountUUID, e)
		}
	}
	if again := p.checkEntries(t0); len(again) != 0 {
		t.Fatalf("flagged twice: %d", len(again))
	}
}

func TestUpsertClearsInvalid(t *testing.T) {
	p := &Pool{Credentials: []*Entry{{AccountUUID: "A", OrganizationUUID: "org", OAuth: json.RawMessage(`{}`)}}}
	p.checkEntries(t0)
	var meta oauthMeta
	json.Unmarshal(oauth("A"), &meta)
	p.upsert(oauth("A"), meta, t0)
	if e := p.Credentials[0]; e.Invalid || e.InvalidReason != "" || e.InvalidAt != nil {
		t.Fatalf("still invalid after fresh capture: %+v", e)
	}
}

func TestSwitchActiveForgetsPreviousAccount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	state := filepath.Join(dir, stateFileName)
	if err := os.WriteFile(state, []byte(`{"numStartups":7,"oauthAccount":{"accountUuid":"A"},"cachedUsageUtilization":{"accountUuid":"A","utilization":{"five_hour":{"utilization":96}}},"big":12345678901234567890,"projects":{"/x":{"a":"<b>"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := switchActive(dir, oauth("B")); err != nil {
		t.Fatal(err)
	}
	if got := activeUUID(t, dir); got != "B" {
		t.Fatalf("active account = %s, want B", got)
	}
	data, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	for _, k := range stateKeys {
		if _, ok := top[k]; ok {
			t.Errorf("%s is still in the state file", k)
		}
	}
	if string(top["numStartups"]) != "7" || string(top["big"]) != "12345678901234567890" {
		t.Errorf("other keys changed: %s", data)
	}
	var projects map[string]map[string]string
	if err := json.Unmarshal(top["projects"], &projects); err != nil || projects["/x"]["a"] != "<b>" {
		t.Errorf("projects changed: %s (%v)", top["projects"], err)
	}
}

func TestForgetAccountLeavesOtherFilesAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFileName)
	if err := forgetAccount(path); err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a missing state file was created")
	}
	const plain = "{\n  \"numStartups\": 7\n}\n"
	if err := os.WriteFile(path, []byte(plain), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := forgetAccount(path); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != plain {
		t.Errorf("a file without account keys was rewritten: %q", data)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := forgetAccount(path); err == nil {
		t.Error("no error for a corrupt state file")
	}
	if data, _ := os.ReadFile(path); string(data) != "{not json" {
		t.Errorf("a corrupt state file was changed: %q", data)
	}
}

func TestStatePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if got, want := statePath(filepath.Join(home, ".claude")), filepath.Join(home, stateFileName); got != want {
		t.Errorf("default directory: %s, want %s", got, want)
	}
	other := filepath.Join(home, "other")
	if got, want := statePath(other), filepath.Join(other, stateFileName); got != want {
		t.Errorf("-claude-dir: %s, want %s", got, want)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	if got, want := statePath(filepath.Join(home, ".claude")), filepath.Join(home, ".claude", stateFileName); got != want {
		t.Errorf("CLAUDE_CONFIG_DIR set: %s, want %s", got, want)
	}
}

func TestLearnNamesAndLabel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFileName)
	// A is logged in; B was before, in two organizations; C is unknown here.
	state := `{"oauthAccount":{"accountUuid":"A","emailAddress":"a@example.com","organizationUuid":"org","organizationName":"Example GmbH"},
		"knownAccounts":{"A":{"emailAddress":"old@example.com","organizations":{"org":"Old Name"}},
		                 "B":{"emailAddress":"b@example.com","organizations":{"org":"Old Name","org2":"Second Ltd"}}}}`
	if err := os.WriteFile(path, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	b2 := json.RawMessage(`{"accessToken":"at","refreshToken":"rt","accountUuid":"B","organizationUuid":"org2"}`)
	p := &Pool{Version: 1, Credentials: []*Entry{
		{AccountUUID: "A", OAuth: oauth("A")},
		{AccountUUID: "B", OAuth: oauth("B")},
		{AccountUUID: "B", OrganizationUUID: "org2", OAuth: b2},
		{AccountUUID: "C", OAuth: oauth("C"), EmailAddress: "c@example.com"},
		{AccountUUID: "D", OrganizationUUID: "nowhere", OAuth: oauth("D")},
	}}
	p.learnNames(path)
	want := []string{
		"A/org (a@example.com, Example GmbH)",
		"B/org (b@example.com, Example GmbH)",
		"B/org2 (b@example.com, Second Ltd)",
		"C/org (c@example.com, Example GmbH)", // e-mail from another machine is kept
		"D/nowhere",
	}
	for i, e := range p.Credentials {
		if got := e.label(); got != want[i] {
			t.Errorf("label %d = %q, want %q", i, got, want[i])
		}
	}
	if got := p.label(acctKey{"Z", "org"}); got != "Z/org" {
		t.Errorf("unknown account: %q", got)
	}

	// A missing or corrupt state file changes nothing.
	p.learnNames(filepath.Join(dir, "missing"))
	os.WriteFile(path, []byte("{not json"), 0o600)
	p.learnNames(path)
	if got := p.Credentials[0].label(); got != want[0] {
		t.Errorf("names lost: %q", got)
	}
}
