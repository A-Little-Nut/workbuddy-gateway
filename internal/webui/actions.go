package webui

import (
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

// refreshCredits asks upstream for one account's balance and records it.
func (s *Server) refreshCredits(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	uid := r.PathValue("uid")
	if _, ok := s.accountStatus(uid); !ok {
		http.NotFound(w, r)
		return
	}
	acct := s.accountByUID(uid)
	notice := ""
	switch {
	case s.opts.Upstream == nil:
		notice = "积分刷新未接入：服务端没有配置上游客户端。"
	case acct == nil:
		notice = "找不到这个账号的凭据文件，无法刷新积分。"
	default:
		if credits, err := s.opts.Upstream.Credits(acct); err != nil {
			log.Printf("WARN: [ui] credits uid=%s: %v", uid, err)
			notice = "刷新积分失败：" + err.Error()
		} else {
			s.opts.Pool.SetCredits(uid, credits)
		}
	}
	if wantsDatastar(r) {
		s.patchAccounts(w, r, notice)
		return
	}
	http.Redirect(w, r, "/ui/accounts", http.StatusSeeOther)
}

// accountByUID resolves the credentials behind a pool entry. The pool only
// exposes status rows, so the auth directory is re-read: it is small and this
// runs on a click, not per request.
func (s *Server) accountByUID(uid string) *auth.Account {
	accounts, _ := auth.LoadDir(s.opts.AuthDir)
	for _, a := range accounts {
		if a.UID == uid {
			return a
		}
	}
	return nil
}

// refreshAllCredits refreshes every account in sequence. Sequential on purpose:
// a burst of billing calls from one host is exactly the pattern rate limits
// look for.
func (s *Server) refreshAllCredits(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	notice := ""
	if s.opts.Upstream == nil {
		notice = "积分刷新未接入：服务端没有配置上游客户端。"
	} else {
		for _, acct := range s.loadAccounts() {
			if credits, err := s.opts.Upstream.Credits(acct); err != nil {
				log.Printf("WARN: [ui] credits uid=%s: %v", acct.UID, err)
				notice = "部分账号积分刷新失败：" + err.Error()
			} else {
				s.opts.Pool.SetCredits(acct.UID, credits)
			}
			if r.Context().Err() != nil {
				break
			}
		}
	}
	if wantsDatastar(r) {
		s.patchAccounts(w, r, notice)
		return
	}
	http.Redirect(w, r, "/ui/accounts", http.StatusSeeOther)
}

func (s *Server) loadAccounts() []*auth.Account {
	accounts, _ := auth.LoadDir(s.opts.AuthDir)
	return accounts
}

// pendingLogin tracks sign-ins started from the browser.
type pendingLogin struct {
	mu      sync.Mutex
	realm   string
	authURL string
	started time.Time
	done    bool
	result  accountlogin.Result
	err     error
}

// statusPageParam marks a poll sent by the fallback login-wait page. The dialog
// and that page share the status URL, but the fragment each expects is worded
// differently, so the request says which one it is.
const statusPageParam = "page"

// statusPollURL is the interval target of the fallback page's status slot.
func (d page) statusPollURL() string {
	return "/ui/accounts/new/" + d.State + "/status?" + statusPageParam + "=1"
}

func (s *Server) loginStore() *sync.Map { return s.logins }

// addAccountForm serves both flows: a Datastar GET returns the first step as a
// fragment that also opens the dialog, a plain GET renders the fallback page.
// The realm query parameter preselects the region (row "re-login").
func (s *Server) addAccountForm(w http.ResponseWriter, r *http.Request) {
	sess, _ := s.currentSession(r)
	realm := r.URL.Query().Get("realm")
	if realm != auth.RealmGlobal {
		realm = auth.RealmCN
	}
	if wantsDatastar(r) {
		frag, err := fragment(AddAccountStep1Dialog(page{CSRF: sess.csrf, Realm: realm}))
		if err != nil {
			log.Printf("ERR: [ui] render AddAccountStep1Dialog: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		newSSE(w).mergeFragments("#add-account-panel", "inner", frag)
		return
	}
	renderPage(w, r, AddAccountPage(page{Title: "Add account", CSRF: sess.csrf}))
}

// addAccountStart asks the account service for a state and authorisation URL,
// then shows the second step. A failure keeps the dialog on step one with the
// reason instead of dropping the operator on an error page.
func (s *Server) addAccountStart(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	sess, _ := s.currentSession(r)
	realm := r.PostFormValue("realm")
	if realm != auth.RealmGlobal {
		realm = auth.RealmCN
	}
	fail := func(msg string) {
		if wantsDatastar(r) {
			frag, err := fragment(AddAccountStep1Dialog(
				page{CSRF: sess.csrf, Realm: realm, Error: msg}))
			if err != nil {
				log.Printf("ERR: [ui] render AddAccountStep1Dialog: %v", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			newSSE(w).mergeFragments("#add-account-panel", "inner", frag)
			return
		}
		renderPage(w, r, AddAccountPage(page{Title: "Add account", CSRF: sess.csrf, Error: msg}))
	}
	if s.opts.Login == nil {
		fail("登录流程未接入：服务端没有配置账号登录服务，无法发起扫码登录。")
		return
	}
	state, authURL, err := s.opts.Login.Start(r.Context(), realm)
	if err != nil {
		fail("无法开始登录：" + err.Error())
		return
	}
	s.loginStore().Store(state, &pendingLogin{realm: realm, authURL: authURL, started: s.now()})
	if wantsDatastar(r) {
		frag, err := fragment(AddAccountStep2(
			page{CSRF: sess.csrf, Realm: realm, State: state, AuthURL: authURL}))
		if err != nil {
			log.Printf("ERR: [ui] render AddAccountStep2: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		newSSE(w).mergeFragments("#add-account-panel", "inner", frag)
		return
	}
	http.Redirect(w, r, "/ui/accounts/new/"+state, http.StatusSeeOther)
}

func (s *Server) addAccountWait(w http.ResponseWriter, r *http.Request) {
	state := r.PathValue("state")
	p := s.lookupLogin(state)
	if p == nil {
		http.Redirect(w, r, "/ui/accounts/new", http.StatusSeeOther)
		return
	}
	sess, _ := s.currentSession(r)
	renderPage(w, r, LoginWaitPage(page{Title: "Sign in an account", CSRF: sess.csrf,
		AuthURL: p.authURL, State: state}))
}

func (s *Server) addAccountStatus(w http.ResponseWriter, r *http.Request) {
	state := r.PathValue("state")
	p := s.lookupLogin(state)
	if p == nil {
		s.renderLoginStatus(w, r, page{Error: "这次登录已过期，请重新开始。"})
		return
	}
	// Two overlapping polls or two browser tabs would otherwise Poll and Save
	// twice, racing on the same file.
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done {
		res, err := s.opts.Login.Poll(r.Context(), p.realm, state)
		switch {
		case errors.Is(err, accountlogin.ErrPending):
			s.renderLoginStatus(w, r, page{Waiting: true, AuthURL: p.authURL, State: state})
			return
		case err != nil:
			p.err = err
			p.done = true
			s.renderLoginStatus(w, r, page{Error: err.Error(), State: state})
			return
		default:
			if _, err := accountlogin.Save(s.opts.AuthDir, res); err != nil {
				p.err = err
				p.done = true
				s.renderLoginStatus(w, r, page{Error: "无法保存凭据：" + err.Error(), State: state})
				return
			}
			p.done = true
			p.result = res
		}
	}
	s.renderLoginStatus(w, r, page{Added: true, UID: p.result.UID, State: state})
}

// renderLoginStatus answers the polling endpoint. The add-account dialog and
// the fallback page poll the same URL but word the status differently, so the
// fallback page appends statusPageQuery and gets its own component; everything
// else (the dialog) gets the dialog's. A non-Datastar caller — a direct fetch
// of the URL — gets the plain fallback fragment.
func (s *Server) renderLoginStatus(w http.ResponseWriter, r *http.Request, data page) {
	if !wantsDatastar(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		renderComponent(w, r, LoginStatus(data))
		return
	}
	status := AddLoginStatus(data)
	if r.URL.Query().Get(statusPageParam) == "1" {
		status = LoginStatus(data)
	}
	frag, err := fragment(status)
	if err != nil {
		log.Printf("ERR: [ui] render login status: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sse := newSSE(w)
	sse.mergeFragments("#add-login-status", "outer", frag)
	if data.Added {
		// The new credential is on disk; the pool picks it up on its next sync.
		// Pushing the table now at least clears the stale row set.
		sess, _ := s.currentSession(r)
		table, err := fragment(AccountsTable(page{
			CSRF: sess.csrf, Counts: s.opts.Pool.Counts(), Accounts: s.opts.Pool.Snapshot(),
		}))
		if err != nil {
			log.Printf("ERR: [ui] render AccountsTable: %v", err)
			return
		}
		sse.mergeFragments("#accounts-table", "outer", table)
	}
}

func (s *Server) lookupLogin(state string) *pendingLogin {
	v, ok := s.loginStore().Load(state)
	if !ok {
		return nil
	}
	p := v.(*pendingLogin)
	if s.now().Sub(p.started) > 15*time.Minute {
		s.loginStore().Delete(state)
		return nil
	}
	return p
}
