package webui

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
)

// usageFixture builds a credits page with recorded per-model usage: one model
// billed on both accounts, one model billed on a single account, and one
// request whose response carried no credit figure.
func usageFixture(t *testing.T) (*Server, *store.Store, time.Time) {
	t.Helper()
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	writeAccountFile(t, dir, "acc-2", "work-2", auth.RealmCN)
	p := syncPool(t, dir)

	now := time.Now()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	observations := []store.UsageObservation{
		{At: now.Add(-2 * time.Hour), Model: "deepseek-v4.1-flash", Account: "acc-1",
			PromptTokens: 100, CompletionTokens: 40, CacheHitTokens: 4, CacheMissTokens: 6,
			Credit: 0.20, HasCredit: true},
		{At: now.Add(-90 * time.Minute), Model: "deepseek-v4.1-flash", Account: "acc-2",
			PromptTokens: 200, CompletionTokens: 60, Credit: 0.22, HasCredit: true},
		{At: now.Add(-time.Hour), Model: "glm-5.4", Account: "acc-1",
			PromptTokens: 10, CompletionTokens: 5, Credit: 0.05, HasCredit: true},
		// Usage without a credit field: counted, charge unobserved.
		{At: now.Add(-30 * time.Minute), Model: "glm-5.4", Account: "acc-1",
			PromptTokens: 7, CompletionTokens: 3},
	}
	for _, obs := range observations {
		if err := st.RecordUsage(obs); err != nil {
			t.Fatalf("record usage: %v", err)
		}
	}

	s := newPageServer(t, p, Options{
		AuthDir: dir,
		Store:   st,
		Now:     func() time.Time { return now },
	})
	return s, st, now
}

// TestCreditsPageRendersUsageByModel pins the table's wording and numbers: the
// card must say where the numbers come from, rank by credit, and format the
// charge with the upstream's two decimals.
func TestCreditsPageRendersUsageByModel(t *testing.T) {
	s, _, _ := usageFixture(t)
	cookie := login(t, s)

	body := get(t, s, "/ui/credits", cookie).Body.String()
	for _, want := range []string{
		`id="credits-usage"`,
		"按模型",
		"来自上游响应 usage.credit",
		"deepseek-v4.1-flash",
		"glm-5.4",
		"0.42", // both accounts, one decimal each
		"0.05",
		"今日",
		"近 7 天",
		"近 30 天",
		"40%", // 4 hit / 10 cached tokens on the first row
		"未观测", // the column that keeps a missing charge visible
		"40",  // glm-5.4 prompt tokens 10+7 with grouping
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("credits page missing %q", want)
		}
	}
	// The ledger disclaimer and the usage wording must not collapse into one
	// number: the ledger is sampled, the usage table is declared.
	if !strings.Contains(body, "按余额采样推算，非上游账单") {
		t.Fatal("ledger disclaimer disappeared")
	}
}

// TestCreditsUsageMissingCreditStaysVisible: a request without a credit field is
// counted as unobserved and never silently added as a free charge.
func TestCreditsUsageMissingCreditStaysVisible(t *testing.T) {
	s, _, _ := usageFixture(t)
	cookie := login(t, s)

	body := get(t, s, "/ui/credits", cookie).Body.String()
	if !strings.Contains(body, "次未带 credit，不计入积分") {
		t.Fatalf("page does not explain the unobserved charge: %s", excerpt(body, "未观测"))
	}
	// glm-5.4 has 2 requests, 1 of them unobserved.
	if !strings.Contains(body, "其中 <b class=\"num\">1</b> 次未带 credit") {
		t.Fatalf("unobserved request count missing: %s", excerpt(body, "未带 credit"))
	}
}

// TestCreditsUsageModelDrilldownPatchesBothCards: selecting a model is a page
// state change, so the usage card and the ledger are patched without reloading
// the shell, and the breakdown lists the accounts of that model.
func TestCreditsUsageModelDrilldownPatchesBothCards(t *testing.T) {
	s, _, _ := usageFixture(t)
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/credits?model=deepseek-v4.1-flash")
	events := assertSSEResponse(t, rec)
	for _, selector := range []string{"#credits-usage", "#credits-ledger"} {
		if _, ok := findPatch(events, selector); !ok {
			t.Fatalf("model selection did not patch %s", selector)
		}
	}
	frag := patchFor(t, events, "#credits-usage").fields["fragments"]
	for _, want := range []string{
		"模型 · deepseek-v4.1-flash",
		"按账号",
		"猫猫头",
		"work-2",
		"清除模型筛选",
		// The other models stay listed so another one can be opened directly.
		"glm-5.4",
		"chevron-down",
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("drilldown fragment missing %q: %s", want, frag)
		}
	}
	if strings.Contains(frag, "<!doctype") {
		t.Fatal("drilldown returned a whole document")
	}
}

// TestCreditsUsageWindowSelection checks the range control is wired to the page
// state and that an unknown value falls back instead of erroring.
func TestCreditsUsageWindowSelection(t *testing.T) {
	s, _, _ := usageFixture(t)
	cookie := login(t, s)

	frag := patchFor(t, assertSSEResponse(t, getDatastar(t, s, cookie, "/ui/credits?window=today")),
		"#credits-usage").fields["fragments"]
	if !strings.Contains(frag, "/ui/credits?window=7d") {
		t.Fatalf("window control lost its sibling links: %s", frag)
	}

	body := get(t, s, "/ui/credits?window=nonsense", cookie).Body.String()
	if !strings.Contains(body, "按模型") {
		t.Fatalf("unknown window broke the page: %s", excerpt(body, "按模型"))
	}
}

// TestCreditsUsageFollowsAccountFilter: with one account selected the model
// table only counts that account, and the redundant breakdown disappears.
func TestCreditsUsageFollowsAccountFilter(t *testing.T) {
	s, _, _ := usageFixture(t)
	cookie := login(t, s)

	frag := patchFor(t, assertSSEResponse(t, getDatastar(t, s, cookie, "/ui/credits?account=acc-2")),
		"#credits-usage").fields["fragments"]
	if !strings.Contains(frag, "deepseek-v4.1-flash") {
		t.Fatalf("filtered usage lost the model with requests: %s", frag)
	}
	if strings.Contains(frag, "glm-5.4") {
		t.Fatalf("filtered usage leaked a model acc-2 never called: %s", frag)
	}
	if strings.Contains(frag, "· 按账号") {
		t.Fatal("per-account breakdown rendered while a single account is filtered")
	}
}

// TestCreditsUsageEmptyStates: no store and no observations each get their own
// explanation instead of an empty table.
func TestCreditsUsageEmptyStates(t *testing.T) {
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)

	noStore := newPageServer(t, p, Options{AuthDir: dir})
	cookie := login(t, noStore)
	body := get(t, noStore, "/ui/credits", cookie).Body.String()
	if !strings.Contains(body, "用量统计未启用") {
		t.Fatalf("missing no-store empty state: %s", excerpt(body, "按模型"))
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	empty := newPageServer(t, p, Options{AuthDir: dir, Store: st})
	cookie = login(t, empty)
	body = get(t, empty, "/ui/credits", cookie).Body.String()
	if !strings.Contains(body, "这段时间还没有用量观测") {
		t.Fatalf("missing no-usage empty state: %s", excerpt(body, "按模型"))
	}
}

// TestFormatCredit pins the charge format: two decimals, grouped thousands, and
// a sign that survives the rounding.
func TestFormatCredit(t *testing.T) {
	cases := map[float64]string{
		0:      "0.00",
		0.02:   "0.02",
		0.999:  "1.00",
		12.345: "12.35",
		1234.5: "1,234.50",
		-3.2:   "-3.20",
		100000: "100,000.00",
		0.004:  "0.00",
		2.005:  "2.01",
	}
	for in, want := range cases {
		if got := formatCredit(in); got != want {
			t.Errorf("formatCredit(%v) = %q, want %q", in, got, want)
		}
	}
}

// TestFormatCacheRate: no cache counters is an absent observation, not a 0% hit
// rate that reads like a cache miss on every token.
func TestFormatCacheRate(t *testing.T) {
	cases := []struct {
		hit, miss int64
		want      string
	}{
		{0, 0, "—"},
		{4, 6, "40%"},
		{10, 0, "100%"},
		{0, 10, "0%"},
		{1, 2, "33%"},
	}
	for _, tc := range cases {
		if got := formatCacheRate(tc.hit, tc.miss); got != tc.want {
			t.Errorf("formatCacheRate(%d,%d) = %q, want %q", tc.hit, tc.miss, got, tc.want)
		}
	}
}

// TestCreditsUsageWindowSince pins the range arithmetic: "today" is one local
// midnight, 7 days covers today plus the six before it.
func TestCreditsUsageWindowSince(t *testing.T) {
	now := time.Date(2026, 12, 4, 18, 30, 0, 0, time.Local)
	cases := map[string]time.Time{
		"today": time.Date(2026, 12, 4, 0, 0, 0, 0, time.Local),
		"7d":    time.Date(2026, 11, 28, 0, 0, 0, 0, time.Local),
		"30d":   time.Date(2026, 11, 5, 0, 0, 0, 0, time.Local),
	}
	for key, want := range cases {
		spec, ok := usageWindowByKey(key)
		if !ok {
			t.Fatalf("window %q is not registered", key)
		}
		if got := spec.since(now); !got.Equal(want) {
			t.Errorf("window %q since = %v, want %v", key, got, want)
		}
	}
	if _, ok := usageWindowByKey("nope"); ok {
		t.Fatal("unknown window resolved")
	}
}

// TestCreditsUsagePageIsShareable: the URL keeps the window and model, so the
// state survives a refresh and an account switch keeps the view.
func TestCreditsUsagePageIsShareable(t *testing.T) {
	s, _, _ := usageFixture(t)
	cookie := login(t, s)

	body := get(t, s, "/ui/credits?window=30d&model=glm-5.4", cookie).Body.String()
	// url.Values sorts query keys, so the rendered state reads model first.
	if !strings.Contains(body, "model=glm-5.4&amp;window=30d") {
		t.Fatalf("window/model state is not in the rendered links: %s", excerpt(body, "credits-usage"))
	}
	if !strings.Contains(body, "模型 · glm-5.4") {
		t.Fatal("model selection not rendered on a full page load")
	}
	// The account selector keeps the window and model when it fires.
	if !strings.Contains(body, "model=glm-5.4&amp;window=30d&amp;account=") {
		t.Fatalf("account selector drops the window/model state: %s", excerpt(body, "name=\"account\""))
	}
}

// TestCreditsUsageCreditsOnlyCountsObserved makes sure the model ranking uses
// the observed charge: a model whose only request lacked credit still shows up,
// ranked below a billed one, rather than disappearing.
func TestCreditsUsageCreditsOnlyCountsObserved(t *testing.T) {
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	now := time.Now()
	if err := st.RecordUsage(store.UsageObservation{
		At: now.Add(-time.Hour), Model: "free-model", Account: "acc-1",
		PromptTokens: 5, CompletionTokens: 1,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := st.RecordUsage(store.UsageObservation{
		At: now.Add(-time.Hour), Model: "paid-model", Account: "acc-1",
		PromptTokens: 5, CompletionTokens: 1, Credit: 0.01, HasCredit: true,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	s := newPageServer(t, p, Options{AuthDir: dir, Store: st, Now: func() time.Time { return now }})
	cookie := login(t, s)
	body := get(t, s, "/ui/credits", cookie).Body.String()
	paid := strings.Index(body, "paid-model")
	free := strings.Index(body, "free-model")
	if paid < 0 || free < 0 {
		t.Fatal("a model row disappeared")
	}
	if paid > free {
		t.Fatal("rows are not ranked by credit spent: the unobserved model came first")
	}
	if !strings.Contains(body, "其中 <b class=\"num\">1</b> 次未带 credit") {
		t.Fatal("unobserved charge is not counted in the footer")
	}
	if rec := get(t, s, "/ui/credits", cookie); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

// TestCreditsUsageCardSitsAboveTheLedger pins the page order: the measured table
// (upstream-declared usage) comes above the sampled ledger, and both stay below
// the KPI strip.
func TestCreditsUsageCardSitsAboveTheLedger(t *testing.T) {
	s, _, _ := usageFixture(t)
	cookie := login(t, s)
	body := get(t, s, "/ui/credits", cookie).Body.String()

	kpi := strings.Index(body, `class="kpi-grid`)
	usage := strings.Index(body, `id="credits-usage"`)
	ledger := strings.Index(body, `id="credits-ledger"`)
	if kpi < 0 || usage < 0 || ledger < 0 {
		t.Fatalf("missing block: kpi=%d usage=%d ledger=%d", kpi, usage, ledger)
	}
	if !(kpi < usage && usage < ledger) {
		t.Fatalf("order is kpi=%d usage=%d ledger=%d, want kpi < usage < ledger", kpi, usage, ledger)
	}
}
