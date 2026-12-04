package upstream

import "testing"

// The channel code appears in two spellings (quoted with a hyphen, and the
// unquoted 11128 the upstream occasionally emits), and the verdict also needs
// one of the text markers. Both spellings must reach the same decision.
func TestIsChannelCheckRecognisesBothCodeSpellings(t *testing.T) {
	for _, body := range []string{
		`{"code":"11-128","msg":"渠道校验未通过"}`,
		`{"code":11128,"msg":"channel verification required"}`,
		`{"code":11128,"msg":"official client required"}`,
	} {
		if !IsChannelCheck(body) {
			t.Errorf("not recognised: %s", body)
		}
	}
	for _, body := range []string{
		`{"code":11140,"msg":"credit exhausted"}`,
		`{"code":11128,"msg":"something else"}`,
	} {
		if IsChannelCheck(body) {
			t.Errorf("false positive: %s", body)
		}
	}
}
