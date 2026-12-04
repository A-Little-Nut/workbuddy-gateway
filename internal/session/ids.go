// Package session derives the identifiers the gateway puts on upstream
// requests: conversation-level and message-level keys.
package session

import (
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
)

// deriveSalt is a per-process random salt. Deriving aggregation ids from
// client-controlled content without it would let anyone who knows the prompt
// compute — and correlate — the id the gateway sent upstream.
var deriveSalt = NewMessageID()

// RequestIDForKey derives a stable id for a key. Same key, same value for the
// life of the process; an empty key produces a fresh id.
func RequestIDForKey(key string) string {
	if key == "" {
		return NewMessageID()
	}
	sum := sha256.Sum256([]byte(deriveSalt + "|" + key))
	return hex.EncodeToString(sum[:16])
}

// ResolveConversationID reads the client's conversation id. It deliberately
// does not fall back to a user id: this header means "conversation", and a
// user-level value would merge unrelated conversations upstream.
func ResolveConversationID(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	if meta, ok := obj["metadata"].(map[string]any); ok {
		for _, k := range []string{"conversation_id", "conversationId"} {
			if v, _ := meta[k].(string); v != "" {
				return v
			}
		}
	}
	for _, k := range []string{"conversation_id", "conversationId"} {
		if v, _ := obj[k].(string); v != "" {
			return v
		}
	}
	return ""
}

// ConversationIDForHeaders returns the X-Conversation-ID to send: the client's
// value when present, otherwise one derived from the first user message so that
// a client without ids still aggregates to one conversation instead of being
// rejected with 11-128 "conversation id missing".
func ConversationIDForHeaders(body []byte, sessKey string) string {
	if v := ResolveConversationID(body); v != "" {
		return v
	}
	if anchor := firstUserSignature(body); anchor != "" {
		return RequestIDForKey("conv:" + anchor)
	}
	if sessKey != "" {
		return RequestIDForKey("conv:" + sessKey)
	}
	return NewMessageID()
}

// TurnKey identifies one user turn: the position and content of the last user
// message. Within a turn — tool-call loops, retries across accounts — it stays
// constant; the next message changes it.
func TurnKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var obj struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	for i := len(obj.Messages) - 1; i >= 0; i-- {
		if obj.Messages[i].Role != "user" {
			continue
		}
		if sig := contentSignature(obj.Messages[i].Content); sig != "" {
			return fmt.Sprintf("u%d:%s", i, sig)
		}
		return ""
	}
	return ""
}

func firstUserSignature(body []byte) string {
	var obj struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	for _, m := range obj.Messages {
		if m.Role == "user" {
			return contentSignature(m.Content)
		}
	}
	return ""
}

// contentSignature signs a message body deterministically. Text parts join
// verbatim; non-text parts contribute their type plus a short digest, because
// inline base64 images would otherwise blow up the hash input.
func contentSignature(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	switch s[0] {
	case '"':
		var str string
		if json.Unmarshal(raw, &str) != nil {
			return ""
		}
		return str
	case '[':
		var parts []struct {
			Type string          `json:"type"`
			Text string          `json:"text"`
			Raw  json.RawMessage `json:"-"`
		}
		if json.Unmarshal(raw, &parts) != nil {
			return ""
		}
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" {
				b.WriteString(p.Text)
				continue
			}
			sum := sha256.Sum256([]byte(p.Text))
			b.WriteString("[" + p.Type + ":" + hex.EncodeToString(sum[:4]) + "]")
		}
		return b.String()
	}
	return ""
}

// NewMessageID returns 32 hex characters. The upstream client sends one per
// message as X-Conversation-Message-ID / X-Request-ID and uses it as the B3
// span source, so the shape matters more than the entropy source.
func NewMessageID() string {
	b := make([]byte, 16)
	if _, err := cryptorand.Read(b); err == nil {
		return hex.EncodeToString(b)
	}
	return fmt.Sprintf("%016x%016x", uint64(rand.Uint64())|1, rand.Uint64())
}
