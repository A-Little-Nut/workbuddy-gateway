package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/session"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

const maxBodyBytes = 32 << 20

// chatHandler owns the request path: pick an account, forward, relay, and turn
// failures into cooldowns.
type chatHandler struct {
	pool *pool.Pool
	up   *upstream.Client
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

	meta := upstream.ChatMeta{
		ConversationID:        conversationID(body),
		ConversationRequestID: session.NewMessageID(),
	}
	clientIP := upstream.ExtractClientIP(r)

	attempts := h.maxAttempts
	if attempts <= 0 {
		attempts = 5
	}
	var lastMsg string
	for i := 0; i < attempts; i++ {
		acct, release, err := h.pool.Acquire()
		if err != nil {
			break
		}
		rc, status, raw, err := h.up.ChatStream(r.Context(), acct, body, clientIP, meta)
		if err == nil {
			h.relay(w, r, acct.UID, release, rc, probe.Stream)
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
		cooldown, retry := h.policy(kind, retryAfter)
		if cooldown > 0 {
			h.pool.Fail(acct.UID, cooldown, kind.String())
		}
		if kind == upstream.ErrSessionDead || kind == upstream.ErrAuthRejected {
			h.pool.Disable(acct.UID, false, kind.String())
		}
		if status >= 400 && len(raw) > 0 {
			lastMsg = strings.TrimSpace(string(raw))
		}
		log.Printf("WARN: [chat] acct=%s kind=%s retry=%v status=%d", acct.UID, kind, retry, status)
		if !retry {
			h.writeUpstreamError(w, status, kind, raw, err)
			return
		}
	}
	if lastMsg != "" {
		log.Printf("WARN: [chat] giving up after %d attempts: %s", attempts, truncate(lastMsg, 200))
	}
	writeError(w, http.StatusServiceUnavailable, "no_healthy_account",
		"no account could serve this request")
}

// policy maps an error kind to a cooldown and to whether another account may be
// tried. Request-level errors are never retried: the same body fails everywhere.
func (h *chatHandler) policy(kind upstream.ErrKind, retryAfter time.Duration) (time.Duration, bool) {
	switch kind {
	case upstream.ErrHardCredit:
		return 6 * time.Hour, true
	case upstream.ErrSoftRate:
		if retryAfter > 0 {
			return retryAfter, true
		}
		return 10 * time.Minute, true
	case upstream.ErrWafBlock:
		return 5 * time.Minute, true
	case upstream.ErrNotFound:
		return time.Minute, true
	case upstream.ErrServer:
		return time.Minute, true
	case upstream.ErrAccountFault:
		return 30 * time.Minute, true
	case upstream.ErrSessionDead, upstream.ErrAuthRejected:
		return 0, true
	case upstream.ErrModelBlocked:
		return 10 * time.Minute, true
	case upstream.ErrUpstreamQueue:
		return 0, false
	default:
		// ErrPromptTooLong, ErrImageInvalid, ErrContentBlocked, ErrBadParams,
		// ErrToolCallMismatch, ErrEmptyMessage, ErrFallbackModelMissing, ErrClient:
		// the request is at fault, the account is not.
		return 0, false
	}
}

func (h *chatHandler) relay(w http.ResponseWriter, r *http.Request, uid string, release func(), rc io.ReadCloser, stream bool) {
	defer func() {
		rc.Close()
		release()
	}()
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		if err := upstream.Stream(w, rc); err != nil {
			if upstream.IsEmptyStreamError(err) {
				log.Printf("WARN: [chat] acct=%s: empty upstream stream", uid)
				h.pool.Fail(uid, time.Minute, "empty stream")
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
		}
		writeError(w, http.StatusBadGateway, "upstream_stream", "upstream stream ended without a usable response")
		return
	}
	h.pool.Success(uid)
	writeJSON(w, http.StatusOK, out)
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

// conversationID mirrors the upstream client's precedence: metadata id, then
// prompt_cache_key, then a hash of the first user message so that multi-turn
// requests without any id still keep to one account.
func conversationID(body []byte) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	if meta, ok := obj["metadata"].(map[string]any); ok {
		for _, k := range []string{"conversation_id", "conversationId"} {
			if v, ok := meta[k].(string); ok && v != "" {
				return v
			}
		}
	}
	for _, k := range []string{"conversation_id", "conversationId", "prompt_cache_key"} {
		if v, ok := obj[k].(string); ok && v != "" {
			return v
		}
	}
	msgs, _ := obj["messages"].([]any)
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok || msg["role"] != "user" {
			continue
		}
		text, _ := msg["content"].(string)
		if text == "" {
			continue
		}
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:16])
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
