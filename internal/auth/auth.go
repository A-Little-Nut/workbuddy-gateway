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
	"sync/atomic"
)

// ErrDirUnreadable marks a directory-level failure, which is different from a
// broken credential file: the caller must keep the accounts it already has.
var ErrDirUnreadable = errors.New("auth: directory unreadable")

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

	// raw is the document this account was parsed from, kept so Save can write
	// back without losing fields it does not understand.
	raw    map[string]json.RawMessage
	nested bool
	// saveMu serialises writes: without it a slow save holding an old snapshot
	// can land after a newer one and undo a rotation.
	saveMu sync.Mutex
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

// NicknameValue is a lock-protected snapshot of the display name.
func (a *Account) NicknameValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.Nickname
}

// ExpiresAtValue is a lock-protected snapshot of the token expiry.
func (a *Account) ExpiresAtValue() int64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ExpiresAt
}

// ApplyRefreshIfUnchanged applies a rotation only if the tokens still match the
// values the refresh call started from. Comparison and write happen under one
// lock: two concurrent refreshes must not both pass a check and then overwrite
// each other.
func (a *Account) ApplyRefreshIfUnchanged(accessBefore, refreshBefore, access, refresh, domain string, expiresAt int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Either token changing means another refresh already landed; its result is
	// the live one and this call must not undo it.
	if a.AccessToken != accessBefore || a.RefreshToken != refreshBefore {
		return false
	}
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
	return true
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
//
// The global switch lives here rather than in the upstream client so that every
// caller — headers, paths, base URLs — sees the same answer. With the switch
// off a global account must look exactly like a CN one, otherwise it sends a
// global fingerprint to the CN host, which is the clearest signal a bot could
// give.
func (a *Account) Realm() string {
	if !GlobalEnabled() {
		return RealmCN
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.RealmName != "" {
		return a.RealmName
	}
	if strings.HasSuffix(a.Domain, "workbuddy.ai") {
		return RealmGlobal
	}
	return RealmCN
}

var globalEnabled atomic.Bool

func init() { globalEnabled.Store(true) }

// SetGlobalEnabled turns realm routing on or off for the whole process.
func SetGlobalEnabled(enabled bool) { globalEnabled.Store(enabled) }

// GlobalEnabled reports the process-wide realm switch.
func GlobalEnabled() bool { return globalEnabled.Load() }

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

// Parse normalises one credential file.
//
// Two shapes and two spellings exist in the wild, and both must load:
//   - flat   {"accessToken":...}  written by login.sh
//   - flat   {"access_token":...} written by the Go login CLI
//   - nested {"auth":{"accessToken":...},"account":{"uid":...}} written by the panel
//
// The original document is kept so that Save can update it in place instead of
// rebuilding it: a rebuilt file silently drops enterpriseId, proxy, weight and
// any field a future panel version adds.
func Parse(data []byte, path string) (*Account, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
	}
	a := &Account{Path: path, raw: top}
	applyFields(a, top, false)
	if raw, ok := top["auth"]; ok {
		a.nested = true
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err == nil {
			applyFields(a, obj, true)
		}
	}
	if raw, ok := top["account"]; ok {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err == nil {
			applyFields(a, obj, true)
		}
	}
	if a.AccessToken == "" {
		return nil, fmt.Errorf("%s: missing accessToken", filepath.Base(path))
	}
	if a.UID == "" {
		// The file name is the last resort: accounts must be addressable.
		a.UID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return a, nil
}

// applyFields reads one object, accepting camelCase and snake_case. nested marks
// objects that may override an already populated field; flat values win over
// nothing, nested values win over flat ones.
func applyFields(a *Account, m map[string]json.RawMessage, nested bool) {
	setStr := func(dst *string, camel, snake string) {
		if v := pickString(m, camel, snake); v != "" || nested {
			if v != "" {
				*dst = v
			}
		}
	}
	setStr(&a.AccessToken, "accessToken", "access_token")
	setStr(&a.RefreshToken, "refreshToken", "refresh_token")
	setStr(&a.Domain, "domain", "domain")
	setStr(&a.RealmName, "realm", "realm")
	setStr(&a.UID, "uid", "uid")
	setStr(&a.Nickname, "nickname", "nickname")
	setStr(&a.EnterpriseID, "enterpriseId", "enterprise_id")
	setStr(&a.DeviceToken, "deviceToken", "device_token")
	setStr(&a.ProxyName, "proxy", "proxy")
	if v := pickInt(m, "expiresAt", "expires_at"); v != 0 {
		a.ExpiresAt = v
	}
	if v := pickFloat(m, "weight", "weight"); v != 0 {
		a.Weight = v
	}
	if v := pickBool(m, "skipTasks", "skip_tasks"); v {
		a.SkipTasks = true
	}
}

func pickString(m map[string]json.RawMessage, camel, snake string) string {
	for _, k := range []string{camel, snake} {
		if raw, ok := m[k]; ok {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				return s
			}
		}
	}
	return ""
}

func pickInt(m map[string]json.RawMessage, camel, snake string) int64 {
	for _, k := range []string{camel, snake} {
		if raw, ok := m[k]; ok {
			var v int64
			if json.Unmarshal(raw, &v) == nil {
				return v
			}
		}
	}
	return 0
}

func pickFloat(m map[string]json.RawMessage, camel, snake string) float64 {
	for _, k := range []string{camel, snake} {
		if raw, ok := m[k]; ok {
			var v float64
			if json.Unmarshal(raw, &v) == nil {
				return v
			}
		}
	}
	return 0
}

func pickBool(m map[string]json.RawMessage, camel, snake string) bool {
	for _, k := range []string{camel, snake} {
		if raw, ok := m[k]; ok {
			var v bool
			if json.Unmarshal(raw, &v) == nil {
				return v
			}
		}
	}
	return false
}

// LoadDir reads every *.json file in dir. Broken files are reported but do not
// abort the load: one bad credential must not take the pool down.
func LoadDir(dir string) ([]*Account, []error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, []error{fmt.Errorf("%w: %v", ErrDirUnreadable, err)}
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

// Save writes the account back to its path atomically, preserving the document
// it was loaded from: same shape, same key spelling, unknown fields untouched.
func (a *Account) Save() error {
	if a.Path == "" {
		return errors.New("auth: account has no file path")
	}
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	// One lock, one snapshot: reading the fields separately lets a concurrent
	// refresh change them in between and writes an access/refresh pair that
	// never existed upstream.
	a.mu.RLock()
	access := a.AccessToken
	refresh := a.RefreshToken
	domain := a.Domain
	expiresAt := a.ExpiresAt
	uid := a.UID
	enterpriseID := a.EnterpriseID
	nickname := a.Nickname
	a.mu.RUnlock()
	if access == "" {
		return fmt.Errorf("auth: save refused, empty access token (uid=%s)", uid)
	}
	doc := make(map[string]any, len(a.raw)+4)
	for k, v := range a.raw {
		var out any
		if json.Unmarshal(v, &out) == nil {
			doc[k] = out
		}
	}
	target := doc
	if a.nested {
		authObj, ok := doc["auth"].(map[string]any)
		if !ok {
			authObj = map[string]any{}
			doc["auth"] = authObj
		}
		target = authObj
	}
	camel := usesCamelCase(target)
	setStyled(target, camel, "accessToken", "access_token", access)
	if refresh != "" {
		setStyled(target, camel, "refreshToken", "refresh_token", refresh)
	}
	if domain != "" {
		setStyled(target, camel, "domain", "domain", domain)
	}
	if expiresAt > 0 {
		setStyled(target, camel, "expiresAt", "expires_at", expiresAt)
	}
	// The uid lives at the top level in flat files and under "account" when
	// nested, matching how the panel writes it.
	uidTarget := doc
	if a.nested {
		if obj, ok := doc["account"].(map[string]any); ok {
			uidTarget = obj
		}
	}
	if uid != "" {
		setStyled(uidTarget, usesCamelCase(uidTarget), "uid", "uid", uid)
	}
	if enterpriseID != "" {
		setStyled(uidTarget, usesCamelCase(uidTarget), "enterpriseId", "enterprise_id", enterpriseID)
	}
	if nickname != "" {
		setStyled(uidTarget, usesCamelCase(uidTarget), "nickname", "nickname", nickname)
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(a.Path), filepath.Base(a.Path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, a.Path)
}

// usesCamelCase reports which spelling an object already uses, defaulting to the
// panel's camelCase.
func usesCamelCase(m map[string]any) bool {
	if _, ok := m["access_token"]; ok {
		return false
	}
	return true
}

func setStyled(m map[string]any, camel bool, camelKey, snakeKey string, v any) {
	// Fields whose spelling is identical in both conventions ("uid", "domain")
	// must not be deleted after being written.
	if camelKey == snakeKey {
		m[camelKey] = v
		return
	}
	if camel {
		m[camelKey] = v
		delete(m, snakeKey)
		return
	}
	m[snakeKey] = v
	delete(m, camelKey)
}

// Snapshot returns a copy safe to hand to code that reads fields without the
// lock (header construction). The copy carries no mutex state.
func (a *Account) Snapshot() *Account {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return &Account{
		UID: a.UID, Nickname: a.Nickname, RealmName: a.RealmName,
		Domain: a.Domain, EnterpriseID: a.EnterpriseID, ProxyName: a.ProxyName,
		AccessToken: a.AccessToken, RefreshToken: a.RefreshToken,
		DeviceToken: a.DeviceToken, ExpiresAt: a.ExpiresAt,
		Weight: a.Weight, SkipTasks: a.SkipTasks, Path: a.Path,
	}
}
