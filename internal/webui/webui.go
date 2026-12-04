// Package webui serves the built-in admin interface: server-rendered pages,
// htmx for partial updates, vendored CSS. It is part of the gateway binary, not
// a separate project, and it calls the pool in-process instead of going through
// an HTTP admin API.
package webui

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed assets
var assetFS embed.FS

// Options configures the UI server.
type Options struct {
	Pool *pool.Pool
	// Upstream is used for the credits refresh action.
	Upstream *upstream.Client
	// Login drives the device-code sign-in.
	Login *accountlogin.Service
	// AuthDir is where a completed sign-in writes its credential file.
	AuthDir      string
	PasswordHash string
	SessionTTL   time.Duration
	// Secret signs session cookies. Generate once and keep it in data/.
	Secret []byte
	// Now is overridable in tests.
	Now func() time.Time
}

// Server is the admin UI.
type Server struct {
	opts   Options
	tmpl   *template.Template
	mux    *http.ServeMux
	now    func() time.Time
	assets http.Handler
	logins *sync.Map

	signinMu    sync.Mutex
	signinFails map[string]*signinFail
}

const cookieName = "wb2api_session"

// New parses templates and builds the router.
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
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"credits":     formatCredits,
		"cool":        formatDuration,
		"statusClass": statusClass,
		"statusLabel": statusLabel,
	}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	sub, err := fs.Sub(assetFS, "assets")
	if err != nil {
		return nil, err
	}
	s := &Server{
		opts:   opts,
		tmpl:   tmpl,
		mux:    http.NewServeMux(),
		now:    opts.Now,
		assets: http.StripPrefix("/ui/static/", http.FileServerFS(sub)),
	}
	s.routes()
	return s, nil
}

func (s *Server) routes() {
	s.mux.Handle("GET /ui/static/", s.assets)
	s.mux.HandleFunc("GET /ui/signin", s.signinForm)
	s.mux.HandleFunc("POST /ui/signin", s.signinSubmit)
	s.mux.HandleFunc("POST /ui/signout", s.requireSession(s.signout))
	s.mux.HandleFunc("GET /ui", s.requireSession(s.accounts))
	s.mux.HandleFunc("GET /ui/accounts", s.requireSession(s.accounts))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/disable", s.requireSession(s.disable))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/enable", s.requireSession(s.enable))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/cooldown/clear", s.requireSession(s.clearCooldown))
	s.mux.HandleFunc("POST /ui/accounts/{uid}/credits", s.requireSession(s.refreshCredits))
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

func (s *Server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.currentSession(r); !ok {
			http.Redirect(w, r, "/ui/signin", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// ---- handlers ---------------------------------------------------------

type page struct {
	Title    string
	CSRF     string
	Error    string
	Version  string
	Counts   pool.Counts
	Accounts []pool.Status
	Waiting  bool
	Added    bool
	UID      string
	AuthURL  string
	State    string
}

func (s *Server) render(w http.ResponseWriter, name string, data page) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("ERR: [ui] template %s: %v", name, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) signinForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); ok {
		http.Redirect(w, r, "/ui", http.StatusSeeOther)
		return
	}
	s.render(w, "signin", page{Title: "Sign in"})
}

func (s *Server) signinSubmit(w http.ResponseWriter, r *http.Request) {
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
	if !config.VerifyPassword(s.opts.PasswordHash, r.PostFormValue("password")) {
		s.noteSigninFailure(ip)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		var buf bytes.Buffer
		if err := s.tmpl.ExecuteTemplate(&buf, "signin", page{Title: "Sign in", Error: "Wrong password."}); err == nil {
			_, _ = buf.WriteTo(w)
		}
		return
	}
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
	http.Redirect(w, r, "/ui", http.StatusSeeOther)
}

func (s *Server) signout(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/ui/signin", http.StatusSeeOther)
}

func (s *Server) accounts(w http.ResponseWriter, r *http.Request) {
	sess, _ := s.currentSession(r)
	s.render(w, "accounts", page{
		Title:    "Accounts",
		CSRF:     sess.csrf,
		Counts:   s.opts.Pool.Counts(),
		Accounts: s.opts.Pool.Snapshot(),
	})
}

func (s *Server) disable(w http.ResponseWriter, r *http.Request) { s.accountAction(w, r, "disable") }
func (s *Server) enable(w http.ResponseWriter, r *http.Request)  { s.accountAction(w, r, "enable") }
func (s *Server) clearCooldown(w http.ResponseWriter, r *http.Request) {
	s.accountAction(w, r, "cooldown/clear")
}

func (s *Server) accountAction(w http.ResponseWriter, r *http.Request, action string) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	uid := r.PathValue("uid")
	if uid == "" {
		http.Error(w, "missing uid", http.StatusBadRequest)
		return
	}
	switch action {
	case "disable":
		s.opts.Pool.Disable(uid, true, "disabled from the web UI")
	case "enable":
		s.opts.Pool.Enable(uid)
	case "cooldown/clear":
		s.opts.Pool.ClearCooldown(uid)
	}
	if r.Header.Get("HX-Request") == "true" {
		sess, _ := s.currentSession(r)
		s.render(w, "accounts_table", page{
			CSRF:     sess.csrf,
			Counts:   s.opts.Pool.Counts(),
			Accounts: s.opts.Pool.Snapshot(),
		})
		return
	}
	http.Redirect(w, r, "/ui", http.StatusSeeOther)
}

func (s *Server) checkCSRF(r *http.Request) bool {
	sess, ok := s.currentSession(r)
	if !ok {
		return false
	}
	if err := r.ParseForm(); err != nil {
		return false
	}
	return hmac.Equal([]byte(sess.csrf), []byte(r.PostFormValue("csrf")))
}

// ---- template helpers -------------------------------------------------

func formatCredits(v int64) string {
	switch {
	case v >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(v)/1_000_000)
	case v >= 1_000:
		return fmt.Sprintf("%.1fk", float64(v)/1_000)
	default:
		return strconv.FormatInt(v, 10)
	}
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

func statusClass(st pool.Status) string {
	switch {
	case st.Disabled || st.ManualDisabled:
		return "badge-error"
	case st.Cooling:
		return "badge-warning"
	default:
		return "badge-success"
	}
}

func statusLabel(st pool.Status) string {
	switch {
	case st.ManualDisabled:
		return "disabled"
	case st.Disabled:
		return "disabled"
	case st.Cooling:
		return "cooling"
	default:
		return "ready"
	}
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
