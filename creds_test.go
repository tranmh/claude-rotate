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
