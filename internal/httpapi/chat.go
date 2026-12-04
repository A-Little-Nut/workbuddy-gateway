package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/logfmt"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/session"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

const maxBodyBytes = 32 << 20

// chatHandler owns the request path: pick an account, forward, relay, and turn
// failures into cooldowns.
type chatHandler struct {
	pool *pool.Pool
	up   *upstream.Client
	// usage records the per-request usage the upstream declares. Nil disables
	// recording, which is what a UI-less deployment without a data directory
	// looks like.
	usage *store.Store
	// maxAttempts bounds account rotation for one client request.
	maxAttempts int
}

func (h *chatHandler) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "could not read request body")
		return
	}
	var probe struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return
	}
	if probe.Model == "" {
		writeError(w, http.StatusBadRequest, "missing_model", "model is required")
		return
	}

	convID := session.ConversationIDForHeaders(body, "")
	meta := upstream.ChatMeta{
		ConversationID:        convID,
		ConversationRequestID: turnRequestID(body, convID),
		TraceID:               r.Header.Get("X-Trace-ID"),
	}
	clientIP := upstream.ExtractClientIP(r)

	attempts := h.maxAttempts
	if attempts <= 0 {
		attempts = 5
	}
	var lastMsg string
	var lastStatus int
	for i := 0; i < attempts; i++ {
		acct, release, err := h.pool.AcquireForSession(probe.Model, convID)
		if err != nil {
			break
		}
		rc, status, raw, err := h.up.ChatStream(r.Context(), acct, body, clientIP, meta)
		if err == nil && rc == nil {
			// Defensive: a success status with no body would panic the relay.
			err = &upstream.Error{Kind: upstream.ErrClient, Status: status, Msg: "upstream returned no body"}
		}
		if err == nil {
			h.relay(w, r, acct.UID, probe.Model, release, rc, probe.Stream)
			return
		}
		release()

		var ue *upstream.Error
		kind := upstream.ErrClient
		retryAfter := time.Duration(0)
		if errors.As(err, &ue) {
			kind = ue.Kind
			retryAfter = ue.RetryAfter
		}
		// The policy lives in the pool: it owns the state being mutated, and it
		// is the only place that knows the configured cooldown durations.
		_, retry := h.pool.ApplyUpstreamError(acct.UID, kind, retryAfter, probe.Model)
		if status >= 400 {
			lastStatus = status
			if len(raw) > 0 {
				lastMsg = strings.TrimSpace(string(raw))
			}
		}
		log.Printf("WARN: [chat] acct=%s kind=%s retry=%v status=%d", acct.UID, kind, retry, status)
		if !retry {
			h.writeUpstreamError(w, status, kind, raw, err)
			return
		}
	}
	if lastMsg != "" {
		log.Printf("WARN: [chat] giving up after %d attempts: %s", attempts, logfmt.Truncate(lastMsg, 200))
	}
	if lastStatus == http.StatusTooManyRequests {
		writeError(w, http.StatusTooManyRequests, "upstream_rate_limited", "all accounts are rate limited upstream")
		return
	}
	if lastStatus >= 500 {
		writeError(w, http.StatusBadGateway, "upstream_unavailable", "every account failed with an upstream error")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "no_healthy_account",
		"no account could serve this request")
}

func (h *chatHandler) relay(w http.ResponseWriter, r *http.Request, uid, model string, release func(), rc io.ReadCloser, stream bool) {
	defer func() {
		rc.Close()
		release()
	}()
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		err := upstream.StreamObserved(w, rc, func(u upstream.Usage) {
			h.recordUsage(uid, model, u)
		})
		if err != nil {
			if upstream.IsEmptyStreamError(err) {
				log.Printf("WARN: [chat] acct=%s: empty upstream stream", uid)
				h.pool.Fail(uid, time.Minute, "empty stream")
				return
			}
			if upstream.IsTruncatedStreamError(err) {
				// The client already has a 200 and a partial body, but the
				// account should still be counted as a failure: a stream that
				// dies mid-flight is not a success.
				log.Printf("WARN: [chat] acct=%s: truncated upstream stream", uid)
				h.pool.Fail(uid, 0, "truncated stream")
				return
			}
			log.Printf("WARN: [chat] acct=%s: stream relay: %v", uid, err)
			return
		}
		h.pool.Success(uid)
		return
	}
	out, err := upstream.Aggregate(rc)
	if err != nil {
		if upstream.IsEmptyStreamError(err) {
			h.pool.Fail(uid, time.Minute, "empty stream")
		} else if upstream.IsTruncatedStreamError(err) {
			h.pool.Fail(uid, 0, "truncated stream")
		}
		writeError(w, http.StatusBadGateway, "upstream_stream", "upstream stream ended without a usable response")
		return
	}
	if u, ok := upstream.UsageFromResponse(out); ok {
		h.recordUsage(uid, model, u)
	}
	h.pool.Success(uid)
	writeJSON(w, http.StatusOK, out)
}

// recordUsage files one request's upstream usage. A failure is logged, never
// surfaced: the response the client is waiting for must not depend on a stats
// write.
func (h *chatHandler) recordUsage(uid, model string, u upstream.Usage) {
	if h.usage == nil || !u.Observed {
		return
	}
	err := h.usage.RecordUsage(store.UsageObservation{
		At:      time.Now(),
		Model:   model,
		Account: uid,

		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		CacheHitTokens:   u.CacheHitTokens,
		CacheMissTokens:  u.CacheMissTokens,
		CacheWriteTokens: u.CacheWriteTokens,

		Credit:    u.Credit,
		HasCredit: u.HasCredit,
	})
	if err != nil {
		log.Printf("WARN: [usage] acct=%s model=%s: %v", uid, model, err)
	}
}

func (h *chatHandler) writeUpstreamError(w http.ResponseWriter, status int, kind upstream.ErrKind, raw []byte, err error) {
	if status == 0 {
		writeError(w, http.StatusBadGateway, "upstream_transport", err.Error())
		return
	}
	// Preserve the upstream message: clients and the human reading the log need
	// the original text, not a paraphrase.
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = err.Error()
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "upstream_error",
			"code":    kind.String(),
		},
	})
}

// turnRequestID derives one id per user turn so that retries, tool-call loops
// and account rotations within a turn all aggregate upstream; a body without a
// user message falls back to a random id.
func turnRequestID(body []byte, conversationID string) string {
	if key := session.TurnKey(body); key != "" {
		// Include the conversation: two unrelated chats starting with the same
		// text ("你好") must not derive the same request id.
		return session.RequestIDForKey("turn:" + conversationID + ":" + key)
	}
	return session.NewMessageID()
}
