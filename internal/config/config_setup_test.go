package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureInitialCreatesStarterConfig(t *testing.T) {
	dir := t.TempDir()
	example := filepath.Join(dir, "config.example.json")
	if err := os.WriteFile(example, []byte(`{"listen":"127.0.0.1:7863","api_key":"change-me","ui":{"enabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	created, err := EnsureInitial(cfgPath)
	if err != nil {
		t.Fatalf("EnsureInitial: %v", err)
	}
	if !created {
		t.Fatal("expected created = true")
	}
	cfg, err := LoadAllowSetup(cfgPath)
	if err != nil {
		t.Fatalf("LoadAllowSetup: %v", err)
	}
	if !strings.HasPrefix(cfg.APIKey, "wb-") || len(cfg.APIKey) < 20 {
		t.Fatalf("unexpected generated api_key: %q", cfg.APIKey)
	}
	if cfg.UI.PasswordHash != "" {
		t.Fatalf("expected empty password_hash before web setup, got %q", cfg.UI.PasswordHash)
	}
}

func TestEnsureInitialReplacesPlaceholderOnlyBeforePasswordSet(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := Default()
	cfg.Listen = "127.0.0.1:7863"
	cfg.APIKey = "change-me"
	cfg.UI.Enabled = true
	if err := SaveAllowSetup(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	created, err := EnsureInitial(cfgPath)
	if err != nil {
		t.Fatalf("EnsureInitial: %v", err)
	}
	if created {
		t.Fatal("expected created = false for existing file")
	}
	got, err := LoadAllowSetup(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.APIKey == "change-me" || !strings.HasPrefix(got.APIKey, "wb-") {
		t.Fatalf("expected placeholder api_key to be replaced, got %q", got.APIKey)
	}
}
