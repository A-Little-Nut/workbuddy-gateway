package main

import (
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// newUpstreamClient maps configuration onto the protocol client. Defaults live
// in upstream.New so that a bare config still reproduces the official client
// fingerprint.
func newUpstreamClient(cfg config.Config) *upstream.Client {
	c := upstream.New()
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
	c.HeaderTimeout = cfg.UpstreamTimeout()
	c.IdleTimeout = parseOr(cfg.Upstream.IdleTimeout, 5*time.Minute)
	c.HTTP.Timeout = cfg.UpstreamTimeout()
	return c
}

func parseOr(v string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return fallback
}
