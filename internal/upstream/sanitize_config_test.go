package upstream

import (
	"strings"
	"testing"
)

// resetSanitize clears the process-wide extra lists after a test. They are
// package state because every outbound payload passes through package-level
// helpers, so a test that leaves them set changes the next test's behaviour.
func resetSanitize(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { ConfigureSanitize(nil, nil) })
}

// The two config keys have to reach the wire path: an operator adds a phrase
// the upstream started blocking, and the very next request must no longer carry
// it. The body goes through the same entry point the chat client uses.
func TestConfigureSanitizeAppliesExtraTerms(t *testing.T) {
	resetSanitize(t)
	ConfigureSanitize(nil, nil)

	const feature = "custom-fingerprint-phrase-xyz"
	const replacement = "custom fingerprint phrase xyz"
	body := []byte(`{"model":"deepseek-v3.1","messages":[{"role":"system","content":"before custom-fingerprint-phrase-xyz after"}]}`)

	// Baseline: nothing configured, so the payload goes out as it came in.
	if out := PrepareBodyOptWithEffortsAndDefault(body, true, nil, nil); !strings.Contains(string(out), feature) {
		t.Fatalf("baseline rewrite ran without a configured feature: %s", out)
	}

	ConfigureSanitize([]string{"  " + feature + "  "}, [][2]string{{feature, replacement}})
	if f, r := SanitizeExtraCounts(); f != 1 || r != 1 {
		t.Fatalf("active extras = %d features / %d rewrites, want 1/1 (entries are trimmed, not dropped)", f, r)
	}

	out := string(PrepareBodyOptWithEffortsAndDefault(body, true, nil, nil))
	if strings.Contains(out, feature) {
		t.Fatalf("the configured feature still reached the upstream: %s", out)
	}
	if !strings.Contains(out, replacement) {
		t.Fatalf("the configured rewrite did not apply: %s", out)
	}
	// Everything else in the message stays put: the rewrite is literal and
	// only touches the phrase it names.
	if !strings.Contains(out, "before ") || !strings.Contains(out, " after") {
		t.Fatalf("surrounding text was lost: %s", out)
	}
}

// ConfigureSanitize installs a whole table, not a delta: a second call must not
// leave the first call's words behind, and entries that cannot do anything are
// dropped instead of travelling into the hot path.
func TestConfigureSanitizeReplacesAndDropsNoOps(t *testing.T) {
	resetSanitize(t)

	ConfigureSanitize(
		[]string{"alpha-word", "   ", "beta-word"},
		[][2]string{{"alpha-word", "alpha word"}, {"", "orphan"}, {"beta-word", "beta-word"}, {"beta-word", "beta word"}},
	)
	if f, r := SanitizeExtraCounts(); f != 2 || r != 2 {
		t.Fatalf("active extras = %d/%d, want 2 features and 2 rewrites", f, r)
	}

	ConfigureSanitize([]string{"gamma-word"}, nil)
	if f, r := SanitizeExtraCounts(); f != 1 || r != 0 {
		t.Fatalf("second call left the first table behind: %d/%d", f, r)
	}

	ConfigureSanitize(nil, nil)
	if f, r := SanitizeExtraCounts(); f != 0 || r != 0 {
		t.Fatalf("clearing the table left %d/%d", f, r)
	}
}

// The settings page shows the compiled-in lists read-only. The accessors hand
// out copies so a page render cannot mutate the table the request path uses.
func TestBuiltinSanitizeListsAreCopies(t *testing.T) {
	features := BuiltinSanitizeFeatures()
	rewrites := BuiltinSanitizeRewrites()
	if len(features) == 0 || len(rewrites) == 0 {
		t.Fatalf("built-in tables are empty: %d features, %d rewrites", len(features), len(rewrites))
	}
	features[0] = "clobbered"
	rewrites[0] = [2]string{"clobbered", "clobbered"}
	if got := BuiltinSanitizeFeatures()[0]; got == "clobbered" {
		t.Fatal("BuiltinSanitizeFeatures handed out the live slice")
	}
	if got := BuiltinSanitizeRewrites()[0]; got[0] == "clobbered" {
		t.Fatal("BuiltinSanitizeRewrites handed out the live slice")
	}
	// The table itself must stay a real from≠to rewrite; a self-replacement
	// would silently do nothing on every request.
	for i, rw := range BuiltinSanitizeRewrites() {
		if rw[0] == "" || rw[0] == rw[1] {
			t.Fatalf("built-in rewrite %d is a no-op: %#v", i, rw)
		}
	}
}

// The first built-in rewrite is the one the settings page shows at the top of
// its table; it must actually change the sentence, not just be a non-empty
// pair.
func TestFirstBuiltinRewriteApplies(t *testing.T) {
	resetSanitize(t)
	rw := BuiltinSanitizeRewrites()[0]
	in := "before " + rw[0] + " after"
	want := "before " + rw[1] + " after"
	if got := sanitizeText(in); got != want {
		t.Fatalf("first built-in rewrite did not apply:\n in: %q\nout: %q\nwant: %q", in, got, want)
	}
	if rw[0] == rw[1] {
		t.Fatalf("first built-in rewrite is a no-op: %#v", rw)
	}
}
