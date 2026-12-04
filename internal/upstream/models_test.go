package upstream

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

// The v3 catalogue comes in two shapes: a plain id list and an object list that
// sometimes omits id (falling back to name) and advertises a single effort
// level instead of an array.
func TestFetchV3ModelsShapes(t *testing.T) {
	cases := []struct {
		name, body string
		wantIDs    []string
		wantEffort string
	}{
		{"narrow", `{"code":0,"data":["m1","m2"]}`, []string{"m1", "m2"}, ""},
		{"object", `{"code":0,"data":{"models":[{"id":"m3","maxOutputTokens":4096,"reasoning":{"effort":"high"}},{"name":"m4","maxOutputTokens":4096}]}}`, []string{"m3", "m4"}, "high"},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(c.body))
		}))
		client := New()
		client.ChatBaseCN = srv.URL
		acct := &auth.Account{UID: "u", AccessToken: "t"}
		got, err := client.fetchV3Models(acct)
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(got) != len(c.wantIDs) {
			t.Fatalf("%s: got %d models (%v)", c.name, len(got), got)
		}
		for i, id := range c.wantIDs {
			if got[i].ID != id {
				t.Fatalf("%s: model %d = %q, want %q", c.name, i, got[i].ID, id)
			}
		}
		if c.wantEffort != "" && (len(got[0].Efforts) != 1 || got[0].Efforts[0] != c.wantEffort) {
			t.Fatalf("%s: efforts = %v, want [%s]", c.name, got[0].Efforts, c.wantEffort)
		}
	}
}
