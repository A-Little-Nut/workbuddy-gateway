// Package httpapi serves the OpenAI-compatible data plane.
package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
	"git.nite07.com/nite/workbuddy-gateway/internal/version"
)

// Options wires the router.
type Options struct {
	APIKey string
	// APIKeySource, when set, supplies the active API key dynamically (e.g. after
	// first-run web setup) instead of reading the static APIKey value.
	APIKeySource func() string
	Models       []string
	// ModelSource, when set, supplies the live catalogue fetched from upstream.
	ModelSource func() []upstream.ModelInfo
	Pool        *pool.Pool
	// Upstream serves chat completions. When nil the endpoint reports 503.
	Upstream *upstream.Client
	// Usage records per-request usage for the admin UI. Nil disables recording.
	Usage *store.Store
	// UI is mounted at /ui when non-nil.
	UI http.Handler
	// Limiter bounds the /v1 surface; nil means unlimited.
	Limiter *Limiter
	// CORSOrigins lists the browser origins allowed to call /v1. Empty
	// disables the header; "*" allows any origin (the API is key-authed and
	// does not use cookies, so a wildcard cannot be abused for credentials).
	CORSOrigins []string
}

// NewRouter returns the gateway's HTTP handler.
func NewRouter(o Options) http.Handler {
	handler := newMux(o)
	return cors(o.CORSOrigins, handler)
}

func newMux(o Options) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		c := o.Pool.Counts()
		status := http.StatusOK
		if !o.Pool.Servable() {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]any{
			"status":  http.StatusText(status),
			"version": version.Version,
			"accounts": map[string]int{
				"total": c.Total, "ready": c.Ready,
				"cooling": c.Cooling, "disabled": c.Disabled,
			},
		})
	})

	limit := o.Limiter.middleware

	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			key := o.APIKey
			if o.APIKeySource != nil {
				key = o.APIKeySource()
			}
			if key != "" {
				got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				if subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
					writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
					return
				}
			}
			next(w, r)
		}
	}

	mux.HandleFunc("GET /v1/models", limit(auth(func(w http.ResponseWriter, r *http.Request) {
		type model struct {
			ID            string `json:"id"`
			Object        string `json:"object"`
			OwnedBy       string `json:"owned_by"`
			ContextLength int64  `json:"context_length,omitempty"`
			MaxOutput     int64  `json:"max_output_tokens,omitempty"`
		}
		var out []model
		if o.ModelSource != nil {
			for _, m := range o.ModelSource() {
				out = append(out, model{
					ID: m.ID, Object: "model", OwnedBy: "workbuddy",
					ContextLength: m.ContextWindow, MaxOutput: m.MaxTokens,
				})
			}
		}
		if len(out) == 0 {
			for _, m := range o.Models {
				out = append(out, model{ID: m, Object: "model", OwnedBy: "workbuddy"})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
	})))

	chat := &chatHandler{pool: o.Pool, up: o.Upstream, usage: o.Usage}
	mux.HandleFunc("POST /v1/chat/completions", limit(auth(func(w http.ResponseWriter, r *http.Request) {
		if o.Upstream == nil {
			writeError(w, http.StatusServiceUnavailable, "upstream_unavailable",
				"the gateway has no upstream client configured")
			return
		}
		chat.serve(w, r)
	})))

	mux.HandleFunc("GET /status", auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"version":  version.Version,
			"counts":   o.Pool.Counts(),
			"accounts": o.Pool.Snapshot(),
		})
	}))

	if o.UI != nil {
		mux.Handle("/ui/", o.UI)
		mux.Handle("/ui", o.UI)
	}
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeErrorType(w, status, "invalid_request_error", code, msg)
}

// writeErrorType is writeError with an explicit error type. Rate limiting and
// authentication need their own type: a client that retries every
// invalid_request_error would keep hammering a throttled endpoint.
func writeErrorType(w http.ResponseWriter, status int, typ, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": code},
	})
}
