package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// usageAt is a fixed local timestamp so bucketing by day is deterministic.
var usageAt = time.Date(2026, 12, 4, 10, 0, 0, 0, time.Local)

func record(t *testing.T, s *Store, obs UsageObservation) {
	t.Helper()
	if err := s.RecordUsage(obs); err != nil {
		t.Fatalf("record usage: %v", err)
	}
}

// loadUsageFile reads the buckets actually written to disk.
func loadUsageFile(t *testing.T, dir string) []UsageBucket {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, usageFile))
	if err != nil {
		t.Fatalf("read %s: %v", usageFile, err)
	}
	var buckets []UsageBucket
	if err := json.Unmarshal(raw, &buckets); err != nil {
		t.Fatalf("decode %s: %v", usageFile, err)
	}
	return buckets
}

// TestRecordUsageAggregatesAndKeepsMissingCreditApart pins the accounting
// discipline: an explicit credit:0 is a free request and counts as observed,
// a response without the field is an unobserved charge and never becomes zero.
func TestRecordUsageAggregatesAndKeepsMissingCreditApart(t *testing.T) {
	s, dir := openStore(t)
	s.now = func() time.Time { return usageAt }

	base := UsageObservation{
		At: usageAt, Model: "deepseek-v4.1-flash", Account: "acc-1",
		PromptTokens: 10, CompletionTokens: 5,
		CacheHitTokens: 4, CacheMissTokens: 6,
	}
	paid := base
	paid.Credit, paid.HasCredit = 0.02, true
	record(t, s, paid)
	record(t, s, paid)

	free := base
	free.Credit, free.HasCredit = 0, true
	record(t, s, free)

	unobserved := base
	record(t, s, unobserved)

	rows, err := s.UsageRows(UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 bucket: %#v", len(rows), rows)
	}
	got := rows[0]
	if got.Model != "deepseek-v4.1-flash" {
		t.Fatalf("row model = %q", got.Model)
	}
	// A model-only query aggregates away the account on purpose: the page's
	// first table is one row per model.
	if got.Account != "" {
		t.Fatalf("model-only row kept an account: %q", got.Account)
	}
	if got.Requests != 4 {
		t.Errorf("requests = %d, want 4", got.Requests)
	}
	if got.CreditSeen != 3 {
		t.Errorf("credit seen = %d, want 3 (explicit zero counts, missing field does not)", got.CreditSeen)
	}
	if diff := got.Credit - 0.04; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("credit = %v, want 0.04", got.Credit)
	}
	for name, tc := range map[string][2]int64{
		"prompt":     {got.PromptTokens, 40},
		"completion": {got.CompletionTokens, 20},
		"cache hit":  {got.CacheHitTokens, 16},
		"cache miss": {got.CacheMissTokens, 24},
	} {
		if tc[0] != tc[1] {
			t.Errorf("%s tokens = %d, want %d", name, tc[0], tc[1])
		}
	}

	if err := s.FlushUsage(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	buckets := loadUsageFile(t, dir)
	if len(buckets) != 1 || buckets[0].Requests != 4 || buckets[0].CreditSeen != 3 {
		t.Fatalf("file buckets = %#v", buckets)
	}
}

// TestRecordUsageDebouncesFileWrites keeps the chat hot path off the disk: the
// in-memory state is authoritative for readers, the file catches up.
func TestRecordUsageDebouncesFileWrites(t *testing.T) {
	s, dir := openStore(t)
	now := usageAt
	s.now = func() time.Time { return now }

	obs := UsageObservation{At: usageAt, Model: "m", Account: "acc-1", HasCredit: true, Credit: 0.01}
	record(t, s, obs)
	if got := loadUsageFile(t, dir); len(got) != 1 || got[0].Requests != 1 {
		t.Fatalf("first record did not write: %#v", got)
	}

	now = now.Add(5 * time.Second)
	record(t, s, obs)
	if got := loadUsageFile(t, dir); got[0].Requests != 1 {
		t.Fatalf("second record rewrote the file inside the debounce window: %#v", got)
	}
	rows, err := s.UsageRows(UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if rows[0].Requests != 2 {
		t.Fatalf("memory requests = %d, want 2 (UI reads memory, not the file)", rows[0].Requests)
	}

	now = now.Add(usageFlushInterval + time.Second)
	record(t, s, obs)
	if got := loadUsageFile(t, dir); got[0].Requests != 3 {
		t.Fatalf("record after the interval did not write: %#v", got)
	}
}

// TestFlushUsageWritesPendingState covers the shutdown path: the last interval
// is persisted by an explicit flush, and a clean store flushes as a no-op.
func TestFlushUsageWritesPendingState(t *testing.T) {
	s, dir := openStore(t)
	now := usageAt
	s.now = func() time.Time { return now }
	obs := UsageObservation{At: usageAt, Model: "m", Account: "acc-1"}
	record(t, s, obs)

	now = now.Add(time.Second)
	record(t, s, obs)
	if got := loadUsageFile(t, dir); got[0].Requests != 1 {
		t.Fatalf("debounce did not hold: %#v", got)
	}
	if err := s.FlushUsage(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	got := loadUsageFile(t, dir)
	if len(got) != 1 || got[0].Requests != 2 {
		t.Fatalf("flushed buckets = %#v", got)
	}
	if err := s.FlushUsage(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
}

// TestUsageRetentionDropsOldDays keeps 30 local days: the oldest advertised
// window must stay complete, and nothing older piles up.
func TestUsageRetentionDropsOldDays(t *testing.T) {
	s, _ := openStore(t)
	now := usageAt
	s.now = func() time.Time { return now }

	expired := UsageObservation{At: now.AddDate(0, 0, -usageRetentionDays+1), Model: "old", Account: "acc-1"}
	record(t, s, expired)
	rows, err := s.UsageRows(UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("day %d days back was dropped: %#v", usageRetentionDays-1, rows)
	}

	older := UsageObservation{At: now.AddDate(0, 0, -usageRetentionDays), Model: "older", Account: "acc-1"}
	record(t, s, older)
	rows, err = s.UsageRows(UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	for _, row := range rows {
		if row.Model == "older" {
			t.Fatalf("bucket beyond the retention window survived: %#v", rows)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %#v, want only the retained day", rows)
	}
}

// TestUsageRowsGroupsFiltersAndSorts covers the three shapes the page asks for:
// per model, per model×account, and filtered by account or model.
func TestUsageRowsGroupsFiltersAndSorts(t *testing.T) {
	s, _ := openStore(t)
	s.now = func() time.Time { return usageAt }

	obs := func(model, account string, credit float64) UsageObservation {
		return UsageObservation{
			At: usageAt, Model: model, Account: account,
			PromptTokens: 1, HasCredit: true, Credit: credit,
		}
	}
	record(t, s, obs("m1", "acc-1", 0.10))
	record(t, s, obs("m1", "acc-2", 0.20))
	record(t, s, obs("m2", "acc-1", 0.30))

	byModel, err := s.UsageRows(UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(byModel) != 2 {
		t.Fatalf("model rows = %#v", byModel)
	}
	if byModel[0].Model != "m1" || byModel[0].Requests != 2 || byModel[1].Model != "m2" {
		t.Fatalf("model rows = %#v", byModel)
	}
	if diff := byModel[0].Credit - 0.30; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("m1 credit = %v, want 0.30", byModel[0].Credit)
	}

	byAccount, err := s.UsageRows(UsageQuery{ByAccount: true})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(byAccount) != 3 {
		t.Fatalf("account rows = %#v", byAccount)
	}
	if byAccount[0].Model != "m1" || byAccount[0].Account != "acc-1" {
		t.Fatalf("account rows are not ordered by model then account: %#v", byAccount)
	}

	one, err := s.UsageRows(UsageQuery{Account: "acc-1"})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(one) != 2 || one[0].Model != "m1" || one[1].Model != "m2" {
		t.Fatalf("account filter = %#v", one)
	}

	m1, err := s.UsageRows(UsageQuery{Model: "m1", ByAccount: true})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(m1) != 2 || m1[0].Account != "acc-1" || m1[1].Account != "acc-2" {
		t.Fatalf("model filter = %#v", m1)
	}

	none, err := s.UsageRows(UsageQuery{Since: usageAt.AddDate(0, 0, 1)})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("since tomorrow = %#v, want empty", none)
	}
}

// TestUsageSurvivesReopen proves the buckets are read back on start, which is
// what makes the 7-day and 30-day windows real rather than process-lifetime.
func TestUsageSurvivesReopen(t *testing.T) {
	s, dir := openStore(t)
	s.now = func() time.Time { return usageAt }
	record(t, s, UsageObservation{
		At: usageAt, Model: "m", Account: "acc-1",
		PromptTokens: 7, CompletionTokens: 3, HasCredit: true, Credit: 0.05,
	})
	if err := s.FlushUsage(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	rows, err := again.UsageRows(UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows after reopen = %#v", rows)
	}
	got := rows[0]
	if got.Requests != 1 || got.PromptTokens != 7 || got.CompletionTokens != 3 || got.CreditSeen != 1 {
		t.Fatalf("row after reopen = %#v", got)
	}
	if diff := got.Credit - 0.05; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("credit after reopen = %v", got.Credit)
	}
}

// TestRecordUsageCreditHasNoFloatTail pins the file's readability: binary
// addition must not leave 0.30000000000000004 in usage.json. The upstream
// reports hundredths, six decimals is already more than it can mean.
func TestRecordUsageCreditHasNoFloatTail(t *testing.T) {
	s, dir := openStore(t)
	s.now = func() time.Time { return usageAt }
	for _, credit := range []float64{0.1, 0.2} {
		record(t, s, UsageObservation{
			At: usageAt, Model: "m", Account: "acc-1",
			Credit: credit, HasCredit: true,
		})
	}
	rows, err := s.UsageRows(UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if rows[0].Credit != 0.3 {
		t.Fatalf("row credit = %v, want exactly 0.3", rows[0].Credit)
	}
	if err := s.FlushUsage(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, usageFile))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(raw), "00000000") {
		t.Fatalf("usage.json kept a float tail: %s", raw)
	}
	if !strings.Contains(string(raw), `"credit": 0.3`) {
		t.Fatalf("usage.json credit is not 0.3: %s", raw)
	}
}
