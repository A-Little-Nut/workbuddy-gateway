package webui

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/a-h/templ"
)

// nopBody is an empty page body: the shell is compared on its own markup.
type nopBody struct{}

func (nopBody) Render(context.Context, io.Writer) error { return nil }

// The templ shell still exposes the helpers every page's inline script calls.
func TestShellKeepsClientHelpers(t *testing.T) {
	var doc bytes.Buffer
	if err := Shell(ShellData{Title: "x"}, nopBody{}).Render(context.Background(), &doc); err != nil {
		t.Fatal(err)
	}
	got := doc.String()
	for _, want := range []string{
		`id="toast-host"`,
		"window.wbToggleTheme",
		"window.wbToggleNav",
		"window.wbToast",
		`type="module" src="/ui/static/datastar.js"`,
		`aria-label="面包屑"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("shell missing %q", want)
		}
	}
	// Every view gets a nav entry; the shell must not hard-code one as active.
	for _, href := range []string{"/ui/overview", "/ui/accounts", "/ui/models", "/ui/tasks", "/ui/credits", "/ui/settings"} {
		if !strings.Contains(got, `href="`+href+`"`) {
			t.Fatalf("shell has no nav entry for %s", href)
		}
	}
	if strings.Contains(got, `class="uk-active"`) {
		t.Fatal("a shell rendered for an unknown view highlighted a nav entry")
	}
}

// The shell marks exactly one entry active, and only for the requested view.
func TestShellHighlightsCurrentView(t *testing.T) {
	var doc bytes.Buffer
	if err := Shell(ShellData{View: "credits"}, nopBody{}).Render(context.Background(), &doc); err != nil {
		t.Fatal(err)
	}
	got := doc.String()
	if n := strings.Count(got, `class="uk-active"`); n != 1 {
		t.Fatalf("active entries = %d, want 1", n)
	}
	if !strings.Contains(got, `<li class="uk-active"><a href="/ui/credits" aria-current="page">`) {
		t.Fatal("the active entry is not the requested view")
	}
	if n := strings.Count(got, `aria-current="page"`); n != 1 {
		t.Fatalf("aria-current entries = %d, want 1", n)
	}
}

var _ templ.Component = nopBody{}
