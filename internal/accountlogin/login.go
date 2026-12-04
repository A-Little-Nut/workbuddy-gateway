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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
	data, err := s.do(req)
	if err != nil {
		return "", "", fmt.Errorf("auth state: %w", err)
	}
	var out struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", "", fmt.Errorf("auth state parse: %w", err)
	}
	if out.State == "" || out.AuthURL == "" {
		return "", "", errors.New("auth state: missing state or authUrl")
	}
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
	data, err := s.do(req)
	if err != nil {
		var se *statusError
		if errors.As(err, &se) {
			// A business "code != 0" comes back with HTTP 200 and means the
			// browser has not finished yet. A real 4xx is a failure: reporting
			// it as pending would leave the page polling for fifteen minutes.
			if se.status < 400 {
				return Result{}, ErrPending
			}
		}
		return Result{}, err
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(data, &tok); err != nil || tok.AccessToken == "" {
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
		if raw, err := s.do(acctReq); err == nil {
			var a struct {
				UID          string `json:"uid"`
				EnterpriseID string `json:"enterpriseId"`
				Nickname     string `json:"nickname"`
			}
			if json.Unmarshal(raw, &a) == nil {
				res.UID, res.Nickname, res.EnterpriseID = a.UID, a.Nickname, a.EnterpriseID
			}
		}
	}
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

// do unwraps the {code,msg,data} envelope.
func (s *Service) do(req *http.Request) (json.RawMessage, error) {
	resp, err := s.client().HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, &statusError{status: resp.StatusCode, body: string(raw)}
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse failed: %w", err)
	}
	if env.Code != 0 {
		return nil, &statusError{status: resp.StatusCode,
			body: fmt.Sprintf("code=%d msg=%s", env.Code, env.Msg)}
	}
	return env.Data, nil
}
