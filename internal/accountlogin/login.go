// Package accountlogin implements the device-code sign-in that adds an account:
// ask for a state and authorisation URL, then poll until the browser side is
// done and the token arrives.
package accountlogin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// ErrPending means the browser side has not finished yet.
var ErrPending = errors.New("login pending")

// Service talks to the account endpoints.
type Service struct {
	Client *upstream.Client
	// BaseURL overrides the per-realm default (tests).
	BaseURL map[string]string

	// jarOnce/jar hold the cookies of the sign-in conversation. The upstream
	// sets session cookies on the state call; replaying them on the token call
	// keeps Start and Poll talking to it as one client, whatever the upstream
	// binds the state to. The jar belongs to this service and is never attached
	// to the shared upstream client, so API traffic cannot pick up a login
	// cookie.
	jarOnce sync.Once
	jar     http.CookieJar
}

func (s *Service) base(realm string) string {
	if s.BaseURL != nil {
		if v := s.BaseURL[realm]; v != "" {
			return v
		}
	}
	if realm == auth.RealmGlobal {
		return "https://www.workbuddy.ai"
	}
	return "https://copilot.tencent.com"
}

func (s *Service) client() *upstream.Client {
	if s.Client != nil {
		return s.Client
	}
	return upstream.New()
}

// httpClient returns the client the sign-in calls go through. It is the
// upstream client's transport with the sign-in cookie jar attached; copying
// the struct keeps the shared client (used for chat and billing) cookie-free.
func (s *Service) httpClient() *http.Client {
	s.jarOnce.Do(func() {
		jar, err := cookiejar.New(nil)
		if err != nil {
			// cookiejar.New only fails on a nil PSL, which never happens here.
			log.Printf("WARN: [login] cookie jar unavailable: %v", err)
			return
		}
		s.jar = jar
	})
	c := *s.client().HTTP
	c.Jar = s.jar
	return &c
}

// ShortState is the state prefix a log line carries: enough to match a sign-in
// against the browser tab, short enough to keep the log readable.
func ShortState(state string) string {
	if len(state) > 8 {
		return state[:8]
	}
	return state
}

// Start returns the state to poll and the URL the user must open.
func (s *Service) Start(ctx context.Context, realm string) (state, authURL string, err error) {
	c := s.client()
	acct := &auth.Account{RealmName: realm}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.base(realm)+"/v2/plugin/auth/state?platform=CLI", bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", "", err
	}
	c.CommonHeaders(req, acct)
	rep := s.call(req)
	if rep.err != nil {
		log.Printf("WARN: [login] start realm=%s http=%d code=%d: %v", realm, rep.status, rep.code, rep.err)
		return "", "", fmt.Errorf("auth state: %w", rep.err)
	}
	var out struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(rep.data, &out); err != nil {
		return "", "", fmt.Errorf("auth state parse: %w", err)
	}
	if out.State == "" || out.AuthURL == "" {
		return "", "", errors.New("auth state: missing state or authUrl")
	}
	log.Printf("INFO: [login] start realm=%s state=%s auth-url=%.60s", realm, ShortState(out.State), out.AuthURL)
	return out.State, out.AuthURL, nil
}

// Result is a completed sign-in.
type Result struct {
	UID          string
	Nickname     string
	EnterpriseID string
	Realm        string
	Domain       string
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
}

// Poll checks once. ErrPending means "not finished yet"; any other error is a
// real failure.
func (s *Service) Poll(ctx context.Context, realm, state string) (Result, error) {
	c := s.client()
	acct := &auth.Account{RealmName: realm}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.base(realm)+"/v2/plugin/auth/token?state="+url.QueryEscape(state), nil)
	if err != nil {
		return Result{}, err
	}
	c.CommonHeaders(req, acct)
	rep := s.call(req)
	// One line per attempt: the state prefix ties it to the browser tab, and
	// the HTTP status plus the business code say whether the browser side is
	// still pending or the call itself broke.
	log.Printf("INFO: [login] poll state=%s realm=%s http=%d code=%d msg=%q err=%v",
		ShortState(state), realm, rep.status, rep.code, rep.msg, rep.err)
	switch {
	case rep.err != nil:
		// A 4xx/5xx or a transport error is a real failure: reporting it as
		// pending would leave the page polling for fifteen minutes.
		if rep.status >= 400 {
			return Result{}, &statusError{status: rep.status, body: rep.err.Error()}
		}
		return Result{}, rep.err
	case rep.code != 0:
		// The upstream answers a second-sign-in-still-pending call with HTTP
		// 200 and a non-zero business code.
		return Result{}, ErrPending
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(rep.data, &tok); err != nil || tok.AccessToken == "" {
		log.Printf("WARN: [login] poll state=%s: code=0 but no accessToken in %d bytes", ShortState(state), len(rep.data))
		return Result{}, ErrPending
	}
	res := Result{
		Realm: realm, Domain: tok.Domain,
		AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken,
	}
	if tok.ExpiresIn > 0 {
		res.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	// Nickname and uid are a separate call; a failure there is not fatal, the
	// uid falls back to the file name.
	acctReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.base(realm)+"/v2/plugin/login/account?state="+url.QueryEscape(state), nil)
	if err == nil {
		c.CommonHeaders(acctReq, acct)
		acctReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		acctRep := s.call(acctReq)
		if acctRep.err != nil {
			log.Printf("WARN: [login] account info state=%s http=%d code=%d: %v",
				ShortState(state), acctRep.status, acctRep.code, acctRep.err)
		} else {
			var a struct {
				UID          string `json:"uid"`
				EnterpriseID string `json:"enterpriseId"`
				Nickname     string `json:"nickname"`
			}
			if json.Unmarshal(acctRep.data, &a) == nil {
				res.UID, res.Nickname, res.EnterpriseID = a.UID, a.Nickname, a.EnterpriseID
			} else {
				log.Printf("WARN: [login] account info state=%s: parse failed", ShortState(state))
			}
		}
	}
	if res.UID == "" {
		log.Printf("WARN: [login] token state=%s came back without a uid; Save falls back to a timestamped file name",
			ShortState(state))
	}
	log.Printf("INFO: [login] authorized state=%s uid=%q nickname=%q domain=%q", ShortState(state), res.UID, res.Nickname, res.Domain)
	return res, nil
}

// Save writes the credential file the pool watches.
func Save(dir string, r Result) (string, error) {
	// The uid comes from the upstream response; never let it escape the
	// directory or name a file outside it.
	name := strings.TrimSpace(filepath.Base(r.UID))
	if name == "" {
		name = fmt.Sprintf("account-%d", time.Now().Unix())
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("auth: refusing suspicious uid %q", r.UID)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	// Same document the panel and login.sh write: nested, camelCase. Writing a
	// different shape here would leave two formats in one directory.
	payload := map[string]any{
		"account": map[string]any{
			"uid":          name,
			"enterpriseId": r.EnterpriseID,
			"nickname":     r.Nickname,
		},
		"auth": map[string]any{
			"accessToken":  r.AccessToken,
			"refreshToken": r.RefreshToken,
			"expiresAt":    r.ExpiresAt,
			"domain":       r.Domain,
			"realm":        r.Realm,
		},
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name+".json")
	tmp, err := os.CreateTemp(dir, name+".*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmpName, path)
}

type statusError struct {
	status int
	body   string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("upstream status %d: %s", e.status, e.body)
}

// reply is one unwrapped upstream answer: the HTTP status and the business
// code stay separate so the caller can log them and tell "still pending" (HTTP
// 200, code != 0) from "the call broke" (transport error, 4xx/5xx).
type reply struct {
	status int
	code   int
	msg    string
	data   json.RawMessage
	err    error
}

// call performs one request and unwraps the {code,msg,data} envelope.
func (s *Service) call(req *http.Request) reply {
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return reply{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return reply{status: resp.StatusCode, err: fmt.Errorf("read body: %w", err)}
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode >= 400 {
			return reply{status: resp.StatusCode, err: fmt.Errorf("upstream status %d: %s", resp.StatusCode, string(raw))}
		}
		return reply{status: resp.StatusCode, err: fmt.Errorf("parse failed: %w", err)}
	}
	rep := reply{status: resp.StatusCode, code: env.Code, msg: env.Msg, data: env.Data}
	if resp.StatusCode >= 400 {
		rep.err = fmt.Errorf("upstream status %d: %s", resp.StatusCode, string(raw))
	}
	return rep
}
