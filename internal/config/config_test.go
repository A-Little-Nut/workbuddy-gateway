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
