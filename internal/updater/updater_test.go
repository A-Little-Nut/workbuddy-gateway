package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func makeZipArchive(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func makeTarGzArchive(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, data := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestCheckVersionComparisonAndPlatform(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v1.3.0",
			"html_url": "https://github.com/o/r/releases/tag/v1.3.0",
			"body":     "New features",
			"assets": []map[string]any{
				{"name": "workbuddy-gateway-v1.3.0-windows-amd64.zip", "browser_download_url": "https://github.com/o/r/releases/download/v1.3.0/win.zip", "size": 1024},
				{"name": "checksums.txt", "browser_download_url": "https://github.com/o/r/releases/download/v1.3.0/checksums.txt"},
			},
		})
	}))
	defer srv.Close()

	// Newer release available.
	svc := New(Options{
		Repo:           "o/r",
		APIBaseURL:     srv.URL,
		CurrentVersion: "v1.2.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		IsGUI:          true,
	})
	st, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !st.HasUpdate || st.Status != StatusAvailable || !st.Supported || st.LatestVersion != "v1.3.0" {
		t.Fatalf("unexpected state: %+v", st)
	}

	// Already up to date.
	svcUp := New(Options{
		Repo:           "o/r",
		APIBaseURL:     srv.URL,
		CurrentVersion: "v1.3.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		IsGUI:          true,
	})
	stUp, err := svcUp.Check(context.Background())
	if err != nil {
		t.Fatalf("Check up to date: %v", err)
	}
	if stUp.HasUpdate || stUp.Status != StatusUpToDate {
		t.Fatalf("expected up_to_date, got %+v", stUp)
	}

	// Dev build can update.
	svcDev := New(Options{
		Repo:           "o/r",
		APIBaseURL:     srv.URL,
		CurrentVersion: "dev",
		GOOS:           "windows",
		GOARCH:         "amd64",
		IsGUI:          false,
	})
	stDev, err := svcDev.Check(context.Background())
	if err != nil {
		t.Fatalf("Check dev: %v", err)
	}
	if !stDev.HasUpdate || !stDev.IsDevBuild {
		t.Fatalf("expected dev build updatable, got %+v", stDev)
	}

	// Unsupported platform.
	svcUnsup := New(Options{
		Repo:           "o/r",
		APIBaseURL:     srv.URL,
		CurrentVersion: "v1.2.0",
		GOOS:           "darwin",
		GOARCH:         "amd64",
	})
	stUnsup, err := svcUnsup.Check(context.Background())
	if err != nil {
		t.Fatalf("Check unsupported: %v", err)
	}
	if stUnsup.Supported || !stUnsup.HasUpdate {
		t.Fatalf("expected unsupported update info, got %+v", stUnsup)
	}
}

func TestApplyZipAndTarGzAndChecksumMismatch(t *testing.T) {
	winPayload := []byte("new-windows-gui-binary")
	cliPayload := []byte("new-windows-cli-binary")
	linuxPayload := []byte("new-linux-binary")

	winZip := makeZipArchive(t, map[string][]byte{
		"wb2api.exe":     winPayload,
		"wb2api-cli.exe": cliPayload,
	})
	linuxTar := makeTarGzArchive(t, map[string][]byte{
		"wb2api": linuxPayload,
	})

	winName := "workbuddy-gateway-v1.3.0-windows-amd64.zip"
	linuxName := "workbuddy-gateway-v1.3.0-linux-amd64.tar.gz"

	var tamperZip atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.3.0",
				"html_url": srv.URL + "/release",
				"assets": []map[string]any{
					{"name": winName, "browser_download_url": srv.URL + "/dl/" + winName},
					{"name": linuxName, "browser_download_url": srv.URL + "/dl/" + linuxName},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
				},
			})
		case "/dl/checksums.txt":
			fmt.Fprintf(w, "%s  %s\n%s  %s\n", sha256Hex(winZip), winName, sha256Hex(linuxTar), linuxName)
		case "/dl/" + winName:
			if tamperZip.Load() {
				_, _ = w.Write([]byte("tampered-bytes"))
				return
			}
			_, _ = w.Write(winZip)
		case "/dl/" + linuxName:
			_, _ = w.Write(linuxTar)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) Tampered archive must fail without overwriting original binary.
	tmpDir := t.TempDir()
	exeWin := filepath.Join(tmpDir, "wb2api.exe")
	if err := os.WriteFile(exeWin, []byte("old-win"), 0o755); err != nil {
		t.Fatal(err)
	}
	tamperZip.Store(true)
	var restarted atomic.Bool
	svcBad := New(Options{
		Repo:           "o/r",
		APIBaseURL:     srv.URL,
		CurrentVersion: "v1.2.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		IsGUI:          true,
		ExecutablePath: exeWin,
		OnRestart:      func() { restarted.Store(true) },
	})
	if _, err := svcBad.Apply(context.Background()); err == nil {
		t.Fatal("expected checksum error on tampered zip")
	}
	if restarted.Load() {
		t.Fatal("OnRestart must not fire on failed update")
	}
	got, _ := os.ReadFile(exeWin)
	if string(got) != "old-win" {
		t.Fatalf("binary altered on failure: %q", got)
	}

	// 2) Valid Windows GUI update replaces binary and leaves cleanupable .old.
	tamperZip.Store(false)
	stWin, err := svcBad.Apply(context.Background())
	if err != nil {
		t.Fatalf("Apply windows zip: %v", err)
	}
	if stWin.Status != StatusRestarting || !restarted.Load() {
		t.Fatalf("expected restarting state and OnRestart callback, got %+v restarted=%v", stWin, restarted.Load())
	}
	got, err = os.ReadFile(exeWin)
	if err != nil || !bytes.Equal(got, winPayload) {
		t.Fatalf("updated binary mismatch: err=%v got=%q", err, got)
	}

	// 3) Linux tar.gz update replaces binary.
	exeLinux := filepath.Join(tmpDir, "wb2api")
	if err := os.WriteFile(exeLinux, []byte("old-linux"), 0o755); err != nil {
		t.Fatal(err)
	}
	var linuxRestarted atomic.Bool
	svcLinux := New(Options{
		Repo:           "o/r",
		APIBaseURL:     srv.URL,
		CurrentVersion: "v1.2.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecutablePath: exeLinux,
		OnRestart:      func() { linuxRestarted.Store(true) },
	})
	stLin, err := svcLinux.Apply(context.Background())
	if err != nil {
		t.Fatalf("Apply linux tar.gz: %v", err)
	}
	if stLin.Status != StatusRestarting || !linuxRestarted.Load() {
		t.Fatalf("expected restarting state, got %+v", stLin)
	}
	gotLin, err := os.ReadFile(exeLinux)
	if err != nil || !bytes.Equal(gotLin, linuxPayload) {
		t.Fatalf("updated linux binary mismatch: err=%v got=%q", err, gotLin)
	}

	// 4) CleanupOldExecutable removes leftover .old files.
	old1 := exeWin + ".old"
	old2 := exeWin + ".old.12345"
	_ = os.WriteFile(old1, []byte("stale1"), 0o644)
	_ = os.WriteFile(old2, []byte("stale2"), 0o644)
	CleanupOldExecutable(exeWin)
	if _, err := os.Stat(old1); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed, err=%v", old1, err)
	}
	if _, err := os.Stat(old2); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed, err=%v", old2, err)
	}
}
