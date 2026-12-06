package upstream

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

// matrixConcurrency bounds parallel catalogue fetches. Four keeps a pool-wide
// refresh quick without turning it into a burst the upstream rate limiter reads
// as scraping.
const matrixConcurrency = 4

// AccountRef is one account the matrix queries. It is the credential type the
// rest of the package already uses, so callers pass the accounts they hold and
// do not build a second representation. Realm routing comes from a.Realm().
type AccountRef = *auth.Account

// ModelUsage describes one model across the account pool.
type ModelUsage struct {
	Model  string `json:"model"`
	Vendor string `json:"vendor,omitempty"`
	// ContextWindow and MaxOutput mirror ModelInfo's MaxInputTokens and
	// MaxTokens. They are filled from the first catalogue entry that reports a
	// non-zero value, so a sparse second catalogue cannot blank what the first
	// one knows.
	ContextWindow int64 `json:"contextWindow,omitempty"`
	MaxOutput     int64 `json:"maxOutput,omitempty"`
	// Efforts lists the thinking levels the model accepts, first non-empty
	// catalogue entry wins. Empty means the catalogue did not say.
	Efforts []string `json:"efforts,omitempty"`
	// Multiplier is the billing rate the catalogue reported, and HasMultiplier
	// says whether it reported one at all. The number alone cannot carry that:
	// "x0.00" is a real free model, while a missing "credits" field is unknown,
	// and the model page draws an em dash only for the second case.
	Multiplier    float64  `json:"multiplier,omitempty"`
	HasMultiplier bool     `json:"hasMultiplier,omitempty"`
	Available     []string `json:"available"` // account uids, sorted
	Missing       []string `json:"missing"`   // account uids, sorted
}

// ModelMatrixResult is the matrix plus the per-account problems met while
// building it. A slice return would have no room for the warnings the caller
// needs to explain partial coverage, hence the wrapper.
type ModelMatrixResult struct {
	Models   []ModelUsage `json:"models"`
	Warnings []string     `json:"warnings,omitempty"`
}

// ModelMatrix fetches every account's catalogue in parallel and merges the
// results into "model -> accounts that can serve it".
//
// A single account failing is not a matrix failure: the account is listed in
// Missing for every model and its error is reported in Warnings. Only a
// cancelled context aborts the call. Models are sorted by available count
// (descending) and then by name, so the same pool always renders the same way.
func (c *Client) ModelMatrix(ctx context.Context, accounts []AccountRef) (*ModelMatrixResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	refs, warnings := dedupeAccounts(accounts)
	out := &ModelMatrixResult{Models: make([]ModelUsage, 0, 16), Warnings: warnings}
	if len(refs) == 0 {
		sort.Strings(out.Warnings)
		return out, nil
	}

	type catalogue struct {
		uid    string
		models []ModelInfo
		err    error
	}
	results := make([]catalogue, len(refs))
	jobs := make(chan int)
	workers := min(len(refs), matrixConcurrency)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range jobs {
				models, err := c.enterpriseModelsCtx(ctx, refs[i])
				if err != nil || len(models) == 0 {
					if v3Models, v3Err := c.fetchV3ModelsCtx(ctx, refs[i]); v3Err == nil && len(v3Models) > 0 {
						models, err = v3Models, nil
					}
				}
				results[i] = catalogue{uid: refs[i].UID, models: models, err: err}
			}
		}()
	}
	for i := range refs {
		select {
		case jobs <- i:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return nil, ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Merge in input order, not completion order: which account answered first
	// must not decide the multiplier picked for a shared model.
	byModel := make(map[string]*ModelUsage, 16)
	available := make(map[string]map[string]bool, 16)
	for _, got := range results {
		if got.err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("account %s failed: %v", got.uid, got.err))
			continue
		}
		for _, m := range got.models {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				continue
			}
			usage, ok := byModel[id]
			if !ok {
				usage = &ModelUsage{
					Model:     id,
					Vendor:    vendorForModel(id),
					Available: []string{},
					Missing:   []string{},
				}
				byModel[id] = usage
				available[id] = map[string]bool{}
			}
			// First reported rate wins, but a reported zero can still be
			// replaced by a later non-zero: a catalogue entry with "x0.00" for
			// a model another account prices is a placeholder, not a free
			// model. A rate nobody reported leaves HasMultiplier false, which
			// is what the page renders as "—".
			if rate, reported := multiplierFromCredits(m.Credits); reported &&
				(!usage.HasMultiplier || (usage.Multiplier == 0 && rate > 0)) {
				usage.Multiplier, usage.HasMultiplier = rate, true
			}
			// Same rule for the metadata only some catalogues carry: a later
			// account cannot blank a value an earlier one supplied, and a model
			// present in several catalogues converges on one row.
			if usage.ContextWindow == 0 {
				usage.ContextWindow = m.ContextWindow
			}
			if usage.MaxOutput == 0 {
				usage.MaxOutput = m.MaxTokens
			}
			if len(usage.Efforts) == 0 && len(m.Efforts) > 0 {
				usage.Efforts = append([]string(nil), m.Efforts...)
			}
			available[id][got.uid] = true
		}
	}

	uids := make([]string, 0, len(refs))
	for _, a := range refs {
		uids = append(uids, a.UID)
	}
	for id, usage := range byModel {
		for uid := range available[id] {
			usage.Available = append(usage.Available, uid)
		}
		sort.Strings(usage.Available)
		// Missing is every account that cannot serve the model: failed fetches
		// and successful fetches whose catalogue omits it alike.
		for _, uid := range uids {
			if !available[id][uid] {
				usage.Missing = append(usage.Missing, uid)
			}
		}
		sort.Strings(usage.Missing)
		out.Models = append(out.Models, *usage)
	}
	sort.Slice(out.Models, func(i, j int) bool {
		if n, m := len(out.Models[i].Available), len(out.Models[j].Available); n != m {
			return n > m
		}
		return out.Models[i].Model < out.Models[j].Model
	})
	sort.Strings(out.Warnings)
	return out, nil
}

// dedupeAccounts drops entries that cannot appear in a matrix: nil credentials,
// missing uids and repeated uids would otherwise duplicate columns or produce
// empty available/missing entries. Rejections are reported, not silent.
func dedupeAccounts(accounts []AccountRef) ([]AccountRef, []string) {
	refs := make([]AccountRef, 0, len(accounts))
	warnings := make([]string, 0)
	seen := make(map[string]bool, len(accounts))
	for _, a := range accounts {
		if a == nil {
			warnings = append(warnings, "account <nil> skipped: no credential")
			continue
		}
		if strings.TrimSpace(a.UID) == "" {
			warnings = append(warnings, "account without uid skipped: no credential uid")
			continue
		}
		if seen[a.UID] {
			warnings = append(warnings, fmt.Sprintf("account %s skipped: duplicate uid", a.UID))
			continue
		}
		seen[a.UID] = true
		refs = append(refs, a)
	}
	return refs, warnings
}

// multiplierFromCredits turns the catalogue's billing rate into a number.
//
// The field is display text, not a number, and the console catalogue writes it
// three ways in one response: "x0.29 credits", "x0.08" and "x0.00" — the x is
// a prefix (a multiplication sign), and some entries append the unit "credits".
// The older shape ("1x", "0.5X", "2 倍") still occurs, so a trailing x/倍 is
// stripped too. Whatever remains must parse as a non-negative number; the
// second result says whether the catalogue reported a rate at all, which is
// what separates a real "×0" (free model) from "—" (nothing reported).
// Guessing a rate is never an option here.
func multiplierFromCredits(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s, "x"), "X"))
	for _, suffix := range [...]string{"credits", "credit", "x", "X", "倍"} {
		s = strings.TrimSpace(strings.TrimSuffix(s, suffix))
	}
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// modelVendors labels model ids with the vendor that publishes them. The
// catalogue carries no vendor field, so this is a best-effort prefix table; an
// id that matches nothing keeps an empty vendor rather than a guess.
var modelVendors = []struct {
	prefix string
	vendor string
}{
	{"claude", "anthropic"},
	{"gpt", "openai"},
	{"gemini", "google"},
	{"deepseek", "deepseek"},
	{"glm", "zhipu"},
	{"kimi", "moonshot"},
	{"moonshot", "moonshot"},
	{"qwen", "alibaba"},
	{"hunyuan", "tencent"},
	{"ernie", "baidu"},
	{"doubao", "bytedance"},
	{"mistral", "mistral"},
	{"llama", "meta"},
	{"grok", "xai"},
}

// vendorForModel returns the vendor for a model id, empty when unknown.
func vendorForModel(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, v := range modelVendors {
		if strings.HasPrefix(id, v.prefix) {
			return v.vendor
		}
	}
	return ""
}
