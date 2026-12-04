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
	if s.opts.Upstream == nil || uid == "" {
		http.Error(w, "credits refresh unavailable", http.StatusServiceUnavailable)
		return
	}
	if acct := s.accountByUID(uid); acct != nil {
		credits, err := s.opts.Upstream.Credits(acct)
		if err != nil {
			log.Printf("WARN: [ui] credits uid=%s: %v", uid, err)
		} else {
			s.opts.Pool.SetCredits(uid, credits)
		}
	}
	if r.Header.Get("HX-Request") == "true" {
		sess, _ := s.currentSession(r)
		s.render(w, "accounts_table", page{
			CSRF: sess.csrf, Counts: s.opts.Pool.Counts(), Accounts: s.opts.Pool.Snapshot(),
		})
		return
	}
	http.Redirect(w, r, "/ui", http.StatusSeeOther)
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
	if s.opts.Upstream != nil {
		for _, acct := range s.loadAccounts() {
			if credits, err := s.opts.Upstream.Credits(acct); err != nil {
				log.Printf("WARN: [ui] credits uid=%s: %v", acct.UID, err)
			} else {
				s.opts.Pool.SetCredits(acct.UID, credits)
			}
			if r.Context().Err() != nil {
				break
			}
		}
	}
	if r.Header.Get("HX-Request") == "true" {
		sess, _ := s.currentSession(r)
		s.render(w, "accounts_table", page{
			CSRF: sess.csrf, Counts: s.opts.Pool.Counts(), Accounts: s.opts.Pool.Snapshot(),
		})
		return
	}
	http.Redirect(w, r, "/ui", http.StatusSeeOther)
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

func (s *Server) loginStore() *sync.Map { return s.logins }

func (s *Server) addAccountForm(w http.ResponseWriter, r *http.Request) {
	sess, _ := s.currentSession(r)
	s.render(w, "add_account", page{Title: "Add account", CSRF: sess.csrf})
}

func (s *Server) addAccountStart(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	if s.opts.Login == nil {
		http.Error(w, "sign-in unavailable", http.StatusServiceUnavailable)
		return
	}
	realm := r.PostFormValue("realm")
	if realm != auth.RealmGlobal {
		realm = auth.RealmCN
	}
	state, authURL, err := s.opts.Login.Start(r.Context(), realm)
	if err != nil {
		sess, _ := s.currentSession(r)
		s.render(w, "add_account", page{Title: "Add account", CSRF: sess.csrf,
			Error: "Could not start sign-in: " + err.Error()})
		return
	}
	s.loginStore().Store(state, &pendingLogin{realm: realm, authURL: authURL, started: s.now()})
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
	s.render(w, "login_wait", page{Title: "Sign in an account", CSRF: sess.csrf,
		AuthURL: p.authURL, State: state})
}

func (s *Server) addAccountStatus(w http.ResponseWriter, r *http.Request) {
	state := r.PathValue("state")
	p := s.lookupLogin(state)
	if p == nil {
		s.render(w, "login_status", page{Error: "This sign-in expired. Start again."})
		return
	}
	// htmx polls every two seconds; two overlapping polls or two browser tabs
	// would otherwise Poll and Save twice, racing on the same file.
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done {
		res, err := s.opts.Login.Poll(r.Context(), p.realm, state)
		switch {
		case errors.Is(err, accountlogin.ErrPending):
			s.render(w, "login_status", page{Waiting: true, AuthURL: p.authURL})
			return
		case err != nil:
			p.err = err
			p.done = true
			s.render(w, "login_status", page{Error: err.Error()})
			return
		default:
			if _, err := accountlogin.Save(s.opts.AuthDir, res); err != nil {
				p.err = err
				p.done = true
				s.render(w, "login_status", page{Error: "Could not save credential: " + err.Error()})
				return
			}
			p.done = true
			p.result = res
		}
	}
	s.render(w, "login_status", page{Added: true, UID: p.result.UID})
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
