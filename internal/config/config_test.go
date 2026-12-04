package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAppliesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"api_key":"k"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != ":7863" || cfg.AuthDir != "./auths" {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if got := cfg.SoftCooldown(); got.String() != "10m0s" {
		t.Fatalf("soft cooldown = %v", got)
	}
}

func TestValidateRejectsBadDuration(t *testing.T) {
	cfg := Default()
	cfg.Pool.SoftCooldown = "ten minutes"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for unparsable duration")
	}
}

func TestValidateRequiresPasswordWhenUIEnabled(t *testing.T) {
	cfg := Default()
	cfg.UI.Enabled = true
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when ui.enabled without password_hash")
	}
}

func TestPasswordRoundTrip(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, "correct horse battery staple") {
		t.Fatal("valid password rejected")
	}
	if VerifyPassword(hash, "wrong") {
		t.Fatal("invalid password accepted")
	}
	if VerifyPassword("garbage", "x") {
		t.Fatal("malformed hash accepted")
	}
}

// The five capabilities added for the settings page must be off by default in
// a way that changes nothing for an existing config: no throttling, no prompt
// rewrite, no floor.
func TestNewCapabilityDefaults(t *testing.T) {
	cfg := Default()
	if cfg.RateLimit.Enabled {
		t.Fatal("rate limiting enabled by default")
	}
	if cfg.RateLimit.PerMinute != 600 {
		t.Fatalf("per_minute = %d, want 600", cfg.RateLimit.PerMinute)
	}
	if cfg.Prompt.Mode != PromptOff {
		t.Fatalf("prompt mode = %q, want off", cfg.Prompt.Mode)
	}
	if !cfg.Pool.SessionAffinity {
		t.Fatal("session affinity should default on: it only makes the upstream match one context")
	}
	if got := cfg.AffinityTTL().String(); got != "30m0s" {
		t.Fatalf("affinity ttl = %s", got)
	}
	if cfg.Pool.CreditFloor != 0 {
		t.Fatalf("credit floor = %d, want 0", cfg.Pool.CreditFloor)
	}
	if cfg.Pool.ExpiryWarnDays != 7 {
		t.Fatalf("expiry warn days = %d, want 7", cfg.Pool.ExpiryWarnDays)
	}
}

func TestLoadReadsCapabilityKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
		"api_key": "k",
		"rate_limit": {"enabled": true, "per_minute": 60},
		"prompt": {"mode": "append", "text": "stay concise"},
		"pool": {"session_affinity": false, "affinity_ttl": "5m", "credit_floor": 500, "expiry_warn_days": 3}
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.RateLimit.Enabled || cfg.RateLimit.PerMinute != 60 {
		t.Fatalf("rate limit = %+v", cfg.RateLimit)
	}
	if cfg.Prompt.Mode != PromptAppend || cfg.Prompt.Text != "stay concise" {
		t.Fatalf("prompt = %+v", cfg.Prompt)
	}
	if cfg.Pool.SessionAffinity || cfg.AffinityTTL().String() != "5m0s" {
		t.Fatalf("affinity = %v %v", cfg.Pool.SessionAffinity, cfg.AffinityTTL())
	}
	if cfg.Pool.CreditFloor != 500 || cfg.Pool.ExpiryWarnDays != 3 {
		t.Fatalf("pool = %+v", cfg.Pool)
	}
}

func TestValidateCapabilityFields(t *testing.T) {
	cases := map[string]func(*Config){
		"append without text":     func(c *Config) { c.Prompt.Mode = PromptAppend },
		"override without text":   func(c *Config) { c.Prompt.Mode = PromptOverride; c.Prompt.Text = " " },
		"unknown prompt mode":     func(c *Config) { c.Prompt.Mode = "prepend"; c.Prompt.Text = "x" },
		"rate limit without rate": func(c *Config) { c.RateLimit.Enabled = true; c.RateLimit.PerMinute = 0 },
		"negative rate":           func(c *Config) { c.RateLimit.PerMinute = -1 },
		"negative credit floor":   func(c *Config) { c.Pool.CreditFloor = -5 },
		"negative expiry horizon": func(c *Config) { c.Pool.ExpiryWarnDays = -1 },
		"unparsable affinity ttl": func(c *Config) { c.Pool.AffinityTTL = "half an hour" },
	}
	for name, mutate := range cases {
		cfg := Default()
		cfg.APIKey = "k"
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}
