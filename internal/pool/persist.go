package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

type stateFile struct {
	Accounts map[string]stateEntry `json:"accounts"`
}

type stateEntry struct {
	Credits       int64  `json:"credits"`
	Priority      int    `json:"priority,omitempty"`
	LastUsed      int64  `json:"last_used,omitempty"`
	CoolingUntil  int64  `json:"cooling_until,omitempty"`
	BreakerUntil  int64  `json:"breaker_until,omitempty"`
	Disabled      bool   `json:"disabled,omitempty"`
	ManualDisable bool   `json:"manual_disabled,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Success       int64  `json:"success,omitempty"`
	Errors        int64  `json:"errors,omitempty"`
	AuthFails     int    `json:"auth_fails,omitempty"`
}

// LoadState restores runtime state. A missing file is not an error; a corrupt
// one is, because silently starting cold would hammer accounts that are still
// cooling down upstream.
func (p *Pool) LoadState(path string) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var st stateFile
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for uid, se := range st.Accounts {
		e, ok := p.byUID[uid]
		if !ok {
			continue
		}
		e.credits = se.Credits
		e.priority = se.Priority
		e.lastUsed = fromUnix(se.LastUsed)
		e.coolingUntil = fromUnix(se.CoolingUntil)
		e.breakerUntil = fromUnix(se.BreakerUntil)
		e.disabled = se.Disabled
		e.manualDisabled = se.ManualDisable
		e.reason = se.Reason
		e.success = se.Success
		e.errors = se.Errors
		e.authFails = se.AuthFails
	}
	return nil
}

// SaveState writes the pool atomically.
func (p *Pool) SaveState(path string) error {
	p.mu.RLock()
	st := stateFile{Accounts: make(map[string]stateEntry, len(p.byUID))}
	for uid, e := range p.byUID {
		st.Accounts[uid] = stateEntry{
			Credits:       e.credits,
			Priority:      e.priority,
			LastUsed:      toUnix(e.lastUsed),
			CoolingUntil:  toUnix(e.coolingUntil),
			BreakerUntil:  toUnix(e.breakerUntil),
			Disabled:      e.disabled,
			ManualDisable: e.manualDisabled,
			Reason:        e.reason,
			Success:       e.success,
			Errors:        e.errors,
			AuthFails:     e.authFails,
		}
	}
	p.mu.RUnlock()

	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	// A fixed temp name races the periodic save against the shutdown save.
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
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
	return os.Rename(name, path)
}

func toUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0)
}
