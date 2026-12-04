package upstream

import (
	"encoding/json"
	"testing"
)

func decodeMessages(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	raw, ok := obj["messages"].([]any)
	if !ok {
		t.Fatalf("messages missing: %s", body)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, m := range raw {
		out = append(out, m.(map[string]any))
	}
	return out
}

// off must be a byte-for-byte passthrough: the gateway must not re-encode a
// body it has no instruction to touch.
func TestApplyPromptOffIsPassthrough(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	if got := ApplyPrompt(body, "off", "x"); string(got) != string(body) {
		t.Fatalf("off changed the body: %s", got)
	}
	if got := ApplyPrompt(body, "", "x"); string(got) != string(body) {
		t.Fatalf("empty mode changed the body: %s", got)
	}
	if got := ApplyPrompt(body, "append", "   "); string(got) != string(body) {
		t.Fatalf("blank text changed the body: %s", got)
	}
}

func TestApplyPromptAppendKeepsClientText(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"client rules"},{"role":"user","content":"hi"}]}`)
	got := decodeMessages(t, ApplyPrompt(body, "append", "operator rules"))
	if len(got) != 2 {
		t.Fatalf("messages = %d, want 2 (append must not add a message)", len(got))
	}
	if c := got[0]["content"].(string); c != "client rules\n\noperator rules" {
		t.Fatalf("system content = %q", c)
	}
}

func TestApplyPromptAppendInsertsWhenMissing(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	got := decodeMessages(t, ApplyPrompt(body, "append", "operator rules"))
	if len(got) != 2 || got[0]["role"] != "system" || got[0]["content"] != "operator rules" {
		t.Fatalf("messages = %#v", got)
	}
}

func TestApplyPromptOverrideReplacesAndCollapses(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"system","content":"old one"},
		{"role":"user","content":"hi"},
		{"role":"system","content":"old two"}]}`)
	got := decodeMessages(t, ApplyPrompt(body, "override", "only this"))
	if len(got) != 2 {
		t.Fatalf("messages = %d, want 2 after collapsing", len(got))
	}
	if got[0]["content"] != "only this" || got[1]["content"] != "hi" {
		t.Fatalf("messages = %#v", got)
	}
}

func TestApplyPromptOverrideInsertsWhenMissing(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	got := decodeMessages(t, ApplyPrompt(body, "override", "only this"))
	if len(got) != 2 || got[0]["content"] != "only this" {
		t.Fatalf("messages = %#v", got)
	}
}

// Content parts (the array form) are flattened to their text, and the other
// keys of the request survive untouched.
func TestApplyPromptHandlesContentParts(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":[{"type":"text","text":"part a"},{"type":"text","text":"part b"}]}]}`)
	out := ApplyPrompt(body, "append", "tail")
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if obj["model"] != "m" {
		t.Fatalf("model lost: %v", obj["model"])
	}
	msgs := decodeMessages(t, out)
	if c := msgs[0]["content"].(string); c != "part a\npart b\n\ntail" {
		t.Fatalf("content = %q", c)
	}
}

// A malformed body is not guessed at.
func TestApplyPromptIgnoresNonJSON(t *testing.T) {
	body := []byte(`not json`)
	if got := ApplyPrompt(body, "append", "x"); string(got) != string(body) {
		t.Fatalf("malformed body changed: %s", got)
	}
	noMsgs := []byte(`{"model":"m"}`)
	if got := ApplyPrompt(noMsgs, "override", "x"); string(got) != string(noMsgs) {
		t.Fatalf("body without messages changed: %s", got)
	}
}
