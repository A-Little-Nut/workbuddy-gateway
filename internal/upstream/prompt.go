package upstream

import (
	"encoding/json"
	"strings"
)

// Prompt modes understood by ApplyPrompt. They mirror config.Prompt* without
// importing config here, so the wire layer stays independent of the loader.
const (
	promptOff      = "off"
	promptAppend   = "append"
	promptOverride = "override"
)

// ApplyPrompt rewrites the system message of a chat body.
//
// It runs after the fingerprint sanitiser: the client's own system text has
// already been made upstream-compatible by then, so appending to it keeps both
// the client's instructions and the operator's. Rules:
//
//   - off (or empty): body returned unchanged, byte for byte.
//   - append: the text is added as one trailing sentence to every system
//     message; when there is no system message, one is inserted at the front.
//   - override: every system message is replaced by the text, and duplicates
//     collapse to a single message at the position of the first one.
//
// A body that is not JSON with a messages array is returned unchanged: the
// gateway does not guess at malformed input, the upstream rejects it.
func ApplyPrompt(body []byte, mode, text string) []byte {
	mode = strings.ToLower(strings.TrimSpace(mode))
	text = strings.TrimSpace(text)
	if mode == "" || mode == promptOff || text == "" {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return body
	}

	switch mode {
	case promptAppend:
		appended := false
		for _, m := range msgs {
			msg, ok := m.(map[string]any)
			if !ok || !isSystemRole(msg) {
				continue
			}
			msg["content"] = joinPrompt(contentOf(msg), text)
			appended = true
		}
		if !appended {
			msgs = append([]any{map[string]any{"role": "system", "content": text}}, msgs...)
		}
	case promptOverride:
		out := make([]any, 0, len(msgs)+1)
		placed := false
		for _, m := range msgs {
			msg, ok := m.(map[string]any)
			if !ok || !isSystemRole(msg) {
				out = append(out, m)
				continue
			}
			if placed {
				continue // collapse duplicate system messages
			}
			out = append(out, map[string]any{"role": "system", "content": text})
			placed = true
		}
		if !placed {
			out = append([]any{map[string]any{"role": "system", "content": text}}, out...)
		}
		msgs = out
	default:
		return body
	}

	obj["messages"] = msgs
	encoded, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return encoded
}

func isSystemRole(msg map[string]any) bool {
	role, _ := msg["role"].(string)
	return strings.EqualFold(strings.TrimSpace(role), "system")
}

// contentOf flattens a message body to text. Content parts (the array form used
// for images) are concatenated by their text fields; anything else is dropped
// rather than serialised into the prompt.
func contentOf(msg map[string]any) string {
	switch c := msg["content"].(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, part := range c {
			p, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := p["text"].(string); ok && t != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(t)
			}
		}
		return b.String()
	default:
		return ""
	}
}

func joinPrompt(existing, extra string) string {
	existing = strings.TrimRight(existing, "\n")
	if existing == "" {
		return extra
	}
	return existing + "\n\n" + extra
}
