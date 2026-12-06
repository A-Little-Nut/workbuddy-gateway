// Package config loads and validates the gateway configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is the on-disk configuration (config.json).
type Config struct {
	Listen    string   `json:"listen"`
	APIKey    string   `json:"api_key"`
	AuthDir   string   `json:"auth_dir"`
	StateFile string   `json:"state_file"`
	Models    []string `json:"models"`
	// CORSOrigins lists the browser origins allowed to call /v1. The default
	// is ["*"]: the API is key-authed and does not use cookies, and browser
	// clients such as DEEIX or LobeChat call it from another origin.
	CORSOrigins []string  `json:"cors_origins"`
	RateLimit   RateLimit `json:"rate_limit"`
	Prompt      Prompt    `json:"prompt"`
	Features    Features  `json:"features"`
	Upstream    Upstream  `json:"upstream"`
	Pool        Pool      `json:"pool"`
	UI          UI        `json:"ui"`
	Tasks       Tasks     `json:"tasks"`
}

// RateLimit bounds how many requests one API key may issue per minute.
type RateLimit struct {
	Enabled   bool `json:"enabled"`
	PerMinute int  `json:"per_minute"`
}

// Prompt modes for rewriting the system message of an outbound request.
const (
	// PromptOff leaves the client's messages untouched.
	PromptOff = "off"
	// PromptAppend keeps the client's system text and appends Text after it.
	PromptAppend = "append"
	// PromptOverride replaces every system message with Text.
	PromptOverride = "override"
)

// Prompt rewrites the system message of requests that pass through the
// gateway. It runs after fingerprint sanitising, so the client's own wording
// is already the upstream-compatible one when Text is appended.
type Prompt struct {
	Mode string `json:"mode"`
	Text string `json:"text"`
}

// SanitizeRewrite is one literal replacement the outbound payload sanitiser
// applies: every occurrence of From becomes To.
//
// The pair is an object rather than a two-element array because a positional
// array of ["from","to"] is easy to write backwards and impossible to read once
// the file holds more than one entry.
type SanitizeRewrite struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Features holds the operator-extended fingerprint lists.
//
// The built-in lists live in internal/upstream and change with the release;
// these two keys are for the words the upstream adds between releases. A
// feature is a pre-check trigger: any request body containing one enters the
// sanitiser. A rewrite is the actual edit. A new upstream blocklist word
// therefore usually needs both: the feature to route the request into the
// sanitiser, and the rewrite to change the word.
type Features struct {
	SanitizeExtraFeatures []string          `json:"sanitize_extra_features"`
	SanitizeExtraRewrites []SanitizeRewrite `json:"sanitize_extra_rewrites"`
}

// MarshalJSON writes an unset list as an empty array. A nil slice would encode
// as null, and "sanitize_extra_features": null reads like a broken key in a
// file the operator is meant to edit by hand. Load accepts both shapes.
func (f Features) MarshalJSON() ([]byte, error) {
	features := f.SanitizeExtraFeatures
	if features == nil {
		features = []string{}
	}
	rewrites := f.SanitizeExtraRewrites
	if rewrites == nil {
		rewrites = []SanitizeRewrite{}
	}
	return json.Marshal(struct {
		SanitizeExtraFeatures []string          `json:"sanitize_extra_features"`
		SanitizeExtraRewrites []SanitizeRewrite `json:"sanitize_extra_rewrites"`
	}{features, rewrites})
}

// Limits on the operator-supplied lists. Validate rejects anything outside
// them instead of trimming it: a silently dropped entry looks configured while
// the gateway keeps sending the fingerprint upstream.
const (
	// MaxSanitizeExtraItems bounds each list.
	MaxSanitizeExtraItems = 64
	// MaxSanitizeExtraLen bounds one string. The sanitiser runs
	// strings.ReplaceAll over every message, tool description and tool
	// argument, so a kilobyte-long "word" is a pasted paragraph, not a
	// fingerprint.
	MaxSanitizeExtraLen = 512
)

// FeatureList returns the extra features with surrounding whitespace removed,
// which is the form the sanitiser consumes. Validate rejects blank entries, so
// no entry is dropped here.
func (f Features) FeatureList() []string {
	if len(f.SanitizeExtraFeatures) == 0 {
		return nil
	}
	out := make([]string, 0, len(f.SanitizeExtraFeatures))
	for _, raw := range f.SanitizeExtraFeatures {
		out = append(out, strings.TrimSpace(raw))
	}
	return out
}

// RewritePairs converts the configured rewrites to the [2]string table the
// sanitiser consumes. Keeping the conversion here means internal/upstream
// stays free of the JSON shape while the command keeps a one-line call.
func (f Features) RewritePairs() [][2]string {
	if len(f.SanitizeExtraRewrites) == 0 {
		return nil
	}
	out := make([][2]string, 0, len(f.SanitizeExtraRewrites))
	for _, rw := range f.SanitizeExtraRewrites {
		out = append(out, [2]string{strings.TrimSpace(rw.From), strings.TrimSpace(rw.To)})
	}
	return out
}

// Upstream holds CodeBuddy endpoint settings.
type Upstream struct {
	// BaseURL is the chat base for the CN realm. The global realm keeps its own
	// default; empty means "use the built-in default for that realm".
	BaseURL       string `json:"base_url"`
	GlobalBaseURL string `json:"global_base_url"`
	Timeout       string `json:"timeout"`
	HeaderTimeout string `json:"header_timeout"`
	IdleTimeout   string `json:"idle_timeout"`
	UserAgent     string `json:"user_agent"`
	ClientVersion string `json:"client_version"`
	CliVersion    string `json:"cli_version"`
	UAStyle       string `json:"ua_style"`
	GlobalEnabled bool   `json:"global_enabled"`
	// Optional identity overrides. Empty/false keeps the built-in official
	// client defaults.
	DeviceToken   string `json:"device_token"`
	PassthroughIP bool   `json:"passthrough_ip"`
	Sanitize      *bool  `json:"sanitize"`
	Gzip          *bool  `json:"gzip"`
}

// Pool holds account-selection and cooldown tuning.
type Pool struct {
	MaxInFlight       int     `json:"max_in_flight"`
	MinPickGap        string  `json:"min_pick_gap"`
	SoftCooldown      string  `json:"soft_cooldown"`
	SoftCooldownMax   string  `json:"soft_cooldown_max"`
	HardCooldown      string  `json:"hard_cooldown"`
	BreakerThreshold  int     `json:"breaker_threshold"`
	BreakerCooldown   string  `json:"breaker_cooldown"`
	IdleWeightPerHour float64 `json:"idle_weight_per_hour"`
	IdleWeightMax     float64 `json:"idle_weight_max"`
	// SessionAffinity pins a conversation to the account that served it, so
	// the upstream side keeps one context instead of interleaving several.
	SessionAffinity bool   `json:"session_affinity"`
	AffinityTTL     string `json:"affinity_ttl"`
	// CreditFloor keeps accounts below this balance out of rotation, so a
	// nearly empty account is not drained by a burst before check-in refills it.
	CreditFloor int64 `json:"credit_floor"`
	// ExpiryWarnDays is the horizon used to flag an account whose balance is
	// projected to run out. The upstream publishes no expiry date, so the
	// projection is derived from the observed burn rate.
	ExpiryWarnDays int `json:"expiry_warn_days"`
	// PreferExpiring picks accounts whose projected exhaustion is inside
	// ExpiryWarnDays before the rest of their priority band. It is a
	// preference: manual priority stays the outer order, and the band is
	// unchanged when no account is inside the horizon.
	PreferExpiring bool `json:"prefer_expiring"`
}

// UI holds the admin interface settings.
type UI struct {
	Enabled      bool   `json:"enabled"`
	PasswordHash string `json:"password_hash"`
	SessionTTL   string `json:"session_ttl"`
}

// Tasks holds the JavaScript scheduler settings.
type Tasks struct {
	Enabled bool             `json:"enabled"`
	Dir     string           `json:"dir"`
	Hours   map[string][]int `json:"hours"`
}

// Default returns the baseline configuration used before any file is read.
func Default() Config {
	return Config{
		Listen:      ":7863",
		CORSOrigins: []string{"*"},
		AuthDir:     "./auths",
		StateFile:   "./data/state.json",
		Upstream: Upstream{
			Timeout:       "120s",
			HeaderTimeout: "120s",
			IdleTimeout:   "300s",
			GlobalEnabled: true,
			DeviceToken:   "",
		},
		RateLimit: RateLimit{PerMinute: 600},
		Prompt:    Prompt{Mode: PromptOff},
		Pool: Pool{
			MaxInFlight:       3,
			MinPickGap:        "100ms",
			SoftCooldown:      "600s",
			SoftCooldownMax:   "2h",
			HardCooldown:      "6h",
			BreakerThreshold:  3,
			BreakerCooldown:   "30m",
			IdleWeightPerHour: 0.5,
			IdleWeightMax:     5,
			SessionAffinity:   true,
			AffinityTTL:       "30m",
			ExpiryWarnDays:    7,
		},
		UI: UI{
			SessionTTL: "12h",
		},
		Tasks: Tasks{
			Dir:   "tasks",
			Hours: map[string][]int{"checkin": {9, 21}, "keepalive": {22}, "activity": {10}},
		},
	}
}

// Load reads path over the defaults. A missing file is an error: the gateway
// refuses to start with an implicit configuration and no API key.
func Load(path string) (Config, error) {
	return load(path, false)
}

// LoadAllowSetup reads path like Load, but allows an empty ui.password_hash so
// the web UI can guide a first-time user through setting an admin password.
func LoadAllowSetup(path string) (Config, error) {
	return load(path, true)
}

func load(path string, allowEmptyPassword bool) (Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}
	return cfg, cfg.validate(allowEmptyPassword)
}

// EnsureInitial creates a starter config.json with a random api_key when path
// does not exist yet, or replaces the placeholder "change-me" key when the UI
// password has not been configured yet.
func EnsureInitial(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		cfg, loadErr := LoadAllowSetup(path)
		if loadErr != nil {
			return false, nil
		}
		if cfg.UI.Enabled && cfg.UI.PasswordHash == "" && (strings.TrimSpace(cfg.APIKey) == "" || cfg.APIKey == "change-me") {
			key, keyErr := GenerateAPIKey()
			if keyErr != nil {
				return false, keyErr
			}
			cfg.APIKey = key
			if saveErr := SaveAllowSetup(path, cfg); saveErr != nil {
				return false, saveErr
			}
		}
		return false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	cfg := Default()
	cfg.Listen = "127.0.0.1:7863"
	cfg.Models = []string{"deepseek-v3.1", "glm-5.2"}
	cfg.UI.Enabled = true
	cfg.Tasks.Enabled = true

	examplePath := filepath.Join(filepath.Dir(path), "config.example.json")
	if raw, readErr := os.ReadFile(examplePath); readErr == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	if strings.TrimSpace(cfg.APIKey) == "" || cfg.APIKey == "change-me" {
		key, keyErr := GenerateAPIKey()
		if keyErr != nil {
			return false, keyErr
		}
		cfg.APIKey = key
	}
	if err := SaveAllowSetup(path, cfg); err != nil {
		return false, err
	}
	return true, nil
}

// Save is the write counterpart of Load. It validates cfg first — a rejected
// configuration never reaches disk — then writes every key in struct order
// using the indentation the existing file already uses.
//
// The write is atomic: the document goes to a temp file in the same directory,
// is fsynced, and is only then renamed over path. A crash or a full disk in
// the middle therefore cannot leave a truncated config.json behind, and the
// file is always mode 0600 because it may hold the API key and the password
// hash.
func Save(path string, cfg Config) error {
	return save(path, cfg, false)
}

// SaveAllowSetup saves cfg while permitting an empty ui.password_hash during
// first-run initialization.
func SaveAllowSetup(path string, cfg Config) error {
	return save(path, cfg, true)
}

func save(path string, cfg Config, allowEmptyPassword bool) error {
	if err := cfg.validate(allowEmptyPassword); err != nil {
		return err
	}
	raw, err := marshal(path, cfg)
	if err != nil {
		return err
	}
	return writeAtomic(path, raw)
}

// marshal encodes cfg with the indentation of the file it will replace, so a
// hand-formatted config keeps its style. The trailing newline that
// json.Encoder adds is kept: a text file should end with one.
func marshal(path string, cfg Config) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", indentOf(path))
	// The API key and the base URLs may contain characters JSON would escape
	// as \u003c and friends; that is valid JSON but unreadable for an operator
	// who opens the file to check a URL.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cfg); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return buf.Bytes(), nil
}

// indentOf reports the indentation of the existing file. One level of
// leading whitespace on the first indented line is the whole heuristic: any
// deeper guess would need a parser for a file that is about to be replaced.
// A missing, empty or single-line file gets the two spaces used by
// config.example.json.
func indentOf(path string) string {
	const fallback = "  "
	raw, err := os.ReadFile(path)
	if err != nil {
		return fallback
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || len(trimmed) == len(line) {
			continue
		}
		return line[:len(line)-len(trimmed)]
	}
	return fallback
}

// writeAtomic writes raw to path through a temp file in the same directory.
// os.CreateTemp already uses 0600; the explicit Chmod keeps that guarantee if
// the standard library ever changes. On any error the temp file is removed,
// so a failed save leaves neither a partial config nor a stray temp file.
func writeAtomic(path string, raw []byte) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	name := tmp.Name()
	defer func() {
		if err == nil {
			return
		}
		_ = tmp.Close()
		_ = os.Remove(name)
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err = tmp.Write(raw); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err = os.Rename(name, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	// Persist the rename itself. Not every filesystem supports fsync on a
	// directory, so a failure here is not worth failing the save over: the
	// document is already in place.
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Validate checks required fields and pre-parses every duration so that a typo
// fails at startup instead of mid-request.
func (c *Config) Validate() error {
	return c.validate(false)
}

func (c *Config) validate(allowEmptyPassword bool) error {
	if c.Listen == "" {
		return errors.New("listen must not be empty")
	}
	if c.AuthDir == "" {
		return errors.New("auth_dir must not be empty")
	}
	// Without a key the whole /v1 surface is unauthenticated: that turns the
	// gateway into an open relay for the accounts' quota.
	if strings.TrimSpace(c.APIKey) == "" {
		return errors.New("api_key must not be empty")
	}
	if !allowEmptyPassword && c.UI.Enabled && c.UI.PasswordHash == "" {
		return errors.New("ui.enabled requires ui.password_hash; run `wb2api hash-password`")
	}
	for name, v := range map[string]string{
		"upstream.timeout":        c.Upstream.Timeout,
		"upstream.header_timeout": c.Upstream.HeaderTimeout,
		"upstream.idle_timeout":   c.Upstream.IdleTimeout,
		"pool.min_pick_gap":       c.Pool.MinPickGap,
		"pool.soft_cooldown":      c.Pool.SoftCooldown,
		"pool.soft_cooldown_max":  c.Pool.SoftCooldownMax,
		"pool.hard_cooldown":      c.Pool.HardCooldown,
		"pool.breaker_cooldown":   c.Pool.BreakerCooldown,
		"pool.affinity_ttl":       c.Pool.AffinityTTL,
		"ui.session_ttl":          c.UI.SessionTTL,
	} {
		if _, err := time.ParseDuration(v); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if c.Pool.MaxInFlight < 0 {
		return errors.New("pool.max_in_flight must not be negative")
	}
	if c.Pool.BreakerThreshold < 0 {
		return errors.New("pool.breaker_threshold must not be negative")
	}
	if c.Pool.CreditFloor < 0 {
		return errors.New("pool.credit_floor must not be negative")
	}
	if c.Pool.ExpiryWarnDays < 0 {
		return errors.New("pool.expiry_warn_days must not be negative")
	}
	if c.Pool.PreferExpiring && c.Pool.ExpiryWarnDays <= 0 {
		return errors.New("pool.prefer_expiring requires pool.expiry_warn_days > 0")
	}
	if c.RateLimit.PerMinute < 0 {
		return errors.New("rate_limit.per_minute must not be negative")
	}
	if c.RateLimit.Enabled && c.RateLimit.PerMinute == 0 {
		return errors.New("rate_limit.enabled requires rate_limit.per_minute")
	}
	switch c.Prompt.Mode {
	case "", PromptOff:
	case PromptAppend, PromptOverride:
		if strings.TrimSpace(c.Prompt.Text) == "" {
			return fmt.Errorf("prompt.mode=%s requires prompt.text", c.Prompt.Mode)
		}
	default:
		return fmt.Errorf("prompt.mode must be off, append or override, got %q", c.Prompt.Mode)
	}
	if err := c.validateFeatures(); err != nil {
		return err
	}
	for kind, hours := range c.Tasks.Hours {
		for _, h := range hours {
			if h < 0 || h > 23 {
				return fmt.Errorf("tasks.hours.%s: %d is not an hour of the day", kind, h)
			}
		}
	}
	return nil
}

// validateFeatures checks the operator-supplied fingerprint lists. Every
// error names the entry by its JSON path (index included) because the file may
// hold dozens of entries and "invalid rewrite" alone would not say which one.
//
// Blank and self-replacing entries are rejected rather than dropped: the
// sanitiser skips them, so an operator who appended one would see the gateway
// accept the save and keep sending the fingerprint upstream.
func (c *Config) validateFeatures() error {
	features := c.Features.SanitizeExtraFeatures
	if len(features) > MaxSanitizeExtraItems {
		return fmt.Errorf("features.sanitize_extra_features: %d entries, at most %d", len(features), MaxSanitizeExtraItems)
	}
	for i, raw := range features {
		v := strings.TrimSpace(raw)
		if v == "" {
			return fmt.Errorf("features.sanitize_extra_features[%d]: string must not be empty", i)
		}
		if len(v) > MaxSanitizeExtraLen {
			return fmt.Errorf("features.sanitize_extra_features[%d]: %d bytes, at most %d", i, len(v), MaxSanitizeExtraLen)
		}
	}
	rewrites := c.Features.SanitizeExtraRewrites
	if len(rewrites) > MaxSanitizeExtraItems {
		return fmt.Errorf("features.sanitize_extra_rewrites: %d entries, at most %d", len(rewrites), MaxSanitizeExtraItems)
	}
	for i, rw := range rewrites {
		from, to := strings.TrimSpace(rw.From), strings.TrimSpace(rw.To)
		if from == "" {
			return fmt.Errorf("features.sanitize_extra_rewrites[%d].from: string must not be empty", i)
		}
		if from == to {
			return fmt.Errorf("features.sanitize_extra_rewrites[%d]: from and to are both %q; the rewrite must change at least one word or it does nothing", i, from)
		}
		if len(from) > MaxSanitizeExtraLen {
			return fmt.Errorf("features.sanitize_extra_rewrites[%d].from: %d bytes, at most %d", i, len(from), MaxSanitizeExtraLen)
		}
		if len(to) > MaxSanitizeExtraLen {
			return fmt.Errorf("features.sanitize_extra_rewrites[%d].to: %d bytes, at most %d", i, len(to), MaxSanitizeExtraLen)
		}
	}
	return nil
}

// Durations used at runtime. Validate has already proven they parse.
func (c *Config) UpstreamTimeout() time.Duration { return mustParse(c.Upstream.Timeout) }
func (c *Config) MinPickGap() time.Duration      { return mustParse(c.Pool.MinPickGap) }
func (c *Config) SoftCooldown() time.Duration    { return mustParse(c.Pool.SoftCooldown) }
func (c *Config) SoftCooldownMax() time.Duration { return mustParse(c.Pool.SoftCooldownMax) }
func (c *Config) HardCooldown() time.Duration    { return mustParse(c.Pool.HardCooldown) }
func (c *Config) BreakerCooldown() time.Duration { return mustParse(c.Pool.BreakerCooldown) }
func (c *Config) AffinityTTL() time.Duration     { return mustParse(c.Pool.AffinityTTL) }
func (c *Config) SessionTTL() time.Duration      { return mustParse(c.UI.SessionTTL) }

func mustParse(v string) time.Duration {
	d, err := time.ParseDuration(v)
	if err != nil {
		// Validate rejects these, so reaching here means a caller skipped it.
		panic("config: unvalidated duration " + v)
	}
	return d
}
