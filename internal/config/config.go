// Package config loads and validates the gateway configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	Upstream  Upstream `json:"upstream"`
	Pool      Pool     `json:"pool"`
	UI        UI       `json:"ui"`
	Tasks     Tasks    `json:"tasks"`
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
		Listen:    ":7863",
		AuthDir:   "./auths",
		StateFile: "./data/state.json",
		Upstream: Upstream{
			Timeout:       "120s",
			HeaderTimeout: "120s",
			IdleTimeout:   "300s",
			GlobalEnabled: true,
			DeviceToken:   "",
		},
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
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}
	return cfg, cfg.Validate()
}

// Validate checks required fields and pre-parses every duration so that a typo
// fails at startup instead of mid-request.
func (c *Config) Validate() error {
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
	if c.UI.Enabled && c.UI.PasswordHash == "" {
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
	for kind, hours := range c.Tasks.Hours {
		for _, h := range hours {
			if h < 0 || h > 23 {
				return fmt.Errorf("tasks.hours.%s: %d is not an hour of the day", kind, h)
			}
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
func (c *Config) SessionTTL() time.Duration      { return mustParse(c.UI.SessionTTL) }

func mustParse(v string) time.Duration {
	d, err := time.ParseDuration(v)
	if err != nil {
		// Validate rejects these, so reaching here means a caller skipped it.
		panic("config: unvalidated duration " + v)
	}
	return d
}
