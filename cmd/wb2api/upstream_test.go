package main

import (
	"testing"

	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// The client constructor is the one place startup wires config onto package
// state, and it runs before the gateway listens. If it stops installing the
// fingerprint extras, the two config keys silently become dead weight.
func TestNewUpstreamClientInstallsSanitizeExtras(t *testing.T) {
	t.Cleanup(func() { upstream.ConfigureSanitize(nil, nil) })

	cfg := config.Default()
	cfg.APIKey = "k"
	cfg.Features.SanitizeExtraFeatures = []string{"wired-feature-phrase"}
	cfg.Features.SanitizeExtraRewrites = []config.SanitizeRewrite{
		{From: "wired-feature-phrase", To: "wired feature phrase"},
	}
	newUpstreamClient(cfg)
	if f, r := upstream.SanitizeExtraCounts(); f != 1 || r != 1 {
		t.Fatalf("startup installed %d features / %d rewrites, want 1/1", f, r)
	}

	// A config without the section clears the lists: restarting with the keys
	// removed must not keep the previous run's words.
	bare := config.Default()
	bare.APIKey = "k"
	newUpstreamClient(bare)
	if f, r := upstream.SanitizeExtraCounts(); f != 0 || r != 0 {
		t.Fatalf("a config without features left %d/%d active", f, r)
	}
}
