// Package auth holds account credentials and their on-disk representation.
//
// One account is one JSON file in the auth directory. Two shapes are accepted
// because both exist in the wild: a flat object written by hand or by the CLI,
// and the plugin's nested object where the token lives under "auth". Unknown
// fields are ignored so that files written by the previous gateway keep
// working.
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Realm values.
const (
	RealmCN     = "cn"
	RealmGlobal = "global"
)

// Account is one normalised credential.
type Account struct {
	mu           sync.RWMutex
	UID          string
	Nickname     string
	RealmName    string // explicit realm, may be empty
	Domain       string
	EnterpriseID string
	ProxyName    string
	AccessToken  string
	RefreshToken string
	DeviceToken  string
	ExpiresAt    int64 // unix seconds
	Weight       float64
	SkipTasks    bool
	Path         string // source file, empty for a not-yet-saved account
}

// IsGlobal reports whether the account belongs to the international realm.
func (a *Account) IsGlobal() bool { return a.Realm() == RealmGlobal }

// DomainValue is the account's upstream domain, empty when unknown.
func (a *Account) DomainValue() string { return a.Domain }

// AccessTokenValue is a lock-protected snapshot: token refreshes rewrite the
// field while requests read it.
func (a *Account) AccessTokenValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.AccessToken
}

// SetAccessToken updates the token under the lock.
func (a *Account) SetAccessToken(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.AccessToken = token
}

// RefreshTokenValue is a lock-protected snapshot of the refresh token.
func (a *Account) RefreshTokenValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.RefreshToken
}

// ApplyRefresh writes a rotated token bundle under the lock.
func (a *Account) ApplyRefresh(access, refresh, domain string, expiresAt int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if access != "" {
		a.AccessToken = access
	}
	if refresh != "" {
		a.RefreshToken = refresh
	}
	if domain != "" {
		a.Domain = domain
	}
	if expiresAt > 0 {
		a.ExpiresAt = expiresAt
	}
}

// Realm returns the account realm, falling back to the domain suffix and then
// to CN so that callers never see an empty value.
func (a *Account) Realm() string {
	if a.RealmName != "" {
		return a.RealmName
	}
	if strings.HasSuffix(a.Domain, "workbuddy.ai") {
		return RealmGlobal
	}
	return RealmCN
}

// PickWeight is the manual multiplier applied after the pool's own weighting.
// Unset (0) means 1, and the value is clamped so a typo cannot starve an
// account forever.
func (a *Account) PickWeight() float64 {
	switch {
	case a.Weight <= 0:
		return 1
	case a.Weight < 0.1:
		return 0.1
	case a.Weight > 100:
		return 100
	default:
		return a.Weight
	}
}

// wire is the union of both file shapes.
type wire struct {
	// flat
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	ExpiresAt    int64   `json:"expires_at"`
	Domain       string  `json:"domain"`
	Realm        string  `json:"realm"`
	UID          string  `json:"uid"`
	Nickname     string  `json:"nickname"`
	DeviceToken  string  `json:"device_token"`
	Weight       float64 `json:"weight"`
	SkipTasks    bool    `json:"skip_tasks"`
	// nested
	Auth *wireNested `json:"auth"`
}

type wireNested struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    int64  `json:"expires_at"`
	Domain       string `json:"domain"`
	Realm        string `json:"realm"`
	UID          string `json:"uid"`
	Nickname     string `json:"nickname"`
}

// Parse normalises one credential file. path is recorded for later writes.
func Parse(data []byte, path string) (*Account, error) {
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
	}
	a := &Account{
		UID: w.UID, Nickname: w.Nickname, RealmName: w.Realm, Domain: w.Domain,
		AccessToken: w.AccessToken, RefreshToken: w.RefreshToken,
		DeviceToken: w.DeviceToken, ExpiresAt: w.ExpiresAt,
		Weight: w.Weight, SkipTasks: w.SkipTasks, Path: path,
	}
	if w.Auth != nil {
		// Nested shape wins on the fields it carries; everything else falls back.
		fill(&a.AccessToken, w.Auth.AccessToken)
		fill(&a.RefreshToken, w.Auth.RefreshToken)
		fill(&a.Domain, w.Auth.Domain)
		fill(&a.RealmName, w.Auth.Realm)
		fill(&a.UID, w.Auth.UID)
		fill(&a.Nickname, w.Auth.Nickname)
		if a.ExpiresAt == 0 {
			a.ExpiresAt = w.Auth.ExpiresAt
		}
	}
	if a.AccessToken == "" {
		return nil, fmt.Errorf("%s: missing access_token", filepath.Base(path))
	}
	if a.UID == "" {
		// The file name is the last resort: accounts must be addressable.
		a.UID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return a, nil
}

func fill(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

// LoadDir reads every *.json file in dir. Broken files are reported but do not
// abort the load: one bad credential must not take the pool down.
func LoadDir(dir string) ([]*Account, []error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, []error{err}
	}
	var (
		out  []*Account
		errs []error
	)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".json") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		a, err := Parse(raw, path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, a)
	}
	return out, errs
}

// Save writes the account back to its path atomically. Empty Path means the
// account has no file yet, which is a programming error.
func (a *Account) Save() error {
	if a.Path == "" {
		return errors.New("auth: account has no file path")
	}
	payload := map[string]any{
		"uid":           a.UID,
		"nickname":      a.Nickname,
		"realm":         a.Realm(),
		"domain":        a.Domain,
		"access_token":  a.AccessToken,
		"refresh_token": a.RefreshToken,
		"expires_at":    a.ExpiresAt,
	}
	if a.DeviceToken != "" {
		payload["device_token"] = a.DeviceToken
	}
	if a.Weight != 0 {
		payload["weight"] = a.Weight
	}
	if a.SkipTasks {
		payload["skip_tasks"] = true
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := a.Path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.Path)
}
