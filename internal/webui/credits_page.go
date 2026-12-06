package webui

import (
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
)

// checkinMatchWindow is how far a check-in run may sit from the sample gap that
// observed it. Samples are five minutes apart, so six minutes covers the gap on
// either side without spilling into the next one.
const checkinMatchWindow = 6 * time.Minute

// ledgerRowLimit caps the rendered table. The store retains a week of
// five-minute samples per account, which is far more rows than a page needs;
// the summary is computed from the full series regardless.
const ledgerRowLimit = 200

// Ledger row kinds. Labels are decided in the template so the wording lives
// with the markup.
const (
	ledgerKindCheckin = "checkin"
	ledgerKindSpend   = "spend"
	ledgerKindGrant   = "grant"
)

// creditSummary is the three KPI blocks.
type creditSummary struct {
	Total    int64
	Accounts int
	Income   int64
	Expense  int64
	Net      int64
	Checkins int
}

// ledgerEntry is one inferred movement. Delta is positive for income and
// negative for spend; Balance is the sampled balance at At, which is unknown
// for a check-in that no sample brackets.
type ledgerEntry struct {
	At         time.Time
	Account    string
	Name       string
	Kind       string
	Delta      int64
	Balance    int64
	HasBalance bool
}

// accountOption is one entry of the account filter.
type accountOption struct {
	UID string
	// Label is what the selector shows: the nickname plus a short uid suffix.
	// A full uid in the closed selector overflows the card, so only the first
	// eight characters stay visible.
	Label string
	// Title carries the full uid for hover; the short form is display-only.
	Title string
}

// fillCredits builds the credits page data. account is the raw ?account= value;
// an unknown uid is rendered as an empty state rather than an error.
func (s *Server) fillCredits(data *page, account string) {
	statuses := s.opts.Pool.Snapshot()
	data.AccountOptions = make([]accountOption, 0, len(statuses))
	data.Credit.Accounts = len(statuses)
	for _, st := range statuses {
		data.Credit.Total += st.Credits
		label := st.Nickname
		short := shortUID(st.UID)
		title := st.UID
		if label == "" {
			label = short
		} else {
			label = fmt.Sprintf("%s · %s", label, short)
			title = fmt.Sprintf("%s · %s", st.Nickname, st.UID)
		}
		data.AccountOptions = append(data.AccountOptions, accountOption{
			UID: st.UID, Label: label, Title: title,
		})
	}
	data.AccountFilter = account
	if account != "" {
		data.AccountLabel = account
		data.AccountFilterTitle = account
		if st, ok := statusByUID(statuses, account); ok && st.Nickname != "" {
			data.AccountLabel = st.Nickname
			data.AccountFilterTitle = fmt.Sprintf("%s · %s", st.Nickname, st.UID)
		} else if ok {
			data.AccountFilterTitle = st.UID
		}
	} else {
		data.AccountFilterTitle = "全部账号"
	}

	if s.opts.Store == nil {
		data.LedgerEmpty = "采样未启用"
		data.LedgerDetail = "服务端没有配置采样存储，收支流水不可用。"
		return
	}
	samples, err := s.opts.Store.Samples("", time.Time{})
	if err != nil {
		log.Printf("ERR: [ui] read samples: %v", err)
		data.LedgerEmpty = "读取采样失败"
		data.LedgerDetail = err.Error()
		return
	}
	runs, err := s.opts.Store.Runs(0)
	if err != nil {
		log.Printf("ERR: [ui] read runs: %v", err)
		data.LedgerEmpty = "读取任务记录失败"
		data.LedgerDetail = err.Error()
		return
	}
	if len(samples) == 0 {
		data.LedgerEmpty = "采样尚未开始"
		data.LedgerDetail = "采样尚未开始，服务运行后每 5 分钟记录一次。"
		return
	}

	byAccount := make(map[string][]store.Sample, len(statuses))
	for _, sample := range samples {
		byAccount[sample.Account] = append(byAccount[sample.Account], sample)
	}
	if account != "" && len(byAccount[account]) == 0 {
		data.LedgerEmpty = "该账号还没有采样"
		data.LedgerDetail = "这个账号尚未记录到余额采样；服务运行后每 5 分钟记录一次。"
		return
	}

	names := make(map[string]string, len(statuses))
	for _, st := range statuses {
		names[st.UID] = st.Nickname
	}
	entries := buildLedger(byAccount, runs, names)
	data.Credit.Checkins = countCheckins(runs, startOfDay(s.now()), account)
	s.summarizeToday(data, entries)

	visible := filterLedger(entries, account)
	if len(visible) == 0 {
		data.LedgerEmpty = "暂无可显示的流水"
		if account != "" {
			data.LedgerDetail = "这个账号的余额还没有出现过变化。"
		} else {
			data.LedgerDetail = "余额还没有出现过变化，相邻采样都是同一个值。"
		}
		return
	}
	if len(visible) > ledgerRowLimit {
		visible = visible[:ledgerRowLimit]
	}
	data.Ledger = visible
	data.LedgerTotal = len(entries)
}

// shortUID is the display suffix of an account uid. Eight characters are enough
// to tell accounts apart in the selector while staying inside the card.
func shortUID(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}

// summarizeToday fills income/expense/net from today's movements, including a
// matched check-in exactly once. The figures are inferred from sample deltas;
// the page says so and never presents them as an upstream statement.
func (s *Server) summarizeToday(data *page, entries []ledgerEntry) {
	start := startOfDay(s.now())
	end := start.Add(24 * time.Hour)
	for _, entry := range entries {
		if entry.At.Before(start) || !entry.At.Before(end) {
			continue
		}
		if entry.Delta > 0 {
			data.Credit.Income += entry.Delta
		} else {
			data.Credit.Expense -= entry.Delta
		}
	}
	data.Credit.Net = data.Credit.Income - data.Credit.Expense
}

// startOfDay returns local midnight for t.
func startOfDay(t time.Time) time.Time {
	year, month, day := t.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
}

// buildLedger turns per-account sample pairs into movements and folds the
// known check-in rewards into them. A check-in within checkinMatchWindow of a
// positive gap is the same event seen from two sources, so the row is labelled
// "签到" and counted once; a check-in no sample gap can explain keeps its own
// row with the nearest sampled balance.
func buildLedger(byAccount map[string][]store.Sample, runs []store.Run, names map[string]string) []ledgerEntry {
	var entries []ledgerEntry
	for uid, points := range byAccount {
		for i := 1; i < len(points); i++ {
			delta := points[i].Credits - points[i-1].Credits
			if delta == 0 {
				continue
			}
			kind := ledgerKindGrant
			if delta < 0 {
				kind = ledgerKindSpend
			}
			entries = append(entries, ledgerEntry{
				At:         points[i].At,
				Account:    uid,
				Name:       ledgerName(names, uid),
				Kind:       kind,
				Delta:      delta,
				Balance:    points[i].Credits,
				HasBalance: true,
			})
		}
	}

	nSamples := len(entries)
	used := make([]bool, nSamples)
	for _, run := range runs {
		if run.Task != "checkin" || run.Delta <= 0 {
			continue
		}
		best := -1
		var bestGap time.Duration
		for i := 0; i < nSamples; i++ {
			if used[i] || entries[i].Account != run.Account || entries[i].Kind != ledgerKindGrant {
				continue
			}
			gap := entries[i].At.Sub(run.At)
			if gap < 0 {
				gap = -gap
			}
			if gap > checkinMatchWindow {
				continue
			}
			if best < 0 || gap < bestGap {
				best, bestGap = i, gap
			}
		}
		if best >= 0 {
			used[best] = true
			entries[best].Kind = ledgerKindCheckin
			continue
		}
		row := ledgerEntry{
			At:      run.At,
			Account: run.Account,
			Name:    ledgerName(names, run.Account),
			Kind:    ledgerKindCheckin,
			Delta:   run.Delta,
		}
		if balance, ok := balanceAt(byAccount[run.Account], run.At); ok {
			row.Balance, row.HasBalance = balance, true
		}
		entries = append(entries, row)
	}

	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].At.Equal(entries[j].At) {
			return entries[i].At.After(entries[j].At)
		}
		if entries[i].Account != entries[j].Account {
			return entries[i].Account < entries[j].Account
		}
		return entries[i].Delta > entries[j].Delta
	})
	return entries
}

// balanceAt returns the first sampled balance at or after at, falling back to
// the latest reading before it. A check-in is usually seen by the following
// sample, so the forward reading is the better estimate.
func balanceAt(points []store.Sample, at time.Time) (int64, bool) {
	if len(points) == 0 {
		return 0, false
	}
	for _, point := range points {
		if !point.At.Before(at) {
			return point.Credits, true
		}
	}
	return points[len(points)-1].Credits, true
}

// countCheckins counts successful check-ins, optionally for one account, after
// since (zero means no lower bound).
func countCheckins(runs []store.Run, since time.Time, account string) int {
	count := 0
	for _, run := range runs {
		if run.Task != "checkin" || run.Delta <= 0 {
			continue
		}
		if account != "" && run.Account != account {
			continue
		}
		if !since.IsZero() && run.At.Before(since) {
			continue
		}
		count++
	}
	return count
}

func filterLedger(entries []ledgerEntry, account string) []ledgerEntry {
	if account == "" {
		return entries
	}
	out := make([]ledgerEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Account == account {
			out = append(out, entry)
		}
	}
	return out
}

func ledgerName(names map[string]string, uid string) string {
	if name := names[uid]; name != "" {
		return name
	}
	return uid
}

func statusByUID(statuses []pool.Status, uid string) (pool.Status, bool) {
	for _, st := range statuses {
		if st.UID == uid {
			return st, true
		}
	}
	return pool.Status{}, false
}

// patchCredits answers the account filter with the ledger fragment only, so
// switching accounts never reloads the page. The usage card is patched in the
// same response: its rows are filtered by the same account and window.
func (s *Server) patchCredits(w http.ResponseWriter, data page) {
	frag, err := fragment(CreditsLedger(data))
	if err != nil {
		log.Printf("ERR: [ui] render CreditsLedger: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	usage, err := fragment(CreditsUsage(data))
	if err != nil {
		log.Printf("ERR: [ui] render CreditsUsage: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sse := newSSE(w)
	sse.mergeFragments("#credits-ledger", "outer", frag)
	sse.mergeFragments("#credits-usage", "outer", usage)
}

// usageWindowSpec is one range the usage card can show. Days counts the current
// day, so 1 is "today" and 7 is "today plus the six before it".
type usageWindowSpec struct {
	Key   string
	Label string
	Days  int
}

var usageWindows = []usageWindowSpec{
	{Key: "today", Label: "今日", Days: 1},
	{Key: "7d", Label: "近 7 天", Days: 7},
	{Key: "30d", Label: "近 30 天", Days: 30},
}

// defaultUsageWindow is longer than a day on purpose: a per-model table for
// "today" is empty every morning, and an empty table reads as broken.
const defaultUsageWindow = "7d"

// usageWindowOption is one range button, with the URL that selects it while
// keeping the current account and model selection.
type usageWindowOption struct {
	Key    string
	Label  string
	Href   string
	Active bool
}

// usageRow is one rendered table row of the usage card. Credit is formatted
// here so the template never does float arithmetic.
type usageRow struct {
	Model            string
	Account          string
	Name             string
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	CacheRate        string
	Credit           string
	// CreditValue is the raw sum Credit was formatted from; sorting needs the
	// number, the template needs the string.
	CreditValue float64
	// Unseen counts requests whose response carried no credit figure. They are
	// shown on their own line so a missing observation never reads as free.
	Unseen int64
	Href   string
	// Selected marks the row whose per-account breakdown is open below.
	Selected bool
}

// fillUsage renders the per-model usage card from the upstream usage the
// gateway recorded. It runs in addition to fillCredits: the balance KPIs and
// the ledger are sampled, this table is declared by the upstream, and the two
// must never be mixed into one number.
func (s *Server) fillUsage(data *page, account, window, model string) {
	spec, ok := usageWindowByKey(window)
	if !ok {
		spec, _ = usageWindowByKey(defaultUsageWindow)
	}
	data.UsageWindow = spec.Key
	data.UsageModel = model
	for _, w := range usageWindows {
		data.UsageWindows = append(data.UsageWindows, usageWindowOption{
			Key:    w.Key,
			Label:  w.Label,
			Href:   creditsURL(account, w.Key, model),
			Active: w.Key == spec.Key,
		})
	}
	// The account selector appends its value to this prefix; the window and the
	// model selection stay in the URL so switching accounts keeps the view.
	base := url.Values{}
	base.Set("window", spec.Key)
	if model != "" {
		base.Set("model", model)
	}
	data.UsageAccountBase = "/ui/credits?" + base.Encode() + "&account="

	if s.opts.Store == nil {
		data.UsageEmpty = "用量统计未启用"
		data.UsageDetail = "服务端没有配置数据目录，按模型统计不可用。"
		return
	}
	rows, err := s.opts.Store.UsageRows(store.UsageQuery{
		Since:   spec.since(s.now()),
		Account: account,
	})
	if err != nil {
		log.Printf("ERR: [ui] read usage: %v", err)
		data.UsageEmpty = "读取用量失败"
		data.UsageDetail = err.Error()
		return
	}
	if len(rows) == 0 {
		data.UsageEmpty = "这段时间还没有用量观测"
		data.UsageDetail = "只有上游响应里带 usage 的请求才会被记录；这段时间没有请求、或服务刚启动时，这里是空的。"
		return
	}

	names := map[string]string{}
	for _, st := range s.opts.Pool.Snapshot() {
		names[st.UID] = st.Nickname
	}
	var creditTotal float64
	for _, r := range rows {
		data.UsageRequests += r.Requests
		data.UsageUnseen += r.Requests - r.CreditSeen
		creditTotal += r.Credit
		row := usageRowFrom(r, "", creditsURL(account, spec.Key, r.Model))
		row.Selected = model != "" && r.Model == model
		data.UsageRows = append(data.UsageRows, row)
	}
	sortUsageRows(data.UsageRows)
	data.UsageCredit = formatCredit(creditTotal)

	// The per-account breakdown is only meaningful without an account filter:
	// with one selected every row would belong to the same account.
	if model == "" || account != "" {
		return
	}
	breakdown, err := s.opts.Store.UsageRows(store.UsageQuery{
		Since:     spec.since(s.now()),
		Model:     model,
		ByAccount: true,
	})
	if err != nil {
		log.Printf("ERR: [ui] read usage breakdown: %v", err)
		return
	}
	for _, r := range breakdown {
		data.UsageAccounts = append(data.UsageAccounts, usageRowFrom(r, ledgerName(names, r.Account), ""))
	}
	sortUsageRows(data.UsageAccounts)
}

// usageWindowByKey resolves the ?window= value; an unknown value keeps the
// default so a hand-edited URL still renders.
func usageWindowByKey(key string) (usageWindowSpec, bool) {
	for _, w := range usageWindows {
		if w.Key == key {
			return w, true
		}
	}
	return usageWindowSpec{}, false
}

// since is the first local midnight the window covers.
func (w usageWindowSpec) since(now time.Time) time.Time {
	days := w.Days
	if days < 1 {
		days = 1
	}
	return startOfDay(now).AddDate(0, 0, -(days - 1))
}

// creditsURL builds the credits-page state URL. Empty fields are left out, so a
// cleared filter produces a clean /ui/credits.
func creditsURL(account, window, model string) string {
	q := url.Values{}
	if account != "" {
		q.Set("account", account)
	}
	if window != "" {
		q.Set("window", window)
	}
	if model != "" {
		q.Set("model", model)
	}
	if len(q) == 0 {
		return "/ui/credits"
	}
	return "/ui/credits?" + q.Encode()
}

// dataGet renders a Datastar GET action for href. The URL is quoted as a JS
// string, so a model name can never break out of the expression.
func dataGet(href string) string {
	return "@get(" + strconv.Quote(href) + ")"
}

// dataGetAccount renders the account selector's action: the client appends the
// chosen uid to base, which already carries the window and the model.
func dataGetAccount(base string) string {
	return "@get(" + strconv.Quote(base) + " + encodeURIComponent(evt.detail ? evt.detail.value : ''))"
}

func usageRowFrom(r store.UsageRow, name, href string) usageRow {
	return usageRow{
		Model:            r.Model,
		Account:          r.Account,
		Name:             name,
		Requests:         r.Requests,
		PromptTokens:     r.PromptTokens,
		CompletionTokens: r.CompletionTokens,
		CacheRate:        formatCacheRate(r.CacheHitTokens, r.CacheMissTokens),
		Credit:           formatCredit(r.Credit),
		CreditValue:      r.Credit,
		Unseen:           r.Requests - r.CreditSeen,
		Href:             href,
	}
}

// sortUsageRows ranks by the number a reader cares about first: credit spent,
// then request count, then name. A model with an unknown charge still shows up
// because it has requests.
func sortUsageRows(rows []usageRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.CreditValue != b.CreditValue {
			return a.CreditValue > b.CreditValue
		}
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Account < b.Account
	})
}

// formatCredit prints an upstream charge with two decimals — the upstream
// reports hundredths — and the same thousands grouping as every other number on
// the page.
func formatCredit(v float64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	cents := int64(math.Round(v * 100))
	out := formatAmount(cents/100) + "." + fmt.Sprintf("%02d", cents%100)
	if neg {
		return "-" + out
	}
	return out
}

// formatCacheRate is the share of prompt tokens served from the upstream cache.
// No cache counters at all means no observation, not a 0% hit rate.
func formatCacheRate(hit, miss int64) string {
	total := hit + miss
	if total <= 0 {
		return "—"
	}
	return strconv.FormatInt(int64(math.Round(float64(hit)/float64(total)*100)), 10) + "%"
}
