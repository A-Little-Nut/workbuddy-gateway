package webui

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// errUpstreamNotConfigured is returned when a model view is requested without
// an upstream client. fillModels normally answers with an empty state first;
// this keeps the cache helper honest for any other caller.
var errUpstreamNotConfigured = errors.New("webui: upstream client is not configured")

const (
	// modelCacheTTL is how long a matrix result is served before a refresh is
	// considered. A page view after the TTL still renders the cached matrix
	// while a single background fetch replaces it.
	modelCacheTTL = 60 * time.Second
	// modelFetchTimeout bounds one matrix build. The request context is used
	// for a cold cache, but a background refresh has no request to inherit.
	modelFetchTimeout = 30 * time.Second
)

// modelAccount is one account in the availability dialog. Reason is empty for
// an available account and one of the three explanations the UI documents for
// an unavailable one.
type modelAccount struct {
	UID    string
	Name   string
	Reason string
	Detail string
	// Class is the tag style: ok, warn, err or neutral.
	Class string
}

// modelRow is one table row. The catalogue metadata travels with the matrix
// row; a value the upstream did not report stays zero and the template renders
// an em dash instead of a guess. HasMultiplier is what separates "reported 0"
// (a free model) from "not reported" for the one field where zero is a
// legitimate value.
type modelRow struct {
	Model          string
	Vendor         string
	ContextWindow  int64
	MaxOutput      int64
	Efforts        []string
	Multiplier     float64
	HasMultiplier  bool
	AvailableCount int
	Total          int
	Available      []modelAccount
	Missing        []modelAccount
}

// modelCache is a single-entry cache with a stale-while-revalidate refresh.
// inflight is non-nil while one fetch owns the refresh; the channel closes when
// that fetch has published or failed.
type modelCache struct {
	mu       sync.Mutex
	result   *upstream.ModelMatrixResult
	fetched  time.Time
	err      error
	inflight chan struct{}
}

// fillModels populates the model table or the empty state that explains why
// there is none. Fetch errors are page data, not HTTP errors: the shell still
// renders and the operator sees the reason.
func (s *Server) fillModels(ctx context.Context, data *page) {
	accounts := s.loadAccounts()
	if len(accounts) == 0 {
		data.ModelNotice = "还没有账号"
		data.ModelDetail = "账号的模型并集需要至少一个可用账号；先到账号页登录。"
		return
	}
	data.ModelAccounts = len(accounts)
	if s.opts.Upstream == nil {
		data.ModelNotice = "上游未配置"
		data.ModelDetail = "服务端没有配置上游客户端，无法读取模型目录。"
		return
	}
	res, err := s.modelMatrix(ctx, accounts)
	if err != nil {
		data.ModelNotice = "模型目录读取失败"
		data.ModelDetail = err.Error()
		return
	}
	if res == nil {
		data.ModelNotice = "模型目录读取失败"
		data.ModelDetail = "上游没有返回可用的结果。"
		return
	}
	data.ModelWarnings = res.Warnings
	data.ModelRows = buildModelRows(res, s.opts.Pool.Snapshot())
	if len(data.ModelRows) == 0 {
		data.ModelNotice = "上游没有返回模型"
		data.ModelDetail = "每个账号的模型目录都是空的；确认账号凭据有效且上游返回了 CLI 模型。"
	}
}

// modelMatrix returns the cached matrix, refreshing it when it is older than
// modelCacheTTL. A cold cache fetches in the request so the first page is not
// empty; a warm-but-stale cache answers immediately and refreshes in the
// background. Only one fetch runs at a time.
func (s *Server) modelMatrix(ctx context.Context, accounts []upstream.AccountRef) (*upstream.ModelMatrixResult, error) {
	if s.opts.Upstream == nil {
		return nil, errUpstreamNotConfigured
	}
	c := &s.models
	now := s.now()

	c.mu.Lock()
	if c.result != nil && now.Sub(c.fetched) < modelCacheTTL {
		res := c.result
		c.mu.Unlock()
		return res, nil
	}
	if c.inflight != nil {
		wait := c.inflight
		cached := c.result
		c.mu.Unlock()
		if cached != nil {
			return cached, nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c.mu.Lock()
		res, err := c.result, c.err
		c.mu.Unlock()
		return res, err
	}
	if c.result != nil {
		// Stale: serve what we have and let one goroutine replace it.
		ch := make(chan struct{})
		c.inflight = ch
		res := c.result
		c.mu.Unlock()
		go s.refreshModelMatrix(accounts, ch)
		return res, nil
	}
	ch := make(chan struct{})
	c.inflight = ch
	c.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, modelFetchTimeout)
	defer cancel()
	res, err := s.opts.Upstream.ModelMatrix(fetchCtx, accounts)

	c.mu.Lock()
	c.inflight = nil
	if err == nil {
		c.result, c.fetched, c.err = res, s.now(), nil
	} else {
		c.err = err
	}
	c.mu.Unlock()
	close(ch)
	return res, err
}

// refreshModelMatrix performs a background matrix build and publishes it. The
// done channel is closed after the cache is updated, so waiters never read a
// half-written entry.
func (s *Server) refreshModelMatrix(accounts []upstream.AccountRef, done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), modelFetchTimeout)
	res, err := s.opts.Upstream.ModelMatrix(ctx, accounts)
	cancel()

	c := &s.models
	c.mu.Lock()
	c.inflight = nil
	if err != nil {
		c.err = err
		log.Printf("WARN: [ui] model matrix refresh: %v", err)
	} else {
		c.result, c.fetched, c.err = res, s.now(), nil
	}
	c.mu.Unlock()
	close(done)
}

// cachedModelMatrix returns the last published matrix without triggering a
// fetch. The availability dialog uses it so opening a row never blocks on the
// upstream.
func (s *Server) cachedModelMatrix() *upstream.ModelMatrixResult {
	c := &s.models
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.result
}

// invalidateModels clears the cached matrix so the next /ui/models view fetches
// fresh data from upstream.
func (s *Server) invalidateModels() {
	c := &s.models
	c.mu.Lock()
	c.result = nil
	c.fetched = time.Time{}
	c.err = nil
	c.mu.Unlock()
}

// modelsRefresh invalidates the cache, triggers an upstream gateway catalogue
// refresh if wired, and patches the models view.
func (s *Server) modelsRefresh(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	s.invalidateModels()
	if s.opts.OnAccountsChanged != nil {
		go s.opts.OnAccountsChanged()
	}
	data := s.pageData(r, "模型")
	data.View = "models"
	s.fillModels(r.Context(), &data)
	if !wantsDatastar(r) {
		http.Redirect(w, r, "/ui/models", http.StatusSeeOther)
		return
	}
	frag, err := fragment(modelsContent(data))
	if err != nil {
		log.Printf("ERR: [ui] render modelsContent: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	toast := "模型目录已刷新。"
	if data.ModelNotice != "" {
		toast = data.ModelNotice
	}
	sse := newSSE(w)
	sse.mergeFragments("#main", "inner", frag)
	sse.executeScript("window.wbToast(" + strconv.Quote(toast) + ");")
}

// modelAvail serves the availability dialog for one model as a Datastar patch.
func (s *Server) modelAvail(w http.ResponseWriter, r *http.Request) {
	if !wantsDatastar(r) {
		http.Redirect(w, r, "/ui/models", http.StatusSeeOther)
		return
	}
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	data := page{Model: model}
	if model == "" {
		data.ModelError = "没有指定模型。"
		s.patchModelAvail(w, data)
		return
	}
	res := s.cachedModelMatrix()
	if res == nil {
		data.ModelError = "模型目录尚未加载，请刷新模型页后重试。"
		s.patchModelAvail(w, data)
		return
	}
	rows := buildModelRows(res, s.opts.Pool.Snapshot())
	for _, row := range rows {
		if row.Model == model {
			data.ModelRow = row
			s.patchModelAvail(w, data)
			return
		}
	}
	data.ModelError = "缓存里没有这个模型，刷新模型页后重试。"
	s.patchModelAvail(w, data)
}

func (s *Server) patchModelAvail(w http.ResponseWriter, data page) {
	frag, err := fragment(ModelAvailPanel(data))
	if err != nil {
		log.Printf("ERR: [ui] render ModelAvailPanel: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	newSSE(w).mergeFragments("#model-avail-panel", "inner", frag)
}

// buildModelRows turns the matrix into table rows, resolving each uid to a
// display name and an explanation. The account statuses come from the pool, so
// a disabled account is visible as disabled rather than merely "missing".
func buildModelRows(res *upstream.ModelMatrixResult, statuses []pool.Status) []modelRow {
	if res == nil {
		return nil
	}
	byUID := make(map[string]pool.Status, len(statuses))
	for _, st := range statuses {
		byUID[st.UID] = st
	}
	failed := failedAccountWarnings(res.Warnings)
	rows := make([]modelRow, 0, len(res.Models))
	for _, usage := range res.Models {
		row := modelRow{
			Model:          usage.Model,
			Vendor:         usage.Vendor,
			ContextWindow:  usage.ContextWindow,
			MaxOutput:      usage.MaxOutput,
			Efforts:        usage.Efforts,
			Multiplier:     usage.Multiplier,
			HasMultiplier:  usage.HasMultiplier,
			AvailableCount: len(usage.Available),
			Total:          len(usage.Available) + len(usage.Missing),
			Available:      make([]modelAccount, 0, len(usage.Available)),
			Missing:        make([]modelAccount, 0, len(usage.Missing)),
		}
		for _, uid := range usage.Available {
			row.Available = append(row.Available, modelAccount{
				UID: uid, Name: modelAccountName(byUID[uid], uid), Class: "tag-ok",
			})
		}
		for _, uid := range usage.Missing {
			st, known := byUID[uid]
			cell := modelAccount{UID: uid, Name: modelAccountName(st, uid)}
			switch {
			case known && st.ManualDisabled:
				cell.Reason = "禁用"
				cell.Detail = "账号已被管理员禁用"
				cell.Class = "tag-warn"
			case known && st.Disabled:
				cell.Reason = "失败"
				cell.Detail = "账号因连续失败被禁用"
				cell.Class = "tag-err"
				if st.Reason != "" {
					cell.Detail += "：" + st.Reason
				}
			case failed[uid]:
				cell.Reason = "失败"
				cell.Detail = "读取该账号的模型目录失败"
				cell.Class = "tag-err"
			default:
				cell.Reason = "该账号没有此模型"
				cell.Detail = "账号目录里没有这个模型"
				cell.Class = "tag-neutral"
			}
			row.Missing = append(row.Missing, cell)
		}
		sort.SliceStable(row.Available, func(i, j int) bool { return row.Available[i].UID < row.Available[j].UID })
		sort.SliceStable(row.Missing, func(i, j int) bool { return row.Missing[i].UID < row.Missing[j].UID })
		rows = append(rows, row)
	}
	return rows
}

// failedAccountWarnings reads the failure lines the matrix emits per account.
// upstream.ModelMatrixResult exposes them as prose only, so the prefix is the
// one stable contract available here: "account <uid> failed: <error>".
func failedAccountWarnings(warnings []string) map[string]bool {
	out := make(map[string]bool)
	for _, warning := range warnings {
		rest, ok := strings.CutPrefix(warning, "account ")
		if !ok {
			continue
		}
		uid, _, ok := strings.Cut(rest, " failed:")
		if !ok || uid == "" {
			continue
		}
		out[uid] = true
	}
	return out
}

// modelAccountName prefers the pool nickname, then the uid. An account the pool
// no longer knows (removed between the matrix build and the render) keeps its
// uid rather than disappearing.
func modelAccountName(st pool.Status, uid string) string {
	if st.Nickname != "" {
		return st.Nickname
	}
	return uid
}

// formatTokens renders a token count with thousands separators. Zero means the
// catalogue did not report the field, so it stays an em dash rather than
// pretending the model has no context window.
func formatTokens(v int64) string {
	if v <= 0 {
		return "—"
	}
	return formatAmount(v)
}

// formatEfforts renders the accepted thinking levels as one line. An empty list
// is shown as an em dash; a single level is rendered as-is.
func formatEfforts(efforts []string) string {
	if len(efforts) == 0 {
		return "—"
	}
	return strings.Join(efforts, " · ")
}

// modelsWithoutMultiplier counts rows whose catalogue entry carried no
// credits field. The page states that count instead of letting a column of em
// dashes look like a rendering fault.
func modelsWithoutMultiplier(rows []modelRow) int {
	n := 0
	for _, row := range rows {
		if !row.HasMultiplier {
			n++
		}
	}
	return n
}
