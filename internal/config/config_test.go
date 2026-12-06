package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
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

// The capabilities added for the settings page must be off by default in a way
// that changes nothing for an existing config: no throttling, no prompt
// rewrite, no floor, no expiry preference.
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
	if cfg.Pool.PreferExpiring {
		t.Fatal("expiry preference should default off")
	}
}

func TestLoadReadsCapabilityKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
		"api_key": "k",
		"rate_limit": {"enabled": true, "per_minute": 60},
		"prompt": {"mode": "append", "text": "stay concise"},
		"pool": {"session_affinity": false, "affinity_ttl": "5m", "credit_floor": 500, "expiry_warn_days": 3, "prefer_expiring": true}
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
	if cfg.Pool.CreditFloor != 500 || cfg.Pool.ExpiryWarnDays != 3 || !cfg.Pool.PreferExpiring {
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
		"prefer expiring without horizon": func(c *Config) {
			c.Pool.PreferExpiring = true
			c.Pool.ExpiryWarnDays = 0
		},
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

// ---- features (fingerprint lists) -------------------------------------

// loadBody writes one config document and loads it back.
func loadBody(t *testing.T, body string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestLoadReadsFeatureLists(t *testing.T) {
	cfg, err := loadBody(t, `{
		"api_key": "k",
		"features": {
			"sanitize_extra_features": ["new upstream phrase"],
			"sanitize_extra_rewrites": [{"from": "new upstream phrase", "to": "new upstream wording"}]
		}
	}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Features.FeatureList(); len(got) != 1 || got[0] != "new upstream phrase" {
		t.Fatalf("features = %#v", got)
	}
	pairs := cfg.Features.RewritePairs()
	if len(pairs) != 1 || pairs[0] != [2]string{"new upstream phrase", "new upstream wording"} {
		t.Fatalf("rewrites = %#v", pairs)
	}
}

// A rewrite that cannot do anything is rejected with its position, because the
// sanitiser would otherwise skip it while the operator believes it is active.
func TestValidateFeatureLists(t *testing.T) {
	cases := map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"blank feature": {
			mutate: func(c *Config) { c.Features.SanitizeExtraFeatures = []string{"ok", "  "} },
			want:   "features.sanitize_extra_features[1]",
		},
		"blank from": {
			mutate: func(c *Config) {
				c.Features.SanitizeExtraRewrites = []SanitizeRewrite{{From: "x", To: "y"}, {From: " ", To: "y"}}
			},
			want: "features.sanitize_extra_rewrites[1].from",
		},
		"from equals to": {
			mutate: func(c *Config) {
				c.Features.SanitizeExtraRewrites = []SanitizeRewrite{{From: "same word", To: "same word"}}
			},
			want: "features.sanitize_extra_rewrites[0]",
		},
		"too long": {
			mutate: func(c *Config) {
				c.Features.SanitizeExtraFeatures = []string{strings.Repeat("x", MaxSanitizeExtraLen+1)}
			},
			want: "features.sanitize_extra_features[0]",
		},
		"too many": {
			mutate: func(c *Config) {
				c.Features.SanitizeExtraRewrites = make([]SanitizeRewrite, MaxSanitizeExtraItems+1)
				for i := range c.Features.SanitizeExtraRewrites {
					c.Features.SanitizeExtraRewrites[i] = SanitizeRewrite{From: "a", To: "b"}
				}
			},
			want: "features.sanitize_extra_rewrites",
		},
	}
	for name, tc := range cases {
		cfg := Default()
		cfg.APIKey = "k"
		tc.mutate(&cfg)
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: expected a validation error", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not name %q", name, err, tc.want)
		}
	}
}

// A rejected list must keep the old file: Load is what a restart runs, and a
// config that cannot be loaded must never be left half-written.
func TestLoadRejectsIdenticalRewritePair(t *testing.T) {
	_, err := loadBody(t, `{
		"api_key": "k",
		"features": {"sanitize_extra_rewrites": [{"from": "word", "to": "word"}]}
	}`)
	if err == nil {
		t.Fatal("Load accepted a from==to rewrite")
	}
	if !strings.Contains(err.Error(), "sanitize_extra_rewrites[0]") {
		t.Fatalf("error does not name the offending entry: %v", err)
	}
}

// An unset list has to look like a list in the file. This document is meant to
// be edited by hand, and "null" reads like a broken key.
func TestSaveWritesEmptyFeatureArrays(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := Default()
	cfg.APIKey = "k"
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{`"sanitize_extra_features": []`, `"sanitize_extra_rewrites": []`} {
		if !strings.Contains(text, want) {
			t.Fatalf("config.json is missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"sanitize_extra_features": null`) || strings.Contains(text, `"sanitize_extra_rewrites": null`) {
		t.Fatalf("an unset list was written as null:\n%s", text)
	}
}

// A file written by an older version, or by hand with null, must still load.
func TestLoadAcceptsNullFeatureLists(t *testing.T) {
	cfg, err := loadBody(t, `{
		"api_key": "k",
		"features": {"sanitize_extra_features": null, "sanitize_extra_rewrites": null}
	}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Features.SanitizeExtraFeatures) != 0 || len(cfg.Features.SanitizeExtraRewrites) != 0 {
		t.Fatalf("null lists loaded as %#v", cfg.Features)
	}
}

// ---- Save -------------------------------------------------------------

// saveFixture is a configuration that touches every shape Save has to encode:
// nested structs, a string slice, a map of slices, set and unset *bool.
func saveFixture() Config {
	cfg := Default()
	cfg.Listen = "127.0.0.1:17866"
	cfg.APIKey = "sk-round-trip"
	cfg.AuthDir = "./auths"
	cfg.StateFile = "./data/state.json"
	cfg.Models = []string{"deepseek-v3.1", "glm-5.2"}
	cfg.RateLimit = RateLimit{Enabled: true, PerMinute: 60}
	cfg.Prompt = Prompt{Mode: PromptAppend, Text: "answer in Chinese"}
	cfg.Features.SanitizeExtraFeatures = []string{"upstream phrase"}
	cfg.Features.SanitizeExtraRewrites = []SanitizeRewrite{{From: "upstream phrase", To: "upstream wording"}}
	cfg.Upstream.BaseURL = "https://www.codebuddy.cn"
	cfg.Upstream.GlobalBaseURL = "https://www.workbuddy.ai"
	cfg.Upstream.UserAgent = "WorkBuddy/5.11.3"
	cfg.Upstream.ClientVersion = "5.11.3"
	cfg.Upstream.CliVersion = "2.63.2"
	cfg.Upstream.UAStyle = "cli"
	cfg.Upstream.DeviceToken = "device-token"
	cfg.Upstream.PassthroughIP = true
	sanitize, gzip := false, true
	cfg.Upstream.Sanitize = &sanitize
	cfg.Upstream.Gzip = &gzip
	cfg.Pool = Pool{
		MaxInFlight:       5,
		MinPickGap:        "250ms",
		SoftCooldown:      "5m",
		SoftCooldownMax:   "1h",
		HardCooldown:      "2h",
		BreakerThreshold:  4,
		BreakerCooldown:   "15m",
		IdleWeightPerHour: 0.25,
		IdleWeightMax:     2.5,
		SessionAffinity:   false,
		AffinityTTL:       "10m",
		CreditFloor:       500,
		ExpiryWarnDays:    3,
		PreferExpiring:    true,
	}
	cfg.UI = UI{Enabled: true, PasswordHash: "pbkdf2-sha256$1$AA$BB", SessionTTL: "6h"}
	cfg.Tasks = Tasks{
		Enabled: true,
		Dir:     "./tasks",
		Hours:   map[string][]int{"checkin": {8, 20}, "activity": {11}, "keepalive": {}},
	}
	return cfg
}

// A saved document must load back into the same structure, in Config field
// order, two-space indented and mode 0600.
func TestSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	want := saveFixture()
	if err := Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("mode = %o, want 600", got)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.HasSuffix(text, "\n") {
		t.Fatal("saved config does not end with a newline")
	}
	if !strings.Contains(text, "\n  \"listen\":") {
		t.Fatalf("saved config is not two-space indented:\n%s", text)
	}
	// Struct order is the field order of Config, not an alphabetical map dump:
	// an operator reads the file top-down.
	listenAt := strings.Index(text, "\"listen\"")
	apiKeyAt := strings.Index(text, "\"api_key\"")
	tasksAt := strings.Index(text, "\"tasks\"")
	if !(listenAt < apiKeyAt && apiKeyAt < tasksAt) {
		t.Fatalf("config keys are not in struct order:\n%s", text)
	}
	// The rewrite table is an object array: {"from":…,"to":…} is what an
	// operator can read and edit, a positional ["a","b"] is not.
	if !strings.Contains(text, `"from": "upstream phrase"`) || !strings.Contains(text, `"to": "upstream wording"`) {
		t.Fatalf("rewrite pairs are not encoded as objects:\n%s", text)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("round trip changed the config:\nwant %+v\ngot  %+v", want, got)
	}
}

// Validation runs before anything is opened, so a rejected config leaves the
// previous file byte-for-byte intact and no temp file behind.
func TestSaveRejectsInvalidWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	original := []byte(`{"api_key":"k","listen":":7863"}`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string]func(*Config){
		"missing api key": func(c *Config) { c.APIKey = "" },
		"bad duration":    func(c *Config) { c.Pool.SoftCooldown = "ten minutes" },
		"bad prompt mode": func(c *Config) { c.Prompt.Mode = "prepend" },
	}
	for name, mutate := range cases {
		cfg := saveFixture()
		mutate(&cfg)
		if err := Save(path, cfg); err == nil {
			t.Fatalf("%s: Save accepted an invalid config", name)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(original, after) {
			t.Fatalf("%s: invalid save rewrote the file:\n%s", name, after)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "config.json" {
			t.Fatalf("%s: invalid save left extra files: %v", name, entries)
		}
	}
}

// The temp file is an implementation detail: after a successful save the
// directory holds the config and nothing else.
func TestSaveLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := Save(path, saveFixture()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("directory after save = %v, want only config.json", entries)
	}
}

// A hand-formatted file keeps its indentation; the save must not reflow a
// four-space config into two-space JSON.
func TestSaveKeepsFileIndentation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	original := "{\n    \"api_key\": \"k\"\n}\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Default()
	cfg.APIKey = "k"
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\n    \"listen\":") {
		t.Fatalf("save did not keep the four-space indent:\n%s", raw)
	}
}
