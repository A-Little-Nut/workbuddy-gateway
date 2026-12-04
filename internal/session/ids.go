// Package session derives the identifiers the gateway puts on upstream
// requests: conversation-level and message-level keys.
package session

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"fmt"
	"math/rand"
)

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
