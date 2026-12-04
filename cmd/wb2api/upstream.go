package main

import (
	"log"
	"net/http"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"

	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// newUpstreamClient maps configuration onto the protocol client. Defaults live
// in upstream.New so that a bare config still reproduces the official client
// fingerprint.
func newUpstreamClient(cfg config.Config) *upstream.Client {
	auth.SetGlobalEnabled(cfg.Upstream.GlobalEnabled)
	c := upstream.New()
	// The fingerprint sanitiser keeps its extra vocabulary in package state
	// because every outbound payload passes through package-level helpers.
	// Install it here, once, before the server accepts a request; a later save
	// through the admin UI only writes config.json, so the new words take
	// effect on the next start like every other key.
	upstream.ConfigureSanitize(cfg.Features.FeatureList(), cfg.Features.RewritePairs())
	if nf, nr := upstream.SanitizeExtraCounts(); nf > 0 || nr > 0 {
		log.Printf("sanitize: %d extra features, %d extra rewrites from config", nf, nr)
	}
	if cfg.Upstream.BaseURL != "" {
		c.ChatBaseCN = cfg.Upstream.BaseURL
	}
	if cfg.Upstream.GlobalBaseURL != "" {
		c.ChatBaseGlobal = cfg.Upstream.GlobalBaseURL
	}
	c.GlobalEnabled = cfg.Upstream.GlobalEnabled
	c.UserAgent = cfg.Upstream.UserAgent
	c.ClientVersion = cfg.Upstream.ClientVersion
	c.CliVersion = cfg.Upstream.CliVersion
	c.UAStyle = cfg.Upstream.UAStyle
	c.DeviceToken = cfg.Upstream.DeviceToken
	c.PassthroughIP = cfg.Upstream.PassthroughIP
	if cfg.Upstream.Sanitize != nil {
		c.SanitizeFingerprints = *cfg.Upstream.Sanitize
	}
	if cfg.Upstream.Gzip != nil {
		c.GzipBody = *cfg.Upstream.Gzip
	}
	// Operator prompt rewrite: the mode and text come straight from config;
	// the wire layer applies them after fingerprint sanitising.
	c.PromptMode = cfg.Prompt.Mode
	c.PromptText = cfg.Prompt.Text
	c.HeaderTimeout = cfg.UpstreamTimeout()
	c.IdleTimeout = parseOr(cfg.Upstream.IdleTimeout, 5*time.Minute)
	c.HTTP.Timeout = cfg.UpstreamTimeout()
	// ResponseHeaderTimeout is what bounds the first byte of a stream, and it
	// was hard-coded while the config exposed a knob nobody read.
	if tr, ok := c.ChatHTTP.Transport.(*http.Transport); ok {
		tr.ResponseHeaderTimeout = c.HeaderTimeout
	}
	if tr, ok := c.HTTP.Transport.(*http.Transport); ok {
		tr.ResponseHeaderTimeout = c.HeaderTimeout
	}
	return c
}

func parseOr(v string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return fallback
}
