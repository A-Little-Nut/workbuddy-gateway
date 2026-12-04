package auth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseFlat(t *testing.T) {
	a, err := Parse([]byte(`{"uid":"u1","nickname":"n","access_token":"t","realm":"global","weight":3}`), "/x/u1.json")
	if err != nil {
		t.Fatal(err)
	}
	if a.UID != "u1" || a.Realm() != RealmGlobal || a.PickWeight() != 3 {
		t.Fatalf("unexpected account: %+v", a)
	}
}

func TestParseNested(t *testing.T) {
	a, err := Parse([]byte(`{"device_token":"d","auth":{"access_token":"t2","uid":"u2","domain":"www.workbuddy.ai"}}`), "/x/u2.json")
	if err != nil {
		t.Fatal(err)
	}
	if a.AccessToken != "t2" || a.Realm() != RealmGlobal || a.DeviceToken != "d" {
		t.Fatalf("unexpected account: %+v", a)
	}
}

func TestParseRejectsWithoutToken(t *testing.T) {
	if _, err := Parse([]byte(`{"uid":"u3"}`), "/x/u3.json"); err == nil {
		t.Fatal("expected error for missing access_token")
	}
}

func TestRealmFallsBackToCN(t *testing.T) {
	a := &Account{Domain: "copilot.tencent.com"}
	if a.Realm() != RealmCN {
		t.Fatalf("realm = %q", a.Realm())
	}
}

func TestLoadDirSkipsBrokenFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "good.json"), []byte(`{"access_token":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte(`ignored`), 0o600); err != nil {
		t.Fatal(err)
	}
	accounts, errs := LoadDir(dir)
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(accounts))
	}
	if len(errs) != 1 {
		t.Fatalf("errs = %d, want 1", len(errs))
	}
	if accounts[0].UID != "good" {
		t.Fatalf("uid from filename = %q", accounts[0].UID)
	}
}

func TestSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "u1.json")
	a := &Account{UID: "u1", AccessToken: "t", Path: path, RealmName: RealmCN}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	accounts, errs := LoadDir(dir)
	if len(errs) != 0 || len(accounts) != 1 {
		t.Fatalf("load after save: %d accounts, %d errors", len(accounts), len(errs))
	}
	if accounts[0].AccessToken != "t" {
		t.Fatalf("token lost: %+v", accounts[0])
	}
}
