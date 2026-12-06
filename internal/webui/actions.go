package webui

import (
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/a-h/templ"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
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

func accountDisplayName(st pool.Status) string {
	if st.Nickname != "" {
		return st.Nickname
	}
	return st.UID
}

// deleteAccount removes an account credential file from AuthDir, syncs the
// pool, and triggers model cache invalidation/refresh.
func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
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
	acct := s.accountByUID(uid)
	switch {
	case s.opts.AuthDir == "":
		notice = "未配置账号目录，无法删除凭据文件。"
	case acct == nil || acct.Path == "":
		notice = "找不到这个账号的凭据文件，无法删除。"
	default:
		baseAbs, baseErr := filepath.Abs(s.opts.AuthDir)
		fileAbs, fileErr := filepath.Abs(acct.Path)
		rel, relErr := filepath.Rel(baseAbs, fileAbs)
		if baseErr != nil || fileErr != nil || relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			notice = "账号凭据路径超出账号目录范围，拒绝删除。"
		} else if err := os.Remove(fileAbs); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("WARN: [ui] delete account uid=%s: %v", uid, err)
			notice = "删除账号失败：" + err.Error()
		} else {
			s.syncPool()
			s.notifyAccountsChanged()
		}
	}
	if wantsDatastar(r) {
		toast := "账号已删除。"
		if notice != "" {
			toast = "删除失败：" + notice
		}
		s.patchAccountsWithToast(w, r, notice, toast)
		return
	}
	if notice != "" {
		http.Error(w, notice, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/ui/accounts", http.StatusSeeOther)
}

// The four values the status fragments branch on. They are the registry's
// statuses spelled once here so a template never invents a fifth.
const (
	loginPending = string(accountlogin.StatusPending)
	loginAdded   = string(accountlogin.StatusAdded)
	loginFailed  = string(accountlogin.StatusFailed)
	loginExpired = string(accountlogin.StatusExpired)
)

// loginExpiredMsg is the single wording for a state this process cannot explain
// any more: a restarted server, a stale tab, a truncated URL, or a sign-in
// nobody finished in time. "Expired" and "unknown" are the same thing to the
// operator, and neither is a failure.
const loginExpiredMsg = "这次登录已过期，请重新开始。"

// statusPageParam marks a poll sent by the fallback login-wait page. The dialog
// and that page share the status URL, but the fragment each expects is worded
// differently, so the request says which one it is.
const statusPageParam = "page"

// statusPollURL is the interval target of the fallback page's status slot.
func (d page) statusPollURL() string {
	return "/ui/accounts/new/" + d.State + "/status?" + statusPageParam + "=1"
}

// loginPollTimeout bounds how long the server keeps asking upstream for the
// token of one sign-in. The answer then stays readable for
// accountlogin.DefaultKeep, so a dialog that was hidden behind another tab
// still finds "added" when it comes back.
const loginPollTimeout = 15 * time.Minute

// loginStatus projects one registry answer onto the page fields. It is the only
// place that maps a state to what the UI shows, so the dialog, the fallback page
// and their status endpoints cannot drift apart.
func (s *Server) loginStatus(state string) page {
	snap := s.signIns.Snapshot(state)
	d := page{State: state, AuthURL: snap.AuthURL, Realm: snap.Realm}
	switch snap.Status {
	case accountlogin.StatusAdded:
		d.LoginStatus = loginAdded
		d.UID = snap.UID
	case accountlogin.StatusFailed:
		d.LoginStatus = loginFailed
		d.Error = snap.Reason
	case accountlogin.StatusExpired:
		d.LoginStatus = loginExpired
		d.Error = loginExpiredMsg
	default:
		d.LoginStatus = loginPending
		d.Waiting = true
	}
	if d.Realm != auth.RealmGlobal {
		d.Realm = auth.RealmCN
	}
	return d
}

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
//
// The form may carry a state. A resent POST, a second tab or a "重新开始" that
// comes back with the same state must resume that sign-in: the registry starts
// one poll loop per state, and upstream is not asked for a second state.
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
	// Resume before starting: a state this server already tracks is answered
	// from the registry, and Begin would refuse to start a second loop anyway.
	if state := strings.TrimSpace(r.PostFormValue("state")); state != "" {
		if snap := s.signIns.Snapshot(state); snap.Known() {
			d := s.loginStatus(state)
			d.CSRF = sess.csrf
			if wantsDatastar(r) {
				frag, err := fragment(AddAccountStep2(d))
				if err != nil {
					log.Printf("ERR: [ui] render AddAccountStep2: %v", err)
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
				newSSE(w).mergeFragments("#add-account-panel", "inner", frag)
				return
			}
			http.Redirect(w, r, "/ui/accounts/new/"+state, http.StatusSeeOther)
			return
		}
	}
	state, authURL, err := s.opts.Login.Start(r.Context(), realm)
	if err != nil {
		fail("无法开始登录：" + err.Error())
		return
	}
	// Begin stores the state and starts its one poll loop. The loop lives on
	// the server, not in the browser tab: a closed dialog, a reload or a tab
	// that never ran the timer must not lose a sign-in the operator already
	// approved.
	snap := s.signIns.Begin(state, realm, authURL)
	if wantsDatastar(r) {
		frag, err := fragment(AddAccountStep2(page{
			CSRF: sess.csrf, Realm: realm, State: state, AuthURL: snap.AuthURL,
			LoginStatus: loginPending}))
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

// addAccountWait is the fallback page for a plain browser GET. A state this
// process does not know (restart, old bookmark) starts a new sign-in instead of
// rendering a dead page.
func (s *Server) addAccountWait(w http.ResponseWriter, r *http.Request) {
	state := r.PathValue("state")
	if !s.signIns.Snapshot(state).Known() {
		http.Redirect(w, r, "/ui/accounts/new", http.StatusSeeOther)
		return
	}
	sess, _ := s.currentSession(r)
	d := s.loginStatus(state)
	d.Title = "Sign in an account"
	d.CSRF = sess.csrf
	renderPage(w, r, LoginWaitPage(d))
}

// addAccountStatus is the polling endpoint. It only reads: the upstream poll and
// the credential write happen on the server-side loop, so ten tabs polling this
// URL cannot produce a second Save.
func (s *Server) addAccountStatus(w http.ResponseWriter, r *http.Request) {
	s.renderLoginStatus(w, r, s.loginStatus(r.PathValue("state")))
}

// renderLoginStatus answers the polling endpoint. The add-account dialog and
// the fallback page poll the same URL but word the status differently, so the
// fallback page appends statusPageParam and gets its own component; everything
// else (the dialog) gets the dialog's. A non-Datastar caller — a direct fetch
// of the URL — gets the plain fallback fragment.
func (s *Server) renderLoginStatus(w http.ResponseWriter, r *http.Request, d page) {
	if !wantsDatastar(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		renderComponent(w, r, LoginStatus(d))
		return
	}
	sse := newSSE(w)
	if d.LoginStatus == loginAdded {
		// The credential is on disk and the pool was synced by the loop. Patch
		// what the operator is looking at *before* the status fragment closes
		// the dialog, so closing it never reveals a stale table.
		sess, _ := s.currentSession(r)
		accounts := s.opts.Pool.Snapshot()
		data := page{
			CSRF: sess.csrf, Accounts: accounts, Counts: s.opts.Pool.Counts(),
			Overview: overviewOf(accounts),
		}
		for _, patch := range []struct {
			selector string
			render   func(page) templ.Component
		}{
			{"#accounts-kpis", AccountsKPIs},
			{"#accounts-table", AccountsTable},
		} {
			frag, err := fragment(patch.render(data))
			if err != nil {
				log.Printf("ERR: [ui] render %s patch: %v", patch.selector, err)
				return
			}
			sse.mergeFragments(patch.selector, "outer", frag)
		}
	}
	status := AddLoginStatus(d)
	if r.URL.Query().Get(statusPageParam) == "1" {
		status = LoginStatus(d)
	}
	frag, err := fragment(status)
	if err != nil {
		log.Printf("ERR: [ui] render login status: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sse.mergeFragments("#add-login-status", "outer", frag)
}

// refreshCredits fills in the balance of an account that just signed in. The
// sampler only wakes every few minutes, so a new row would read zero until it
// does even though the account has credits.
func (s *Server) loadCredits(uid string) {
	if s.opts.Upstream == nil || s.opts.Pool == nil || uid == "" {
		return
	}
	accounts, _ := auth.LoadDir(s.opts.AuthDir)
	for _, a := range accounts {
		if a.UID != uid {
			continue
		}
		c, err := s.opts.Upstream.Credits(a)
		if err != nil {
			log.Printf("WARN: [ui] credits uid=%s failed: %v", accountlogin.ShortState(uid), err)
			return
		}
		s.opts.Pool.SetCredits(uid, c)
		log.Printf("INFO: [ui] credits uid=%s = %d", accountlogin.ShortState(uid), c)
		return
	}
}

// syncPool re-reads the auth directory so a credential written a moment ago
// shows up in the table immediately instead of after the watcher's next tick.
// An unreadable directory is skipped for the same reason pool.Watch skips it:
// syncing an empty list would wipe cooldowns and credit figures.
func (s *Server) syncPool() {
	if s.opts.Pool == nil {
		return
	}
	accounts, errs := auth.LoadDir(s.opts.AuthDir)
	for _, err := range errs {
		if errors.Is(err, auth.ErrDirUnreadable) {
			log.Printf("WARN: [ui] auth dir unreadable, pool not synced: %v", err)
			return
		}
	}
	s.opts.Pool.Sync(accounts)
}
