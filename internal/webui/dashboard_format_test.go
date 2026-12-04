package webui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// TestFormatCreditsIsNeverAbbreviated pins the balance format: every page uses
// the same grouped digits, so 3600 must never read "3.6K" again.
func TestFormatCreditsIsNeverAbbreviated(t *testing.T) {
	cases := map[int64]string{
		0:         "0",
		42:        "42",
		999:       "999",
		1_000:     "1,000",
		3_600:     "3,600",
		999_999:   "999,999",
		1_000_000: "1,000,000",
		128_400:   "128,400",
		-1_250:    "-1,250",
	}
	for in, want := range cases {
		if got := formatCredits(in); got != want {
			t.Errorf("formatCredits(%d) = %q, want %q", in, got, want)
		}
	}
}

// TestAccountsAndOverviewShowFullCredits checks the two pages that used to
// abbreviate: the account table and the overview KPI/table.
func TestAccountsAndOverviewShowFullCredits(t *testing.T) {
	s, _, _, _ := creditsFixture(t)
	cookie := login(t, s)

	accounts := get(t, s, "/ui/accounts", cookie).Body.String()
	for _, want := range []string{"9,800", "5,000"} {
		if !strings.Contains(accounts, want) {
			t.Fatalf("accounts page missing %q", want)
		}
	}
	for _, bad := range []string{"9.8k", "9.8K", "5.0k", "5.0K"} {
		if strings.Contains(accounts, bad) {
			t.Fatalf("accounts page still abbreviates: %q", bad)
		}
	}

	overview := get(t, s, "/ui/overview", cookie).Body.String()
	if !strings.Contains(overview, `data-kpi="credits">14,800<`) {
		t.Fatalf("overview KPI is not grouped: %s", excerpt(overview, `data-kpi="credits"`))
	}
}

// TestCreditsSelectorShortensUID pins the account filter wording and the full
// uid in the title attribute, which is where the overflowing uuid moved.
func TestCreditsSelectorShortensUID(t *testing.T) {
	const uid = "7f29c20f-7f92-4ee5-9f2b-7336e3b16709"
	dir := t.TempDir()
	writeAccountFile(t, dir, uid, "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)
	s := newPageServer(t, p, Options{AuthDir: dir})
	cookie := login(t, s)

	body := get(t, s, "/ui/credits", cookie).Body.String()
	for _, want := range []string{
		`>猫猫头 · 7f29c20f</option>`,
		`title="猫猫头 · ` + uid + `"`,
		`title="全部账号"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("credits selector missing %q", want)
		}
	}
	if strings.Contains(body, `>猫猫头 · `+uid+`</option>`) {
		t.Fatal("credits selector still renders the full uid as visible text")
	}

	// Selecting the account moves the full uid to the trigger's title.
	body = get(t, s, "/ui/credits?account="+uid, cookie).Body.String()
	if !strings.Contains(body, `title="猫猫头 · `+uid+`"`) {
		t.Fatalf("selected account title missing the full uid: %s", excerpt(body, "<uk-select"))
	}
}

// TestModelsPageDashesMissingMetadata keeps the fallback honest: a catalogue
// that reports none of the fields renders an em dash, not a zero or a blank.
func TestModelsPageDashesMissingMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"mystery-model","maxOutputTokens":4096}],`+
			`"agents":[{"name":"cli","models":["mystery-model"]}]}}`)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, ChatBaseGlobal: srv.URL}
	s := newPageServer(t, p, Options{Upstream: up, AuthDir: dir})
	cookie := login(t, s)

	body := decodeHTML(get(t, s, "/ui/models", cookie).Body.String())
	if !strings.Contains(body, "mystery-model") {
		t.Fatal("models page did not render the catalogue row")
	}
	for _, want := range []string{
		`<td class="num" title="上下文窗口 — tokens">—</td>`,
		`<td class="cell-sub nowrap" title="—">—</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("models page missing the dash fallback %q", want)
		}
	}
	// maxOutputTokens=4096 is metadata the row does have; it must render.
	if !strings.Contains(body, `>4,096</td>`) {
		t.Fatal("models page dropped the max output it did receive")
	}
}

// excerpt returns a short window around marker for failure messages.
func excerpt(s, marker string) string {
	i := strings.Index(s, marker)
	if i < 0 {
		return "<marker not found>"
	}
	end := min(len(s), i+160)
	return s[i:end]
}
