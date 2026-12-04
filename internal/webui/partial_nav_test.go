package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A Datastar request to a page route is a sidebar navigation: the answer is a
// pair of patch events for the main slot and the sidebar, never a document.
func TestPageRoutesAnswerDatastarWithPatches(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	for name, v := range views {
		t.Run(name, func(t *testing.T) {
			rec := getDatastar(t, s, cookie, "/ui/"+name)
			events := assertSSEResponse(t, rec)
			body := rec.Body.String()
			for _, document := range []string{"<html", "<!doctype", "<head", "<body"} {
				if strings.Contains(body, document) {
					t.Fatalf("partial response carries %q: %s", document, body)
				}
			}

			main := patchFor(t, events, "#main")
			if main.fields["mergeMode"] != "inner" {
				t.Fatalf("#main merge mode = %q, want inner", main.fields["mergeMode"])
			}
			// The client applies an `inner` merge as one innerHTML assignment per
			// top-level node, so a body that starts with <style> gets its
			// stylesheet overwritten by the element after it. That is how every
			// page-local <style> vanished on navigation; all CSS now lives in
			// the shell's one stylesheet.
			if body := strings.TrimSpace(main.fields["fragments"]); strings.HasPrefix(body, "<style") {
				t.Fatalf("#main fragment starts with a top-level <style>: %s", excerpt(body, "<"))
			}
			if !strings.Contains(main.fields["fragments"], "<h1>"+v.title+"</h1>") {
				t.Fatalf("#main fragment does not carry the %s body: %s", name, main.fields["fragments"])
			}

			// The topbar is never re-rendered as a whole, so the breadcrumb needs
			// its own patch or it keeps naming the first view for the rest of the
			// session.
			crumb := patchFor(t, events, "#crumb-view")
			if crumb.fields["mergeMode"] != "outer" {
				t.Fatalf("#crumb-view merge mode = %q, want outer", crumb.fields["mergeMode"])
			}
			if want := `<b id="crumb-view">` + v.title + `</b>`; crumb.fields["fragments"] != want {
				t.Fatalf("#crumb-view fragment = %q, want %q", crumb.fields["fragments"], want)
			}

			nav := patchFor(t, events, "#nav")
			if nav.fields["mergeMode"] != "morph" {
				t.Fatalf("#nav merge mode = %q, want morph", nav.fields["mergeMode"])
			}
			navHTML := nav.fields["fragments"]
			for _, want := range []string{
				`data-view="` + name + `"`,
				`data-path="/ui/` + name + `"`,
				`data-doc-title="` + v.title + ` · WorkBuddy 网关"`,
				`href="/ui/` + name + `" aria-current="page"`,
			} {
				if !strings.Contains(navHTML, want) {
					t.Fatalf("#nav fragment missing %q: %s", want, navHTML)
				}
			}
			if n := strings.Count(navHTML, `aria-current="page"`); n != 1 {
				t.Fatalf("#nav highlights %d entries, want 1", n)
			}
		})
	}
}

// The same routes without the Datastar header keep rendering whole documents.
func TestPageRoutesStillRenderDocuments(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	for name := range views {
		rec := get(t, s, "/ui/"+name, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("/ui/%s status = %d, want 200", name, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("/ui/%s content-type = %q, want text/html", name, ct)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "<html") || !strings.Contains(body, "</html>") {
			t.Fatalf("/ui/%s is not a whole document", name)
		}
	}
}

// A fragment request has no session: the answer must be a status the client can
// turn into a full-page login, not a document pasted into the main slot.
func TestPageFragmentNeedsSession(t *testing.T) {
	s, _ := newServer(t)
	req := httptest.NewRequest(http.MethodGet, "/ui/accounts", nil)
	req.Header.Set(datastarRequestHeader, "true")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("anonymous fragment carried a document: %s", rec.Body.String())
	}
}

// The unknown-route 404 survives content negotiation.
func TestUnknownViewDatastarIs404(t *testing.T) {
	s, _ := newServer(t)
	rec := getDatastar(t, s, login(t, s), "/ui/nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// The credits account filter is the one in-page action on a page route. It
// keeps its ledger-only patch; only the navigation (no ?account=) gets the
// main-slot patch.
func TestCreditsFilterIsNotANavigation(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)

	nav := assertSSEResponse(t, getDatastar(t, s, cookie, "/ui/credits"))
	if _, ok := findPatch(nav, "#main"); !ok {
		t.Fatal("credits navigation did not patch #main")
	}

	filter := assertSSEResponse(t, getDatastar(t, s, cookie, "/ui/credits?account=acc-1"))
	if _, ok := findPatch(filter, "#credits-ledger"); !ok {
		t.Fatal("account filter did not patch #credits-ledger")
	}
	if _, ok := findPatch(filter, "#main"); ok {
		t.Fatal("account filter replaced the whole main slot")
	}
}

// findPatch returns the merge event for one selector without failing the test,
// which is what an assertion on the absence of a patch needs.
func findPatch(events []sseEvent, selector string) (sseEvent, bool) {
	for _, e := range events {
		if e.name == "datastar-merge-fragments" && e.fields["selector"] == selector {
			return e, true
		}
	}
	return sseEvent{}, false
}
