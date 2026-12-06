package upstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

// testModel is one catalogue entry as the console endpoint shapes it.
type testModel struct {
	id      string
	credits string
}

// catalogueBody renders the {code,data:{models,agents}} envelope. Only the
// "cli" agent is exposed, matching what the gateway consumes upstream.
func catalogueBody(models ...testModel) string {
	entries := make([]string, 0, len(models))
	ids := make([]string, 0, len(models))
	for _, m := range models {
		entries = append(entries, fmt.Sprintf(`{"id":%q,"maxOutputTokens":4096,"credits":%q}`, m.id, m.credits))
		ids = append(ids, strconv.Quote(m.id))
	}
	return fmt.Sprintf(`{"code":0,"data":{"models":[%s],"agents":[{"name":"cli","models":[%s]}]}}`,
		strings.Join(entries, ","), strings.Join(ids, ","))
}

// newCatalogueServer answers the console catalogue by bearer token. A token
// absent from byToken gets a 500, which is how tests inject a broken account.
func newCatalogueServer(t *testing.T, byToken map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != cnModelsPath {
			http.NotFound(w, r)
			return
		}
		body, ok := byToken[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			http.Error(w, "upstream boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func matrixClient(srv *httptest.Server) *Client {
	c := New()
	c.ChatBaseCN = srv.URL
	c.ChatBaseGlobal = srv.URL
	return c
}

func matrixAccount(uid, token string) *auth.Account {
	return &auth.Account{UID: uid, AccessToken: token, RealmName: auth.RealmCN}
}

// Two catalogues with one shared model: the intersection lists both accounts,
// the differences list one and report the other as missing.
func TestModelMatrixMergesCatalogues(t *testing.T) {
	srv := newCatalogueServer(t, map[string]string{
		"token-a": catalogueBody(
			testModel{"claude-sonnet-4", "2x"},
			testModel{"gpt-5", "0"},
		),
		"token-b": catalogueBody(
			testModel{"gpt-5", "1.5x"},
			testModel{"deepseek-v4-flash", ""},
		),
	})
	got, err := matrixClient(srv).ModelMatrix(context.Background(), []AccountRef{
		matrixAccount("acct-a", "token-a"),
		matrixAccount("acct-b", "token-b"),
	})
	if err != nil {
		t.Fatalf("ModelMatrix: %v", err)
	}
	if len(got.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", got.Warnings)
	}
	want := []ModelUsage{
		// Shared model first (2 accounts), then the singles by name.
		// The fixture catalogue reports maxOutputTokens=4096 for every entry;
		// context window and efforts stay zero/empty because it does not.
		{Model: "gpt-5", Vendor: "openai", MaxOutput: 4096, Multiplier: 1.5, HasMultiplier: true, Available: []string{"acct-a", "acct-b"}, Missing: []string{}},
		{Model: "claude-sonnet-4", Vendor: "anthropic", MaxOutput: 4096, Multiplier: 2, HasMultiplier: true, Available: []string{"acct-a"}, Missing: []string{"acct-b"}},
		// No credits field in either catalogue: the rate stays unknown, which
		// the page renders as an em dash rather than a guessed 1x.
		{Model: "deepseek-v4-flash", Vendor: "deepseek", MaxOutput: 4096, Multiplier: 0, HasMultiplier: false, Available: []string{"acct-b"}, Missing: []string{"acct-a"}},
	}
	if !reflect.DeepEqual(got.Models, want) {
		t.Fatalf("matrix mismatch\n got: %+v\nwant: %+v", got.Models, want)
	}
	if got.Models[0].Multiplier != 1.5 {
		t.Fatalf("gpt-5 multiplier = %v, want the first non-zero 1.5", got.Models[0].Multiplier)
	}
}

// One account failing must not fail the matrix: it shows up in every Missing
// list and its error is reported as a warning.
func TestModelMatrixSurvivesAccountFailure(t *testing.T) {
	srv := newCatalogueServer(t, map[string]string{
		"token-ok": catalogueBody(testModel{"gpt-5", "1x"}, testModel{"glm-5", "1x"}),
	})
	got, err := matrixClient(srv).ModelMatrix(context.Background(), []AccountRef{
		matrixAccount("acct-ok", "token-ok"),
		matrixAccount("acct-bad", "token-bad"),
	})
	if err != nil {
		t.Fatalf("ModelMatrix must tolerate one failed account, got %v", err)
	}
	if len(got.Models) != 2 {
		t.Fatalf("got %d models (%+v), want 2 from the healthy account", len(got.Models), got.Models)
	}
	for _, m := range got.Models {
		if !reflect.DeepEqual(m.Available, []string{"acct-ok"}) {
			t.Fatalf("%s available = %v, want [acct-ok]", m.Model, m.Available)
		}
		if !reflect.DeepEqual(m.Missing, []string{"acct-bad"}) {
			t.Fatalf("%s missing = %v, want [acct-bad]", m.Model, m.Missing)
		}
	}
	if len(got.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one", got.Warnings)
	}
	if w := got.Warnings[0]; !strings.Contains(w, "acct-bad") || !strings.Contains(w, "500") {
		t.Fatalf("warning %q should name the account and the status", w)
	}
}

// The same pool must render identically on every call, regardless of which
// account's request finishes first.
func TestModelMatrixIsStable(t *testing.T) {
	srv := newCatalogueServer(t, map[string]string{
		"token-a": catalogueBody(testModel{"gpt-5", "1x"}, testModel{"kimi-k2", "1x"}),
		"token-b": catalogueBody(testModel{"gpt-5", "1x"}, testModel{"claude-sonnet-4", "1x"}),
		"token-c": catalogueBody(testModel{"gpt-5", "1x"}),
	})
	c := matrixClient(srv)
	accounts := []AccountRef{
		matrixAccount("acct-c", "token-c"),
		matrixAccount("acct-a", "token-a"),
		matrixAccount("acct-b", "token-b"),
	}
	first, err := c.ModelMatrix(context.Background(), accounts)
	if err != nil {
		t.Fatalf("first ModelMatrix: %v", err)
	}
	second, err := c.ModelMatrix(context.Background(), accounts)
	if err != nil {
		t.Fatalf("second ModelMatrix: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("matrix is not stable\nfirst: %+v\nsecond: %+v", first, second)
	}
	// Ordering is part of the contract: most-served model first, ties by name.
	if got := first.Models[0].Model; got != "gpt-5" {
		t.Fatalf("first model = %q, want gpt-5", got)
	}
}

// Realm routing stays with the catalogue fetch: a global account must hit the
// /v2 path without the matrix knowing anything about it.
func TestModelMatrixUsesAccountRealmPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != globalModelsPath {
			http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(catalogueBody(testModel{"gpt-5", "1x"})))
	}))
	t.Cleanup(srv.Close)
	got, err := matrixClient(srv).ModelMatrix(context.Background(), []AccountRef{
		{UID: "acct-global", AccessToken: "token-g", RealmName: auth.RealmGlobal},
	})
	if err != nil {
		t.Fatalf("ModelMatrix: %v", err)
	}
	if len(got.Models) != 1 || got.Models[0].Model != "gpt-5" {
		t.Fatalf("global account did not use %s: %+v", globalModelsPath, got.Models)
	}
}

// When the enterprise models endpoint returns 404 (as workbuddy.ai does),
// ModelMatrix must fall back to /v3/config so the UI model page is populated.
func TestModelMatrixFallsBackToV3Config(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case globalModelsPath:
			http.Error(w, `{"error_msg":"404 Route Not Found"}`, http.StatusNotFound)
		case "/v3/config":
			_, _ = w.Write([]byte(`{"code":0,"data":{"models":[{"id":"deepseek-v4.1-flash","maxInputTokens":200000,"maxOutputTokens":32000,"credits":"x0.05","reasoning":{"supportedEfforts":["low","high"]}}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	got, err := matrixClient(srv).ModelMatrix(context.Background(), []AccountRef{
		{UID: "acct-global", AccessToken: "token-g", RealmName: auth.RealmGlobal},
	})
	if err != nil {
		t.Fatalf("ModelMatrix: %v", err)
	}
	if len(got.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", got.Warnings)
	}
	if len(got.Models) != 1 || got.Models[0].Model != "deepseek-v4.1-flash" {
		t.Fatalf("got models %+v, want [deepseek-v4.1-flash]", got.Models)
	}
	if got.Models[0].Multiplier != 0.05 || !got.Models[0].HasMultiplier {
		t.Fatalf("multiplier = (%v, %v), want (0.05, true)", got.Models[0].Multiplier, got.Models[0].HasMultiplier)
	}
}

// Entries that cannot form a column are skipped with a warning instead of
// duplicating accounts or emitting an empty uid.
func TestModelMatrixDeduplicatesAccounts(t *testing.T) {
	srv := newCatalogueServer(t, map[string]string{
		"token-a": catalogueBody(testModel{"gpt-5", "1x"}),
	})
	got, err := matrixClient(srv).ModelMatrix(context.Background(), []AccountRef{
		matrixAccount("acct-a", "token-a"),
		nil,
		matrixAccount("acct-a", "token-a"),
	})
	if err != nil {
		t.Fatalf("ModelMatrix: %v", err)
	}
	if len(got.Models) != 1 || !reflect.DeepEqual(got.Models[0].Available, []string{"acct-a"}) {
		t.Fatalf("duplicate account leaked into the matrix: %+v", got.Models)
	}
	if len(got.Warnings) != 2 {
		t.Fatalf("warnings = %v, want one for nil and one for the duplicate", got.Warnings)
	}
}

// The pool is probed in parallel, but never past matrixConcurrency at once.
func TestModelMatrixLimitsConcurrency(t *testing.T) {
	var inflight, peak atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		// Hold the slot long enough for overlapping requests to pile up.
		time.Sleep(10 * time.Millisecond)
		inflight.Add(-1)
		_, _ = w.Write([]byte(catalogueBody(testModel{"gpt-5", "1x"})))
	}))
	t.Cleanup(srv.Close)

	accounts := make([]AccountRef, 0, 12)
	for i := range 12 {
		accounts = append(accounts, matrixAccount(fmt.Sprintf("acct-%02d", i), fmt.Sprintf("token-%d", i)))
	}
	got, err := matrixClient(srv).ModelMatrix(context.Background(), accounts)
	if err != nil {
		t.Fatalf("ModelMatrix: %v", err)
	}
	if len(got.Models) != 1 || len(got.Models[0].Available) != 12 {
		t.Fatalf("matrix = %+v, want gpt-5 available on all 12 accounts", got.Models)
	}
	if peak.Load() > matrixConcurrency {
		t.Fatalf("peak concurrent requests = %d, want <= %d", peak.Load(), matrixConcurrency)
	}
	if peak.Load() < 2 {
		t.Fatalf("peak concurrent requests = %d, requests ran serially", peak.Load())
	}
}

// The multiplier arrives as display text, not a number, and the console
// catalogue writes it as "x0.29 credits" while older shapes use "1x" or "2 倍".
// The second result separates "reported as zero" from "not reported".
func TestMultiplierFromCredits(t *testing.T) {
	for in, want := range map[string]struct {
		value float64
		known bool
	}{
		// the shape the console catalogue actually serves (see the models page)
		"x0.29 credits":   {0.29, true},
		"x0.29":           {0.29, true},
		" x0.03 credits ": {0.03, true},
		"x1.00":           {1, true},
		"x0.00":           {0, true},
		// older shapes that must keep working
		"1x":    {1, true},
		"0.5X":  {0.5, true},
		"2 倍":   {2, true},
		"2":     {2, true},
		"1.25x": {1.25, true},
		// nothing to parse stays unknown instead of becoming a guessed rate
		"":     {0, false},
		"free": {0, false},
		"-1":   {0, false},
		"x":    {0, false},
		"NaN":  {0, false},
	} {
		got, known := multiplierFromCredits(in)
		if got != want.value || known != want.known {
			t.Fatalf("multiplierFromCredits(%q) = (%v, %v), want (%v, %v)",
				in, got, known, want.value, want.known)
		}
	}
}

// Vendor is a best-effort label from the catalogue id; unknown stays empty.
func TestVendorForModel(t *testing.T) {
	for in, want := range map[string]string{
		"claude-sonnet-4":   "anthropic",
		"gpt-5":             "openai",
		"deepseek-v4-flash": "deepseek",
		"GLM-5":             "zhipu",
		"homegrown-model":   "",
	} {
		if got := vendorForModel(in); got != want {
			t.Fatalf("vendorForModel(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestModelMatrixCarriesCatalogueMetadata checks the per-model metadata the
// model page renders. A shared model is listed with the first non-zero context
// window, max output, thinking tiers and multiplier any account reports; a
// later sparse catalogue must not blank a value an earlier one supplied.
func TestModelMatrixCarriesCatalogueMetadata(t *testing.T) {
	srv := newCatalogueServer(t, map[string]string{
		"token-a": `{"code":0,"data":{"models":[
			{"id":"claude-sonnet-4","maxInputTokens":200000,"maxOutputTokens":64000,"credits":"2x",
			 "reasoning":{"defaultEffort":"high","supportedEfforts":["low","medium","high"]}},
			{"id":"gpt-5","maxInputTokens":128000,"maxOutputTokens":16384,"credits":"1x"},
			{"id":"glm-5.3-flash","maxOutputTokens":32768,"credits":"x0.08 credits"},
			{"id":"hy4flash-free","maxOutputTokens":32768,"credits":"x0.00"},
			{"id":"auto","maxOutputTokens":32000}
		],"agents":[{"name":"cli","models":["claude-sonnet-4","gpt-5","glm-5.3-flash","hy4flash-free","auto"]}]}}`,
		"token-b": `{"code":0,"data":{"models":[
			{"id":"claude-sonnet-4","maxOutputTokens":4096},
			{"id":"gpt-5","maxOutputTokens":32000,"credits":"3x",
			 "reasoning":{"supportedEfforts":["high"]}}
		],"agents":[{"name":"cli","models":["claude-sonnet-4","gpt-5"]}]}}`,
	})
	got, err := matrixClient(srv).ModelMatrix(context.Background(), []AccountRef{
		matrixAccount("acct-a", "token-a"),
		matrixAccount("acct-b", "token-b"),
	})
	if err != nil {
		t.Fatalf("ModelMatrix: %v", err)
	}
	if len(got.Models) != 5 {
		t.Fatalf("got %d models, want 5: %+v", len(got.Models), got.Models)
	}
	byID := make(map[string]ModelUsage, len(got.Models))
	for _, m := range got.Models {
		byID[m.Model] = m
	}

	claude, ok := byID["claude-sonnet-4"]
	if !ok {
		t.Fatalf("claude-sonnet-4 missing from %+v", got.Models)
	}
	if claude.ContextWindow != 200000 || claude.MaxOutput != 64000 {
		t.Fatalf("claude metadata = context %d / max %d, want 200000 / 64000",
			claude.ContextWindow, claude.MaxOutput)
	}
	if want := []string{"low", "medium", "high"}; !reflect.DeepEqual(claude.Efforts, want) {
		t.Fatalf("claude efforts = %v, want %v", claude.Efforts, want)
	}
	if claude.Multiplier != 2 {
		t.Fatalf("claude multiplier = %v, want 2", claude.Multiplier)
	}

	gpt, ok := byID["gpt-5"]
	if !ok {
		t.Fatalf("gpt-5 missing from %+v", got.Models)
	}
	// The second catalogue reports max output 32000 and effort "high"; only the
	// missing efforts may be filled from it, never the already-known max output.
	if gpt.ContextWindow != 128000 || gpt.MaxOutput != 16384 {
		t.Fatalf("gpt metadata = context %d / max %d, want 128000 / 16384",
			gpt.ContextWindow, gpt.MaxOutput)
	}
	if want := []string{"high"}; !reflect.DeepEqual(gpt.Efforts, want) {
		t.Fatalf("gpt efforts = %v, want %v", gpt.Efforts, want)
	}
	if gpt.Multiplier != 1 {
		t.Fatalf("gpt multiplier = %v, want the first non-zero 1", gpt.Multiplier)
	}

	// The console catalogue's real shape: a leading x and an optional trailing
	// unit. "x0.08 credits" must read as 0.08, and a reported "x0.00" is a free
	// model, not a missing rate.
	flash := byID["glm-5.3-flash"]
	if flash.Multiplier != 0.08 || !flash.HasMultiplier {
		t.Fatalf("glm-5.3-flash multiplier = (%v, %v), want (0.08, true)",
			flash.Multiplier, flash.HasMultiplier)
	}
	free := byID["hy4flash-free"]
	if free.Multiplier != 0 || !free.HasMultiplier {
		t.Fatalf("hy4flash-free multiplier = (%v, %v), want (0, true)",
			free.Multiplier, free.HasMultiplier)
	}
	auto := byID["auto"]
	if auto.Multiplier != 0 || auto.HasMultiplier {
		t.Fatalf("auto multiplier = (%v, %v), want (0, false) because the catalogue reported none",
			auto.Multiplier, auto.HasMultiplier)
	}
}
