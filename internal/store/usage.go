// usage.go 记录上游逐请求用量（usage.credit 与 token），按「天 × 模型 × 账号」聚合。
//
// 与 samples.json 的分工：
//   - samples 是余额快照，差值只能说明「净变化」，分不清是哪个模型花掉的；
//   - usage 是上游在响应里声明的单次扣费，天然可以归到模型和账号上。
//
// 两类数据都不冒充对方：余额页说「按采样推算」，用量页说「来自上游 usage」。
//
// 写入策略与 samples 不同：聊天请求是热路径，每次请求都原子重写整个文件不可接受，
// 所以 RecordUsage 只更新内存并标脏，最多每 usageFlushInterval 落一次盘，
// 退出时由 FlushUsage 补写。进程被 kill -9 时最多丢一个间隔的用量。
package store

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"time"
)

const (
	usageFile = "usage.json"

	// usageRetentionDays is how many local days of buckets are kept. The UI
	// offers today, 7 days and 30 days, so 30 is the smallest window that can
	// serve every option.
	usageRetentionDays = 30
	// usageFlushInterval debounces the atomic rewrite of usage.json. Chat
	// requests arrive in bursts; one write per burst is enough.
	usageFlushInterval = 30 * time.Second
	// maxUsageBuckets bounds memory and the file. 30 days × 60 models × a few
	// accounts is far below it; only a pathological model name stream reaches
	// the cap, and then the oldest days are dropped first.
	maxUsageBuckets = 20000

	dayLayout = "2006-01-02"
)

// UsageObservation is one request's usage as declared by the upstream.
type UsageObservation struct {
	At      time.Time
	Model   string
	Account string

	PromptTokens     int64
	CompletionTokens int64
	CacheHitTokens   int64
	CacheMissTokens  int64
	CacheWriteTokens int64

	// Credit is the upstream's charge for this one request. HasCredit separates
	// "the field was absent" from an explicit zero: a missing field is an
	// unobserved charge, and counting it as free would understate a paying
	// account.
	Credit    float64
	HasCredit bool
}

// UsageBucket is the stored aggregate: one model, one account, one local day.
type UsageBucket struct {
	Day     string `json:"day"`
	Model   string `json:"model"`
	Account string `json:"account"`

	Requests         int64 `json:"requests"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	CacheHitTokens   int64 `json:"cache_hit_tokens"`
	CacheMissTokens  int64 `json:"cache_miss_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	// CreditSeen counts the requests whose response carried a credit figure.
	// Requests-CreditSeen is what the UI shows as "未观测".
	CreditSeen int64   `json:"credit_seen"`
	Credit     float64 `json:"credit"`
}

type usageKey struct {
	day     string
	model   string
	account string
}

// UsageQuery selects and groups the retained buckets.
type UsageQuery struct {
	// Since is an inclusive lower bound; only buckets on or after that day are
	// aggregated. The zero time means "everything retained".
	Since time.Time
	// Account and Model filter when non-empty.
	Account string
	Model   string
	// ByAccount groups per (model, account) instead of per model.
	ByAccount bool
}

// UsageRow is one aggregated row. Model-only queries leave Account empty.
type UsageRow struct {
	Model   string
	Account string

	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	CacheHitTokens   int64
	CacheMissTokens  int64
	CacheWriteTokens int64
	CreditSeen       int64
	Credit           float64
}

// RecordUsage folds one observation into the in-memory buckets and writes the
// file at most once per usageFlushInterval.
//
// Memory is updated even when the write is skipped: the UI reads from memory,
// so a request shows up on the credits page immediately. A failed write returns
// the error and keeps the dirty flag, so the next flush retries with the same
// state; the caller logs and carries on, because a stat write must never fail a
// chat request.
func (s *Store) RecordUsage(o UsageObservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if o.At.IsZero() {
		o.At = s.now()
	}
	day := o.At.Format(dayLayout)
	key := usageKey{day: day, model: o.Model, account: o.Account}

	b, ok := s.usage[key]
	if !ok {
		b = UsageBucket{Day: day, Model: o.Model, Account: o.Account}
	}
	b.Requests++
	b.PromptTokens += o.PromptTokens
	b.CompletionTokens += o.CompletionTokens
	b.CacheHitTokens += o.CacheHitTokens
	b.CacheMissTokens += o.CacheMissTokens
	b.CacheWriteTokens += o.CacheWriteTokens
	if o.HasCredit {
		b.CreditSeen++
		b.Credit = roundCredit(b.Credit + o.Credit)
	}
	s.usage[key] = b
	s.pruneUsageLocked()

	s.usageDirty = true
	if !s.usageWrote.IsZero() && s.now().Sub(s.usageWrote) < usageFlushInterval {
		return nil
	}
	return s.writeUsageLocked()
}

// FlushUsage writes pending buckets. It is a no-op when nothing changed since
// the last write. Shutdown calls it so the last interval is not lost.
func (s *Store) FlushUsage() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.usageDirty {
		return nil
	}
	return s.writeUsageLocked()
}

// UsageRows aggregates the buckets matching q. Rows are ordered by model and
// then account so the same state always renders in the same order; callers that
// want a ranking sort on top.
func (s *Store) UsageRows(q UsageQuery) ([]UsageRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sinceDay := ""
	if !q.Since.IsZero() {
		sinceDay = q.Since.Format(dayLayout)
	}
	type rowKey struct{ model, account string }
	rows := make(map[rowKey]*UsageRow)
	for key, b := range s.usage {
		if sinceDay != "" && key.day < sinceDay {
			continue
		}
		if q.Account != "" && key.account != q.Account {
			continue
		}
		if q.Model != "" && key.model != q.Model {
			continue
		}
		rk := rowKey{model: key.model}
		if q.ByAccount {
			rk.account = key.account
		}
		row, ok := rows[rk]
		if !ok {
			row = &UsageRow{Model: key.model, Account: rk.account}
			rows[rk] = row
		}
		row.Requests += b.Requests
		row.PromptTokens += b.PromptTokens
		row.CompletionTokens += b.CompletionTokens
		row.CacheHitTokens += b.CacheHitTokens
		row.CacheMissTokens += b.CacheMissTokens
		row.CacheWriteTokens += b.CacheWriteTokens
		row.CreditSeen += b.CreditSeen
		row.Credit = roundCredit(row.Credit + b.Credit)
	}

	out := make([]UsageRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, *row)
	}
	slices.SortFunc(out, func(a, b UsageRow) int {
		if a.Model != b.Model {
			return cmpString(a.Model, b.Model)
		}
		return cmpString(a.Account, b.Account)
	})
	return out, nil
}

func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// pruneUsageLocked drops days outside the retention window and, if the bucket
// count still exceeds the cap, the oldest days. Dropping the oldest data first
// keeps the recent window — the one the UI shows — intact.
func (s *Store) pruneUsageLocked() {
	cutoff := s.now().AddDate(0, 0, -(usageRetentionDays - 1)).Format(dayLayout)
	for key := range s.usage {
		if key.day < cutoff {
			delete(s.usage, key)
		}
	}
	if len(s.usage) <= maxUsageBuckets {
		return
	}
	days := make([]string, 0, len(s.usage))
	seen := make(map[string]bool, len(s.usage))
	for key := range s.usage {
		if !seen[key.day] {
			seen[key.day] = true
			days = append(days, key.day)
		}
	}
	slices.Sort(days)
	for _, day := range days {
		if len(s.usage) <= maxUsageBuckets {
			return
		}
		for key := range s.usage {
			if key.day == day {
				delete(s.usage, key)
			}
		}
	}
}

// writeUsageLocked atomically replaces usage.json with the current buckets.
// The dirty flag is cleared only after a successful write.
func (s *Store) writeUsageLocked() error {
	buckets := make([]UsageBucket, 0, len(s.usage))
	for _, b := range s.usage {
		// Round on the way out as well: a file written before this rounding
		// existed still carries the float tail, and the next write flattens it.
		b.Credit = roundCredit(b.Credit)
		buckets = append(buckets, b)
	}
	slices.SortFunc(buckets, func(a, b UsageBucket) int {
		if a.Day != b.Day {
			return cmpString(a.Day, b.Day)
		}
		if a.Model != b.Model {
			return cmpString(a.Model, b.Model)
		}
		return cmpString(a.Account, b.Account)
	})
	raw, err := marshal(buckets)
	if err != nil {
		return fmt.Errorf("store: encode usage: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(s.dir, usageFile), raw); err != nil {
		return fmt.Errorf("store: write usage: %w", err)
	}
	s.usageDirty = false
	s.usageWrote = s.now()
	return nil
}

// readUsage loads usage.json into the bucket map. Duplicate keys are summed
// rather than overwritten: the file is ours, and losing a day because two
// writers raced is worse than an over-count that the next rewrite flattens.
func readUsage(path string) (map[usageKey]UsageBucket, error) {
	var buckets []UsageBucket
	if err := readJSON(path, &buckets); err != nil {
		return nil, fmt.Errorf("store: read usage: %w", err)
	}
	out := make(map[usageKey]UsageBucket, len(buckets))
	for _, b := range buckets {
		if b.Day == "" {
			continue
		}
		key := usageKey{day: b.Day, model: b.Model, account: b.Account}
		if prev, ok := out[key]; ok {
			b.Requests += prev.Requests
			b.PromptTokens += prev.PromptTokens
			b.CompletionTokens += prev.CompletionTokens
			b.CacheHitTokens += prev.CacheHitTokens
			b.CacheMissTokens += prev.CacheMissTokens
			b.CacheWriteTokens += prev.CacheWriteTokens
			b.CreditSeen += prev.CreditSeen
			b.Credit += prev.Credit
		}
		out[key] = b
	}
	return out, nil
}

// roundCredit trims the float tail that binary addition leaves behind: the
// upstream reports hundredths, so six decimals is more precision than it can
// ever mean, and 0.1+0.2 must read as 0.3 in the file, not 0.30000000000000004.
func roundCredit(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}
