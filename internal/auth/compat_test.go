package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The previous gateway writes {"auth":{...},"account":{...}} with camelCase
// keys, while its CLI writes a flat snake_case object. Both must load, and Save
// must not destroy what it does not understand.
func TestParseAcceptsEveryShapeInTheWild(t *testing.T) {
	cases := []struct{ name, doc, wantUID, wantEnt, wantTok string }{
		{"flat-camel", `{"accessToken":"a1","refreshToken":"r1","expiresAt":99,"uid":"u1","nickname":"N","enterpriseId":"e1","domain":"d","realm":"global","proxy":"p1","skip_tasks":true}`, "u1", "e1", "a1"},
		{"flat-snake", `{"access_token":"a2","uid":"u2"}`, "u2", "", "a2"},
		{"nested", `{"auth":{"accessToken":"a3","refreshToken":"r3","domain":"www.workbuddy.ai"},"account":{"uid":"u3","enterpriseId":"e3","nickname":"M"},"proxy":"p3"}`, "u3", "e3", "a3"},
		{"nested-snake", `{"auth":{"access_token":"a4"},"account":{"uid":"u4","enterprise_id":"e4"}}`, "u4", "e4", "a4"},
	}
	for _, c := range cases {
		a, err := Parse([]byte(c.doc), "/tmp/"+c.name+".json")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if a.UID != c.wantUID || a.EnterpriseID != c.wantEnt || a.AccessToken != c.wantTok {
			t.Fatalf("%s: uid=%q ent=%q tok=%q", c.name, a.UID, a.EnterpriseID, a.AccessToken)
		}
		if c.name == "flat-camel" && (a.RefreshToken != "r1" || a.ExpiresAt != 99 || a.ProxyName != "p1" || !a.SkipTasks || !a.IsGlobal()) {
			t.Fatalf("flat-camel fields lost: %+v", a)
		}
	}
}

func TestSavePreservesShapeAndUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workbuddy-u1.json")
	doc := `{"auth":{"accessToken":"old","refreshToken":"old-r"},"account":{"uid":"u1","enterpriseId":"e1","nickname":"N"},"proxy":"line-a","weight":2,"some_future_field":{"x":1}}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := Parse([]byte(doc), path)
	if err != nil {
		t.Fatal(err)
	}
	a.ApplyRefresh("new", "new-r", "", 123)
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	for _, want := range []string{`"accessToken": "new"`, `"refreshToken": "new-r"`, `"enterpriseId": "e1"`, `"proxy": "line-a"`, `"some_future_field"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("saved file lost %s:\n%s", want, out)
		}
	}
	again, err := Parse(raw, path)
	if err != nil {
		t.Fatalf("saved file no longer parses: %v", err)
	}
	if again.AccessToken != "new" || again.EnterpriseID != "e1" || again.ProxyName != "line-a" {
		t.Fatalf("round trip lost fields: %+v", again)
	}
}

// Fields spelled the same way in both conventions must survive Save: writing
// then deleting them would drop uid, domain and nickname from every file.
func TestSaveKeepsIdenticallySpelledFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workbuddy-keep.json")
	doc := `{"auth":{"accessToken":"a","domain":"www.codebuddy.cn"},"account":{"uid":"keep","nickname":"Nick","enterpriseId":"e"}}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := Parse([]byte(doc), path)
	if err != nil {
		t.Fatal(err)
	}
	a.ApplyRefresh("b", "b-r", "", 0)
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Parse(raw, path)
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	if again.UID != "keep" || again.Nickname != "Nick" || again.Domain != "www.codebuddy.cn" || again.EnterpriseID != "e" {
		t.Fatalf("fields lost after save: %+v\n%s", again, raw)
	}
}
