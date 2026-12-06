// Package webui serves the built-in admin interface: templ components rendered
// server-side, Datastar for partial updates, vendored assets. It is part of the
// gateway binary, not a separate project, and it calls the pool in-process
// instead of going through an HTTP admin API.
package webui

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/tasks"
	"git.nite07.com/nite/workbuddy-gateway/internal/updater"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
	"git.nite07.com/nite/workbuddy-gateway/internal/version"
)

//go:embed assets/franken
var assetFS embed.FS

// datastarJS is the Datastar client, the only file served under /ui/static.
// It is vendored as a single ES module, so a byte slice is all the handler
// needs and no directory is exposed.
//
//go:embed assets/datastar.js
var datastarJS []byte

// Options configures the UI server.
type Options struct {
	Pool *pool.Pool
	// Upstream is used for the credits refresh action.
	Upstream *upstream.Client
	// Store persists credit samples and task runs for the credits page. When it
	// and Upstream are both set the server also samples balances on a timer;
	// without it the credits page renders an explicit empty state.
	Store *store.Store
	// SampleInterval overrides the five-minute sampling cadence. Tests set it;
	// production leaves it zero.
	SampleInterval time.Duration
	// Updater checks GitHub Releases and applies binary updates.
	Updater *updater.Service
	// Tasks executes one task kind on demand for the tasks page and supplies
	// the configured hours. Nil means the page renders the wiring gap and
	// refuses to start a run, which is what a UI-only deployment looks like.
	Tasks *tasks.Scheduler
	// Config is the configuration currently in effect; the settings page
	// renders it, and a successful save replaces this copy. ConfigPath is the
	// config.json that save writes back to; an empty path means the server was
	// not told where the file is, and a save reports that instead of guessing.
	Config     config.Config
	ConfigPath string
	// Login drives the device-code sign-in.
	Login *accountlogin.Service
	// LoginPollInterval overrides how often the server-side sign-in poll loop
	// asks upstream for the token. Production leaves it zero (two seconds);
	// tests shorten it.
	LoginPollInterval time.Duration
	// LoginTimeout overrides how long one sign-in may stay pending. Production
	// leaves it zero (fifteen minutes); tests shorten it to reach the expiry
	// branch without waiting.
	LoginTimeout time.Duration
	// AuthDir is where a completed sign-in writes its credential file.
	AuthDir      string
	PasswordHash string
	SessionTTL   time.Duration
	// Secret signs session cookies. Generate once and keep it in data/.
	Secret []byte
	// OnSetup runs after the first-run setup or settings form saves config.json
	// so callers can refresh live runtime values like the /v1 API key without
	// restarting.
	OnSetup func(config.Config)
	// OnAccountsChanged runs whenever an account is added or removed through
	// the UI so the gateway can refresh its cached /v1/models list promptly.
	OnAccountsChanged func()
	// Now is overridable in tests.
	Now func() time.Time
}

// Server is the admin UI.
type Server struct {
	opts    Options
	mux     *http.ServeMux
	now     func() time.Time
	franken http.Handler

	// signIns is the sign-in state machine. It owns the server-side poll loop,
	// the one credential write per state, and the retention window the status
	// endpoint answers from, so the HTTP layer below only renders answers.
	signIns *accountlogin.SignIns

	// models is the 60-second matrix cache shared by the model page and its
	// availability dialog.
	models modelCache
	// sampleCancel/sampleDone own the balance-sampling goroutine.
	sampleMu     sync.Mutex
	sampleCancel context.CancelFunc
	sampleDone   chan struct{}

	// cfgMu guards opts.Config, which a successful settings save replaces
	// while other requests read it.
	cfgMu sync.RWMutex

	signinMu    sync.Mutex
	signinFails map[string]*signinFail
}

const (
	cookieName  = "wb2api_session"
	themeCookie = "wb2api_theme"
)

// New builds the router.
func New(opts Options) (*Server, error) {
	if opts.Pool == nil {
		return nil, errors.New("webui: pool is required")
	}
	if len(opts.Secret) < 16 {
		return nil, errors.New("webui: session secret must be at least 16 bytes")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.SessionTTL <= 0 {
		opts.SessionTTL = 12 * time.Hour
	}
	frankenFS, err := fs.Sub(assetFS, "assets/franken")
	if err != nil {
		return nil, err
	}
	s := &Server{
		opts: opts,
		mux:  http.NewServeMux(),
		now:  opts.Now,
		franken: http.StripPrefix("/ui/assets/franken/",
			http.FileServerFS(frankenFS)),
	}
	s.signIns = newSignIns(opts, func(res accountlogin.Result, _ string) {
		s.syncPool()
		// The sampler runs every few minutes; without this the freshly added
		// row would read zero until the next tick.
		s.loadCredits(res.UID)
		s.notifyAccountsChanged()
	})
	s.routes()
	s.startSampler()
	return s, nil
}

// newSignIns builds the sign-in state machine for this server. The registry
// outlives every request but not the process: a restart drops the states, and a
// status query for one then answers expired, which is what the dialog says when
// the operator restarts a sign-in.
func newSignIns(opts Options, onSaved accountlogin.SavedFunc) *accountlogin.SignIns {
	interval := opts.LoginPollInterval
	if interval <= 0 {
		interval = accountlogin.DefaultInterval
	}
	timeout := opts.LoginTimeout
	if timeout <= 0 {
		timeout = loginPollTimeout
	}
	var poll accountlogin.PollFunc
	if opts.Login != nil {
		poll = opts.Login.Poll
	}
	authDir := opts.AuthDir
	return accountlogin.NewSignIns(accountlogin.SignInsOptions{
		Poll:     poll,
		OnSaved:  onSaved,
		Interval: interval,
		Timeout:  timeout,
		Keep:     accountlogin.DefaultKeep,
		Now:      opts.Now,
		Save: func(res accountlogin.Result) (string, error) {
			if authDir == "" {
				return "", errors.New("auth dir is not configured")
			}
			return accountlogin.Save(authDir, res)
		},
	})
}

func (s *Server) routes() {
	// Vendored assets: the Franken UI bundle the shell uses, and the Datastar
	// client the pages script against. Nothing else lives under /ui/static.
	s.mux.Handle("GET /ui/assets/franken/", s.franken)
	s.mux.HandleFunc("GET /ui/static/datastar.js", serveDatastar)

	// First-run setup, login and session.
	s.mux.HandleFunc("GET /ui/setup", s.setupForm)
	s.mux.HandleFunc("POST /ui/setup", s.setupSubmit)
	s.mux.HandleFunc("GET /ui/login", s.loginForm)
	s.mux.HandleFunc("POST /ui/login", s.loginSubmit)
	s.mux.HandleFunc("POST /ui/logout", s.requireSession(s.logout))
	// Old paths stay as aliases so existing bookmarks and forms keep working.
	s.mux.HandleFunc("GET /ui/signin", s.legacySignin)
	s.mux.HandleFunc("POST /ui/signin", s.loginSubmit)
	s.mux.HandleFunc("POST /ui/signout", s.requireSession(s.logout))

	// Views. /ui/ is a redirect only; every other path under it is one of the
	// six known views or a 404.
	s.mux.HandleFunc("GET /ui/", s.root)
	s.mux.HandleFunc("GET /ui/{view}", s.requireSession(s.viewPage))
	// Model availability dialog and manual catalogue refresh.
	s.mux.HandleFunc("GET /ui/models/avail", s.requireSession(s.modelAvail))
	s.mux.HandleFunc("POST /ui/models/refresh", s.requireSession(s.modelsRefresh))
	// Self-update check and apply.
	s.mux.HandleFunc("GET /ui/update/status", s.requireSession(s.updateStatus))
	s.mux.HandleFunc("POST /ui/update/check", s.requireSession(s.updateCheck))
	s.mux.HandleFunc("POST /ui/update/apply", s.requireSession(s.updateApply))
	// Tasks: run one kind now, and the (read-only) execution-settings dialog.
	s.mux.HandleFunc("POST /ui/tasks/{key}/run", s.requireSession(s.taskRun))
	s.mux.HandleFunc("GET /ui/tasks/{key}/config", s.requireSession(s.taskConfig))
	s.mux.HandleFunc("POST /ui/tasks/{key}/config", s.requireSession(s.taskConfigSave))
	// Settings: save the whole form back to config.json, restore the form to
	// the defaults without writing, and the read-only default prompt dialog.
	s.mux.HandleFunc("POST /ui/settings", s.requireSession(s.settingsSave))
	s.mux.HandleFunc("POST /ui/settings/reset", s.requireSession(s.settingsReset))
	s.mux.HandleFunc("GET /ui/settings/prompt", s.requireSession(s.settingsPrompt))

	// Account actions. The accounts page posts them through Datastar; a plain
	// form post still gets a redirect.
	s.mux.HandleFunc("POST /ui/accounts/{uid}/disable", s.requireSession(s.disable))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/enable", s.requireSession(s.enable))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/cooldown/clear", s.requireSession(s.clearCooldown))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/priority", s.requireSession(s.setAccountPriority))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/credits", s.requireSession(s.refreshCredits))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/delete", s.requireSession(s.deleteAccount))
	s.mux.HandleFunc("POST /ui/credits", s.requireSession(s.refreshAllCredits))
	s.mux.HandleFunc("GET /ui/accounts/new", s.requireSession(s.addAccountForm))
	s.mux.HandleFunc("POST /ui/accounts/new", s.requireSession(s.addAccountStart))
	s.mux.HandleFunc("GET /ui/accounts/new/{state}", s.requireSession(s.addAccountWait))
	s.mux.HandleFunc("GET /ui/accounts/new/{state}/status", s.requireSession(s.addAccountStatus))
}

// ServeHTTP mounts the UI. Paths are rooted at /ui.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// ---- session handling -------------------------------------------------

type session struct {
	expires int64
	csrf    string
}

func (s *Server) newSession() (string, session) {
	csrfRaw := make([]byte, 16)
	_, _ = rand.Read(csrfRaw)
	sess := session{
		expires: s.now().Add(s.opts.SessionTTL).Unix(),
		csrf:    base64.RawURLEncoding.EncodeToString(csrfRaw),
	}
	payload := fmt.Sprintf("%d|%s", sess.expires, sess.csrf)
	return s.sign(payload), sess
}

func (s *Server) sign(payload string) string {
	mac := hmac.New(sha256.New, s.opts.Secret)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) parseSession(value string) (session, bool) {
	enc, sig, ok := strings.Cut(value, ".")
	if !ok {
		return session{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return session{}, false
	}
	want, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return session{}, false
	}
	mac := hmac.New(sha256.New, s.opts.Secret)
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), want) {
		return session{}, false
	}
	expStr, csrf, ok := strings.Cut(string(payload), "|")
	if !ok {
		return session{}, false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || s.now().Unix() > exp {
		return session{}, false
	}
	return session{expires: exp, csrf: csrf}, true
}

func (s *Server) currentSession(r *http.Request) (session, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return session{}, false
	}
	return s.parseSession(c.Value)
}

func (s *Server) needsSetup() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.opts.PasswordHash == ""
}

func (s *Server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.needsSetup() {
			if wantsDatastar(r) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
			return
		}
		if _, ok := s.currentSession(r); !ok {
			// A fragment request cannot be answered with the login document:
			// the caller is waiting for patch events and would either discard
			// the page or hang on a half-navigated view. The 401 tells the
			// client to leave the partial flow and load /ui/login in full.
			if wantsDatastar(r) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// ---- handlers ---------------------------------------------------------

// view describes one page of the admin shell.
type view struct {
	title string
	// build renders the page body inside the shell. Settings is the one view
	// without a builder: it renders its own document from the configuration in
	// effect and returns before the builder is reached.
	build func(page) templ.Component
	// content renders only the body the shell's <main> holds. Partial
	// navigation patches that slot, so the sidebar, header and theme survive
	// the switch.
	content func(page) templ.Component
}

// views is the closed set behind /ui/{view}; anything else is a 404.
var views = map[string]view{
	"overview": {title: "总览", build: OverviewPage, content: overviewContent},
	"accounts": {title: "账号", build: AccountsPage, content: accountsContent},
	"models":   {title: "模型", build: ModelsPage, content: modelsContent},
	"tasks":    {title: "任务", build: TasksPage, content: tasksContent},
	"credits":  {title: "积分", build: CreditsPage, content: creditsContent},
	// Settings renders its own document from the configuration in effect, so it
	// carries no builder: viewPage dispatches it to SettingsPageView directly.
	"settings": {title: "设置"},
}

// overviewStats summarises the pool and, when Store is wired, today's check-ins
// and API usage requests for the overview KPI strip.
type overviewStats struct {
	Total         int
	Ready         int
	Cooling       int
	Disabled      int
	Credits       int64
	HasStore      bool
	CheckinOK     int
	CheckinTotal  int
	TodayRequests int64
	TodayCredits  string
}

func overviewOf(accounts []pool.Status) overviewStats {
	st := overviewStats{Total: len(accounts)}
	for _, a := range accounts {
		switch {
		case a.Disabled || a.ManualDisabled:
			st.Disabled++
		case a.Cooling:
			st.Cooling++
		default:
			st.Ready++
		}
		st.Credits += a.Credits
	}
	return st
}

func (s *Server) fillOverview(data *page, r *http.Request) {
	accounts := s.opts.Pool.Snapshot()
	data.Accounts = accounts
	data.Overview = overviewOf(accounts)
	data.Counts = s.opts.Pool.Counts()
	data.APIBaseURL, data.APIKey = s.overviewAPIAccess(r)
	if s.opts.Store == nil {
		return
	}
	data.Overview.HasStore = true
	today := startOfDay(s.now())
	tomorrow := today.Add(24 * time.Hour)
	if runs, err := s.opts.Store.Runs(0); err != nil {
		log.Printf("ERR: [ui] overview runs: %v", err)
	} else {
		for _, run := range runs {
			if run.Task != "checkin" || run.At.Before(today) || !run.At.Before(tomorrow) {
				continue
			}
			data.Overview.CheckinTotal++
			if run.OK {
				data.Overview.CheckinOK++
			}
		}
	}
	if rows, err := s.opts.Store.UsageRows(store.UsageQuery{Since: today}); err != nil {
		log.Printf("ERR: [ui] overview usage: %v", err)
	} else {
		var creditSum float64
		var creditSeen int64
		for _, row := range rows {
			data.Overview.TodayRequests += row.Requests
			creditSum += row.Credit
			creditSeen += row.CreditSeen
		}
		switch {
		case creditSeen > 0:
			data.Overview.TodayCredits = fmt.Sprintf("已观测消耗 %s 积分", formatCredit(creditSum))
		case data.Overview.TodayRequests > 0:
			data.Overview.TodayCredits = "今日 API 调用次数"
		default:
			data.Overview.TodayCredits = "今日尚无 API 调用"
		}
	}
}

func (s *Server) overviewAPIAccess(r *http.Request) (string, string) {
	cfg := s.configNow()
	scheme := "http"
	if r != nil && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "https"
	}
	host := ""
	if r != nil {
		host = strings.TrimSpace(r.Host)
	}
	if host == "" {
		h, port, err := net.SplitHostPort(cfg.Listen)
		if err != nil || port == "" {
			host = "127.0.0.1:7863"
		} else {
			switch h {
			case "", "0.0.0.0", "::", "[::]":
				h = "127.0.0.1"
			}
			if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
				h = "[" + h + "]"
			}
			host = h + ":" + port
		}
	}
	return scheme + "://" + host + "/v1", cfg.APIKey
}

func maskAPIKey(key string) string {
	if key == "" {
		return "未设置"
	}
	if len(key) <= 8 {
		return strings.Repeat("•", len(key))
	}
	return key[:4] + "••••••" + key[len(key)-4:]
}

func (s *Server) notifyAccountsChanged() {
	s.invalidateModels()
	if s.opts.OnAccountsChanged != nil {
		go s.opts.OnAccountsChanged()
	}
}

type page struct {
	Title       string
	View        string
	Dark        bool
	CSRF        string
	Error       string
	Version     string
	Update      updateView
	SetupAPIKey string
	APIBaseURL  string
	APIKey      string
	Overview    overviewStats
	Counts      pool.Counts
	Accounts    []pool.Status
	Waiting     bool
	UID         string
	AuthURL     string
	State       string
	// LoginStatus is the sign-in state machine's answer for State: pending,
	// added, failed or expired. It is the one field the status fragments branch
	// on; Error carries the reason for the two failure states.
	LoginStatus string
	// Realm preselects the region picker in the add-account dialog.
	Realm string

	// Models page: rows plus the empty state that replaces them.
	ModelRows     []modelRow
	ModelAccounts int
	ModelNotice   string
	ModelDetail   string
	ModelWarnings []string
	// Model/ModelRow/ModelError feed the availability dialog fragment.
	Model      string
	ModelRow   modelRow
	ModelError string

	// Credits page.
	Credit        creditSummary
	Ledger        []ledgerEntry
	LedgerTotal   int
	LedgerEmpty   string
	LedgerDetail  string
	AccountFilter string
	AccountLabel  string
	// AccountFilterTitle carries the full uid of the selected filter; the
	// selector's visible text only shows its first eight characters.
	AccountFilterTitle string
	AccountOptions     []accountOption
	// Credits page, per-model usage: rows aggregated over the selected window,
	// the window picker's state, and the per-account breakdown of one model.
	UsageRows        []usageRow
	UsageAccounts    []usageRow
	UsageWindow      string
	UsageWindows     []usageWindowOption
	UsageModel       string
	UsageEmpty       string
	UsageDetail      string
	UsageRequests    int64
	UsageCredit      string
	UsageUnseen      int64
	UsageAccountBase string

	// Tasks page: cards, the two record tables and the settings dialog.
	TaskCards         []taskCard
	TaskRuns          []taskRunRow
	TaskRunEmpty      string
	TaskRunDetail     string
	TaskCheckins      []taskRunRow
	TaskCheckinEmpty  string
	TaskCheckinDetail string
	TaskNotice        string
	TaskStagger       string
	TaskConfig        taskConfigView
}

// pageData fills the fields every page of the shell needs.
func (s *Server) pageData(r *http.Request, title string) page {
	sess, _ := s.currentSession(r)
	return page{
		Title:   title,
		CSRF:    sess.csrf,
		Dark:    s.darkTheme(r),
		Version: version.Version,
		Update:  s.updateView(),
	}
}

// shellData projects the fields every page shares onto the templ shell.
func (d page) shellData() ShellData {
	return ShellData{
		Title:   d.Title,
		View:    d.View,
		Dark:    d.Dark,
		CSRF:    d.CSRF,
		Version: d.Version,
		Update:  d.Update,
	}
}

// renderPage writes one templ page as a whole document.
func renderPage(w http.ResponseWriter, r *http.Request, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	renderComponent(w, r, c)
}

// serveDatastar answers the one static file the pages load. The route is exact,
// so /ui/static keeps no directory listing and no other asset is reachable.
func serveDatastar(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(datastarJS)
}

// darkTheme reports the stored theme choice. No cookie means "follow the
// system", which the shell resolves with a script before the first paint.
func (s *Server) darkTheme(r *http.Request) bool {
	c, err := r.Cookie(themeCookie)
	return err == nil && c.Value == "dark"
}

// root is /ui/ itself: a redirect to the landing page, never a rendered page.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if s.needsSetup() {
		http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
		return
	}
	if _, ok := s.currentSession(r); ok {
		http.Redirect(w, r, "/ui/overview", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

func (s *Server) viewPage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("view")
	v, ok := views[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data := s.pageData(r, v.title)
	data.View = name
	switch name {
	case "overview":
		s.fillOverview(&data, r)
	case "accounts":
		accounts := s.opts.Pool.Snapshot()
		data.Accounts = accounts
		data.Overview = overviewOf(accounts)
		data.Counts = s.opts.Pool.Counts()
		data.Realm = auth.RealmCN
	case "models":
		s.fillModels(r.Context(), &data)
	case "credits":
		query := r.URL.Query()
		account := strings.TrimSpace(query.Get("account"))
		window := strings.TrimSpace(query.Get("window"))
		model := strings.TrimSpace(query.Get("model"))
		s.fillCredits(&data, account)
		s.fillUsage(&data, account, window, model)
		// The in-page controls (account filter, usage range, model drill-down)
		// address the page route with their state in the query string and patch
		// the two cards instead of reloading the shell. A navigation never
		// carries those parameters.
		if wantsDatastar(r) && (query.Has("account") || query.Has("window") || query.Has("model")) {
			s.patchCredits(w, data)
			return
		}
	case "tasks":
		s.fillTasks(&data)
	case "settings":
		// Settings renders its own document from the configuration in effect,
		// so it returns before the builder below is reached. A navigation still
		// gets only the settings body, rendered from the same configuration.
		if wantsDatastar(r) {
			sp := s.settingsPage(r, s.configNow(), "", "")
			s.patchView(w, sp.Shell, settingsContent(sp))
			return
		}
		s.renderSettingsPage(w, r, s.configNow(), "", "")
		return
	}
	// A Datastar request to a page route is a sidebar navigation: answer with
	// the main slot and the sidebar, never with a document. Plain GETs — the
	// first load, a refresh, a direct URL — keep the whole-page path below.
	if wantsDatastar(r) && v.content != nil {
		s.patchView(w, data.shellData(), v.content(data))
		return
	}
	if v.build != nil {
		renderPage(w, r, v.build(data))
		return
	}
	// Unreachable while every view except settings carries a builder, but a
	// view added without one is a wiring bug, not a page.
	http.NotFound(w, r)
}

// patchView answers a sidebar navigation with patch events: the page body goes
// into #main, the sidebar is re-rendered so exactly one entry stays active and
// the breadcrumb is replaced so the topbar names the view that is now shown.
// The sidebar element also carries the view name, the path and the document
// title, which is what the client pushes into history and document.title. No
// document is sent, so the theme, the sidebar markup and every global helper
// survive the switch — a white flash needs a document replacement, and this
// path never performs one.
//
// Each body is one top-level element on purpose: the client applies an `inner`
// merge as one innerHTML assignment per top-level node of the fragment, so a
// second root would silently replace the first (that is how a page-local
// <style> used to disappear on every switch).
func (s *Server) patchView(w http.ResponseWriter, d ShellData, body templ.Component) {
	nav, err := fragment(navList(d))
	if err != nil {
		log.Printf("ERR: [ui] render nav: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	crumb, err := fragment(crumbTitle(d))
	if err != nil {
		log.Printf("ERR: [ui] render crumb: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	content, err := fragment(body)
	if err != nil {
		log.Printf("ERR: [ui] render %s: %v", d.View, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sse := newSSE(w)
	// Morph, not replace: the sidebar links keep their Datastar handlers, so a
	// second click works even before the mutation observer has processed the
	// patch. Only the active class and the data-* state actually change.
	sse.mergeFragments("#nav", "morph", nav)
	// The breadcrumb lives in the topbar, which the navigation never re-renders
	// as a whole; without this patch it keeps naming the view the document was
	// loaded with ("总览" over a "任务" page).
	sse.mergeFragments("#crumb-view", "outer", crumb)
	sse.mergeFragments("#main", "inner", content)
}

func (s *Server) setupForm(w http.ResponseWriter, r *http.Request) {
	if !s.needsSetup() {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	data := s.pageData(r, "首次初始化")
	data.View = "login"
	data.SetupAPIKey = s.configNow().APIKey
	renderPage(w, r, SetupPage(data))
}

func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.needsSetup() {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	pw := r.PostFormValue("password")
	confirm := r.PostFormValue("confirm_password")
	apiKey := strings.TrimSpace(r.PostFormValue("api_key"))

	renderErr := func(status int, msg string) {
		data := s.pageData(r, "首次初始化")
		data.View = "login"
		data.Error = msg
		data.SetupAPIKey = apiKey
		if data.SetupAPIKey == "" {
			data.SetupAPIKey = s.configNow().APIKey
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		renderComponent(w, r, SetupPage(data))
	}

	switch {
	case pw == "":
		renderErr(http.StatusBadRequest, "管理员密码不能为空。")
		return
	case pw != confirm:
		renderErr(http.StatusBadRequest, "两次输入的密码不一致，请重新确认。")
		return
	case apiKey == "" || apiKey == "change-me":
		renderErr(http.StatusBadRequest, "请设置有效的 API 密钥（不要使用空值或默认示例 change-me）。")
		return
	}

	hash, err := config.HashPassword(pw)
	if err != nil {
		renderErr(http.StatusBadRequest, fmt.Sprintf("密码哈希生成失败：%v", err))
		return
	}

	s.cfgMu.Lock()
	if s.opts.PasswordHash != "" {
		s.cfgMu.Unlock()
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	cfg := s.opts.Config
	cfg.APIKey = apiKey
	cfg.UI.Enabled = true
	cfg.UI.PasswordHash = hash
	if s.opts.ConfigPath != "" {
		if err := config.Save(s.opts.ConfigPath, cfg); err != nil {
			s.cfgMu.Unlock()
			renderErr(http.StatusInternalServerError, fmt.Sprintf("保存配置失败：%v", err))
			return
		}
	}
	s.opts.Config = cfg
	s.opts.PasswordHash = hash
	s.cfgMu.Unlock()

	if s.opts.OnSetup != nil {
		s.opts.OnSetup(cfg)
	}
	s.issueSessionCookie(w, r)
	http.Redirect(w, r, "/ui/overview", http.StatusSeeOther)
}

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if s.needsSetup() {
		http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
		return
	}
	if _, ok := s.currentSession(r); ok {
		http.Redirect(w, r, "/ui/overview", http.StatusSeeOther)
		return
	}
	data := s.pageData(r, "登录")
	data.View = "login"
	renderPage(w, r, LoginPage(data))
}

// legacySignin keeps the old GET path working; the page itself is /ui/login.
func (s *Server) legacySignin(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	if s.needsSetup() {
		http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	if wait := s.signinLockout(ip); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}
	s.cfgMu.RLock()
	passwordHash := s.opts.PasswordHash
	s.cfgMu.RUnlock()
	if !config.VerifyPassword(passwordHash, r.PostFormValue("password")) {
		s.noteSigninFailure(ip)
		data := s.pageData(r, "登录")
		data.View = "login"
		data.Error = "密码错误。"
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		renderComponent(w, r, LoginPage(data))
		return
	}
	s.issueSessionCookie(w, r)
	http.Redirect(w, r, "/ui/overview", http.StatusSeeOther)
}

func (s *Server) issueSessionCookie(w http.ResponseWriter, r *http.Request) {
	value, sess := s.newSession()
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		Expires:  time.Unix(sess.expires, 0),
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

func (s *Server) disable(w http.ResponseWriter, r *http.Request) { s.accountAction(w, r, "disable") }
func (s *Server) enable(w http.ResponseWriter, r *http.Request)  { s.accountAction(w, r, "enable") }
func (s *Server) clearCooldown(w http.ResponseWriter, r *http.Request) {
	s.accountAction(w, r, "cooldown/clear")
}

// priorityRangeMsg is the one wording for a rejected priority value. The input
// bounds and the server check share it so the two cannot disagree.
const priorityRangeMsg = "优先级必须是 0–100 之间的整数。"

// setAccountPriority saves one account's pick priority. Priority orders the
// next pick only; a request already in flight keeps its account.
func (s *Server) setAccountPriority(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	uid := r.PathValue("uid")
	if _, ok := s.accountStatus(uid); !ok {
		http.NotFound(w, r)
		return
	}
	notice := ""
	priority, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("priority")))
	if err != nil {
		notice = priorityRangeMsg
	} else if err := s.opts.Pool.SetPriority(uid, priority); err != nil {
		notice = priorityRangeMsg
	}
	if wantsDatastar(r) {
		toast := "优先级已保存。"
		if notice != "" {
			toast = "优先级保存失败：" + notice
		}
		s.patchAccountsWithToast(w, r, notice, toast)
		return
	}
	if notice != "" {
		http.Error(w, notice, http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/ui/accounts", http.StatusSeeOther)
}

func (s *Server) accountAction(w http.ResponseWriter, r *http.Request, action string) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	uid := r.PathValue("uid")
	status, ok := s.accountStatus(uid)
	if !ok {
		// The pool treats an unknown uid as a no-op; the UI must not pretend an
		// action happened for a row that never existed.
		http.NotFound(w, r)
		return
	}
	notice := ""
	switch action {
	case "disable":
		s.opts.Pool.Disable(uid, true, "disabled from the web UI")
	case "enable":
		s.opts.Pool.Enable(uid)
	case "cooldown/clear":
		if status.Cooling {
			s.opts.Pool.ClearCooldown(uid)
		} else {
			notice = "这个账号当前没有冷却。"
		}
	}
	if wantsDatastar(r) {
		s.patchAccounts(w, r, notice)
		return
	}
	http.Redirect(w, r, "/ui/accounts", http.StatusSeeOther)
}

// accountStatus returns the snapshot row for one account.
func (s *Server) accountStatus(uid string) (pool.Status, bool) {
	for _, st := range s.opts.Pool.Snapshot() {
		if st.UID == uid {
			return st, true
		}
	}
	return pool.Status{}, false
}

// patchAccounts answers an action with the table and the alert slot as two
// fragment patches. The alert is patched on every response so a later success
// clears the message left by an earlier failure.
func (s *Server) patchAccounts(w http.ResponseWriter, r *http.Request, notice string) {
	s.patchAccountsWithToast(w, r, notice, "")
}

// patchAccountsWithToast is patchAccounts plus one client-side toast emitted
// after both fragment patches. toast is plain text; it is quoted as a JS
// string, so callers never build script source themselves.
func (s *Server) patchAccountsWithToast(w http.ResponseWriter, r *http.Request, notice, toast string) {
	sess, _ := s.currentSession(r)
	accounts := s.opts.Pool.Snapshot()
	data := page{
		CSRF:     sess.csrf,
		Counts:   s.opts.Pool.Counts(),
		Accounts: accounts,
		Overview: overviewOf(accounts),
		Error:    notice,
	}
	alert, err := fragment(AccountsAlert(data))
	if err != nil {
		log.Printf("ERR: [ui] render AccountsAlert: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	kpis, err := fragment(AccountsKPIs(data))
	if err != nil {
		log.Printf("ERR: [ui] render AccountsKPIs: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	table, err := fragment(AccountsTable(data))
	if err != nil {
		log.Printf("ERR: [ui] render AccountsTable: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sse := newSSE(w)
	sse.mergeFragments("#accounts-alert", "outer", alert)
	sse.mergeFragments("#accounts-kpis", "outer", kpis)
	sse.mergeFragments("#accounts-table", "outer", table)
	if toast != "" {
		sse.executeScript("window.wbToast(" + strconv.Quote(toast) + ");")
	}
}

func (s *Server) checkCSRF(r *http.Request) bool {
	sess, ok := s.currentSession(r)
	if !ok {
		return false
	}
	// Datastar posts its actions as multipart FormData. ParseForm leaves a
	// multipart body unread on purpose (the standard library only fills the
	// values through ParseMultipartForm), so without this branch every action
	// would come back 403. Plain HTML forms stay on the urlencoded path.
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return false
		}
	} else if err := r.ParseForm(); err != nil {
		return false
	}
	return hmac.Equal([]byte(sess.csrf), []byte(r.PostFormValue("csrf")))
}

// ---- template helpers -------------------------------------------------

// formatCredits prints a balance with thousands separators. Balances are read
// and compared across pages, so abbreviation ("3.6K") is never used: the same
// number must read the same on the account table, the overview KPI and the
// credits page. Grouping lives in formatAmount so there is one implementation.
func formatCredits(v int64) string {
	return formatAmount(v)
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// formatCooldown renders the remaining wait in the wording the accounts table
// uses, which is coarser than formatDuration on purpose: a row should read
// "4 分 12 秒", not a machine timestamp.
func formatCooldown(d time.Duration) string {
	switch {
	case d <= 0:
		return "—"
	case d >= time.Hour:
		return fmt.Sprintf("%d 小时 %d 分", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%d 分 %d 秒", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	}
}

// formatDays prints the projected runway without a trailing ".0".
func formatDays(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// formatAmount groups an integer with thousands separators. Balances are
// large enough that an ungrouped run of digits is hard to read.
func formatAmount(v int64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	digits := strconv.FormatInt(v, 10)
	var b strings.Builder
	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// formatMultiplier prints the billing rate the catalogue returned. known is
// the catalogue's own answer to "did you report one": a reported zero is a
// free model and prints "×0", while an unreported rate stays an em dash
// instead of becoming a made-up 1x.
func formatMultiplier(v float64, known bool) string {
	if !known {
		return "—"
	}
	return "×" + strconv.FormatFloat(v, 'f', -1, 64)
}

// vendorLabel turns the lowercase prefix match into a display name. An unknown
// vendor is shown as-is rather than guessed.
func vendorLabel(v string) string {
	switch v {
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "google":
		return "Google"
	case "deepseek":
		return "DeepSeek"
	case "zhipu":
		return "智谱"
	case "moonshot":
		return "Moonshot"
	case "alibaba":
		return "Qwen"
	case "tencent":
		return "腾讯混元"
	case "baidu":
		return "文心"
	case "bytedance":
		return "豆包"
	case "mistral":
		return "Mistral"
	case "meta":
		return "Meta"
	case "xai":
		return "xAI"
	default:
		return v
	}
}

// needsRelogin reports whether an account is in a state a new sign-in can fix:
// disabled by the operator, or disabled after the upstream kept rejecting the
// credential. The pool records the upstream error kind as the reason.
func needsRelogin(st pool.Status) bool {
	if st.ManualDisabled || st.Disabled {
		return true
	}
	switch st.Reason {
	case upstream.ErrAuthRejected.String(), upstream.ErrSessionDead.String():
		return true
	default:
		return false
	}
}

// realmLabel renders the account realm for the admin UI.
func realmLabel(realm string) string {
	switch realm {
	case auth.RealmCN:
		return "国服"
	case auth.RealmGlobal:
		return "国际"
	case "":
		return "未知"
	default:
		return realm
	}
}

// realmValue is the realm the add-account picker starts on: anything that is not
// the global realm falls back to CN, which is what the Start call does too.
func (d page) realmValue() string {
	if d.Realm == auth.RealmGlobal {
		return auth.RealmGlobal
	}
	return auth.RealmCN
}

// safeHref applies the URL filter html/template put on a dynamic href. templ
// escapes an attribute value but does not inspect its scheme, so a credential
// link that is not http(s), mailto, tel or relative is turned into a dead link
// instead of staying an active script URL. The marker is the one html/template
// emitted, so the rendered page is unchanged.
func safeHref(raw string) string {
	if i := strings.IndexByte(raw, ':'); i >= 0 {
		switch raw[:i] {
		case "mailto", "tel", "http", "https":
			return raw
		}
		return "#ZgotmplZ"
	}
	return raw
}

type signinFail struct {
	count int
	until time.Time
}

const (
	signinFailLimit  = 5
	signinLockoutTTL = 5 * time.Minute
)

// signinLockout returns the remaining lockout for an address.
func (s *Server) signinLockout(ip string) time.Duration {
	s.signinMu.Lock()
	defer s.signinMu.Unlock()
	f, ok := s.signinFails[ip]
	if !ok {
		return 0
	}
	if wait := f.until.Sub(s.now()); wait > 0 {
		return wait
	}
	return 0
}

// noteSigninFailure counts a wrong password and locks the address after a few.
// PBKDF2 is deliberately expensive, which makes it a good CPU amplifier for an
// attacker unless guessing is bounded.
func (s *Server) noteSigninFailure(ip string) {
	s.signinMu.Lock()
	defer s.signinMu.Unlock()
	if s.signinFails == nil {
		s.signinFails = map[string]*signinFail{}
	}
	f, ok := s.signinFails[ip]
	// A fresh record has a zero `until`; comparing it against now would reset
	// the counter on every attempt and the lockout would never be reached. Only
	// an expired lockout starts a new window.
	if !ok || (!f.until.IsZero() && s.now().After(f.until)) {
		f = &signinFail{}
		s.signinFails[ip] = f
	}
	f.count++
	if f.count >= signinFailLimit {
		f.count = 0
		f.until = s.now().Add(signinLockoutTTL)
	}
}
