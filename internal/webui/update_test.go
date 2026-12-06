package webui

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/updater"
)

func makeTestUpdateZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpdateCheckAndApplyEndToEnd(t *testing.T) {
	newBin := []byte("updated-wb2api-binary")
	zipName := "workbuddy-gateway-v9.9.0-windows-amd64.zip"
	zipBytes := makeTestUpdateZip(t, map[string][]byte{"wb2api.exe": newBin})
	sum := sha256.Sum256(zipBytes)
	sumHex := hex.EncodeToString(sum[:])

	var gh *httptest.Server
	gh = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v9.9.0",
				"html_url": gh.URL + "/releases/tag/v9.9.0",
				"body":     "Fixes and improvements",
				"assets": []map[string]any{
					{"name": zipName, "browser_download_url": gh.URL + "/dl/" + zipName, "size": len(zipBytes)},
					{"name": "checksums.txt", "browser_download_url": gh.URL + "/dl/checksums.txt"},
				},
			})
		case "/dl/checksums.txt":
			fmt.Fprintf(w, "%s  %s\n", sumHex, zipName)
		case "/dl/" + zipName:
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	exePath := filepath.Join(t.TempDir(), "wb2api.exe")
	if err := os.WriteFile(exePath, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	var restarted atomic.Bool
	upd := updater.New(updater.Options{
		Repo:           "o/r",
		APIBaseURL:     gh.URL,
		CurrentVersion: "v1.2.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		IsGUI:          true,
		ExecutablePath: exePath,
		OnRestart:      func() { restarted.Store(true) },
	})

	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", Nickname: "Primary"}})
	s, err := New(Options{
		Pool:         p,
		PasswordHash: hash,
		SessionTTL:   time.Hour,
		Secret:       []byte("0123456789abcdef0123456789abcdef"),
		Updater:      upd,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	cookie := login(t, s)
	ov := get(t, s, "/ui/overview", cookie)
	if ov.Code != http.StatusOK {
		t.Fatalf("overview status = %d", ov.Code)
	}
	ovBody := ov.Body.String()
	if !strings.Contains(ovBody, "update-dialog") || !strings.Contains(ovBody, "检查更新") {
		t.Fatalf("overview missing update UI")
	}
	sess, ok := s.currentSession(&http.Request{Header: http.Header{"Cookie": {cookie.String()}}})
	if !ok || sess.csrf == "" {
		t.Fatal("empty csrf")
	}

	// Missing CSRF must be rejected.
	bad := postDatastar(t, s, cookie, "/ui/update/check", url.Values{})
	if bad.Code != http.StatusForbidden {
		t.Fatalf("check without csrf status = %d, want 403", bad.Code)
	}

	// Check finds v9.9.0 and patches both update panel and sidebar.
	chk := postDatastar(t, s, cookie, "/ui/update/check", url.Values{"csrf": {sess.csrf}})
	if chk.Code != http.StatusOK {
		t.Fatalf("check status = %d", chk.Code)
	}
	chkBody := chk.Body.String()
	if !strings.Contains(chkBody, "v9.9.0") || !strings.Contains(chkBody, "立即更新并重启") || !strings.Contains(chkBody, "#sidebar-update") {
		t.Fatalf("unexpected check SSE body: %s", chkBody)
	}

	// Trigger background apply and poll until restarted.
	appRes := postDatastar(t, s, cookie, "/ui/update/apply", url.Values{"csrf": {sess.csrf}})
	if appRes.Code != http.StatusOK {
		t.Fatalf("apply status = %d", appRes.Code)
	}
	if !strings.Contains(appRes.Body.String(), "wbPollUpdate()") {
		t.Fatalf("expected wbPollUpdate script, got: %s", appRes.Body.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if restarted.Load() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !restarted.Load() {
		t.Fatal("expected OnRestart callback to fire")
	}
	gotBin, err := os.ReadFile(exePath)
	if err != nil || !bytes.Equal(gotBin, newBin) {
		t.Fatalf("replaced binary mismatch: err=%v got=%q", err, gotBin)
	}

	stRes := getDatastar(t, s, cookie, "/ui/update/status")
	if stRes.Code != http.StatusOK {
		t.Fatalf("status = %d", stRes.Code)
	}
	if !strings.Contains(stRes.Body.String(), "wbWaitForRestart()") {
		t.Fatalf("expected wbWaitForRestart script, got: %s", stRes.Body.String())
	}
}
