package webui

import (
	"fmt"
	"net/http"
	"strings"
)

// The admin UI talks to Datastar over SSE: an action request carries
// "Datastar-Request: true" and the handler answers with a stream of patch
// events instead of a redirect or a full page. That header is the whole
// content negotiation — a plain form post still gets a 303, which keeps the
// legacy daisyUI pages and non-JS clients working.
const datastarRequestHeader = "Datastar-Request"

// wantsDatastar reports whether the caller expects patch events.
func wantsDatastar(r *http.Request) bool {
	return r.Header.Get(datastarRequestHeader) == "true"
}

// sseWriter writes one Datastar response. Every event is emitted on demand and
// the stream ends when the handler returns; the browser treats a clean end as
// "this patch batch is complete" and does not retry.
type sseWriter struct{ w http.ResponseWriter }

// newSSE sets the headers the browser needs to read the body as an event
// stream. X-Accel-Buffering stops reverse proxies from holding the events back
// until the handler returns.
func newSSE(w http.ResponseWriter) *sseWriter {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	return &sseWriter{w: w}
}

// mergeFragments emits one datastar-merge-fragments event. An SSE field cannot
// carry a newline, so every line of the fragment becomes its own `data:
// fragments …` line and the client joins them back with "\n". mode is one of
// "outer" (replace the matched element), "inner" (replace its children) or a
// Datastar merge mode such as "morph".
func (s *sseWriter) mergeFragments(selector, mode, fragment string) {
	fmt.Fprint(s.w, "event: datastar-merge-fragments\n")
	fmt.Fprintf(s.w, "data: selector %s\n", selector)
	fmt.Fprintf(s.w, "data: mergeMode %s\n", mode)
	for _, line := range strings.Split(strings.TrimSuffix(fragment, "\n"), "\n") {
		fmt.Fprintf(s.w, "data: fragments %s\n", line)
	}
	fmt.Fprint(s.w, "\n")
}

// executeScript emits one datastar-execute-script event. The client appends the
// script to <head>, runs it, and removes the element again. The script must stay
// on one line: an SSE data field cannot carry a newline.
func (s *sseWriter) executeScript(script string) {
	fmt.Fprint(s.w, "event: datastar-execute-script\n")
	fmt.Fprintf(s.w, "data: script %s\n", script)
	fmt.Fprint(s.w, "\n")
}
