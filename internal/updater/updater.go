// Package updater checks GitHub Releases for newer gateway builds, verifies
// sha256 checksums, atomically swaps the running binary, and triggers restart.
package updater

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/version"
)

const (
	DefaultRepo       = "A-Little-Nut/workbuddy-gateway"
	DefaultAPIBaseURL = "https://api.github.com"
	defaultCheckTTL   = 5 * time.Minute
	maxChecksumBytes  = 1 << 20
	maxArchiveBytes   = 200 << 20
	maxBinaryBytes    = 150 << 20
)

// Status represents the updater lifecycle state.
type Status string

const (
	StatusIdle        Status = "idle"
	StatusChecking    Status = "checking"
	StatusUpToDate    Status = "up_to_date"
	StatusAvailable   Status = "available"
	StatusDownloading Status = "downloading"
	StatusVerifying   Status = "verifying"
	StatusApplying    Status = "applying"
	StatusRestarting  Status = "restarting"
	StatusError       Status = "error"
)

// State is a point-in-time snapshot of the updater.
type State struct {
	CurrentVersion string
	LatestVersion  string
	HasUpdate      bool
	IsDevBuild     bool
	Supported      bool
	Platform       string
	AssetName      string
	AssetURL       string
	AssetSize      int64
	ChecksumsURL   string
	ReleaseURL     string
	PublishedAt    time.Time
	Notes          string
	Status         Status
	Message        string
	Error          string
	CheckedAt      time.Time
	UpdatedAt      time.Time
}

// IsBusy reports whether a check or update installation is currently running.
func (s State) IsBusy() bool {
	switch s.Status {
	case StatusChecking, StatusDownloading, StatusVerifying, StatusApplying:
		return true
	default:
		return false
	}
}

// Options configures a Service.
type Options struct {
	Repo           string
	APIBaseURL     string
	CurrentVersion string
	GOOS           string
	GOARCH         string
	IsGUI          bool
	ExecutablePath string
	HTTPClient     *http.Client
	CheckTTL       time.Duration
	OnRestart      func()
	Now            func() time.Time
}

// Service checks GitHub Releases and applies verified binary updates.
type Service struct {
	opts Options

	mu    sync.Mutex
	state State
}

// New constructs an updater Service.
func New(opts Options) *Service {
	if strings.TrimSpace(opts.Repo) == "" {
		opts.Repo = DefaultRepo
	}
	if strings.TrimSpace(opts.APIBaseURL) == "" {
		opts.APIBaseURL = DefaultAPIBaseURL
	}
	opts.APIBaseURL = strings.TrimRight(opts.APIBaseURL, "/")
	if strings.TrimSpace(opts.CurrentVersion) == "" {
		opts.CurrentVersion = version.Version
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 5 * time.Minute}
	}
	if opts.CheckTTL <= 0 {
		opts.CheckTTL = defaultCheckTTL
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	_, _, supported := TargetAsset(opts.GOOS, opts.GOARCH, "v0.0.0", opts.IsGUI)
	s := &Service{
		opts: opts,
		state: State{
			CurrentVersion: opts.CurrentVersion,
			IsDevBuild:     isDevVersion(opts.CurrentVersion),
			Supported:      supported,
			Platform:       platformLabel(opts.GOOS, opts.GOARCH, opts.IsGUI),
			Status:         StatusIdle,
			ReleaseURL:     "https://github.com/" + opts.Repo + "/releases",
		},
	}
	return s
}

func platformLabel(goos, goarch string, isGUI bool) string {
	label := goos + "/" + goarch
	if goos == "windows" {
		if isGUI {
			label += " (GUI)"
		} else {
			label += " (CLI)"
		}
	}
	return label
}

// TargetAsset returns the expected GitHub Release archive name and binary name
// inside that archive for the given OS/arch/flavor.
func TargetAsset(goos, goarch, tag string, isGUI bool) (archiveName, binaryName string, ok bool) {
	switch goos + "/" + goarch {
	case "windows/amd64":
		bin := "wb2api-cli.exe"
		if isGUI {
			bin = "wb2api.exe"
		}
		return fmt.Sprintf("workbuddy-gateway-%s-windows-amd64.zip", tag), bin, true
	case "linux/amd64":
		return fmt.Sprintf("workbuddy-gateway-%s-linux-amd64.tar.gz", tag), "wb2api", true
	case "linux/arm64":
		return fmt.Sprintf("workbuddy-gateway-%s-linux-arm64.tar.gz", tag), "wb2api", true
	case "darwin/arm64":
		return fmt.Sprintf("workbuddy-gateway-%s-darwin-arm64.tar.gz", tag), "wb2api", true
	default:
		return "", "", false
	}
}

// Snapshot returns a thread-safe copy of the updater state.
func (s *Service) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// CheckCached returns a recent check result within CheckTTL without hitting GitHub.
func (s *Service) CheckCached(ctx context.Context) (State, error) {
	s.mu.Lock()
	st := s.state
	now := s.opts.Now()
	if !st.CheckedAt.IsZero() && now.Sub(st.CheckedAt) < s.opts.CheckTTL && st.Status != StatusError && st.Status != StatusIdle {
		s.mu.Unlock()
		return st, nil
	}
	if st.IsBusy() || st.Status == StatusRestarting {
		s.mu.Unlock()
		return st, nil
	}
	s.mu.Unlock()
	return s.Check(ctx)
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	HTMLURL     string        `json:"html_url"`
	Body        string        `json:"body"`
	PublishedAt time.Time     `json:"published_at"`
	Assets      []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// Check queries GitHub Releases for the latest release and updates state.
func (s *Service) Check(ctx context.Context) (State, error) {
	s.mu.Lock()
	if s.state.Status == StatusDownloading || s.state.Status == StatusVerifying || s.state.Status == StatusApplying || s.state.Status == StatusRestarting {
		st := s.state
		s.mu.Unlock()
		return st, nil
	}
	s.state.Status = StatusChecking
	s.state.Message = "正在检查 GitHub 最新版本…"
	s.state.Error = ""
	s.state.UpdatedAt = s.opts.Now()
	s.mu.Unlock()

	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", s.opts.APIBaseURL, s.opts.Repo)
	rel, err := s.fetchLatestRelease(checkCtx, endpoint)
	if err != nil {
		return s.fail(fmt.Sprintf("检查更新失败：%v", err)), err
	}
	if strings.TrimSpace(rel.TagName) == "" {
		err = errors.New("release tag_name is empty")
		return s.fail("检查更新失败：GitHub 未返回有效版本号。"), err
	}

	archiveName, _, supported := TargetAsset(s.opts.GOOS, s.opts.GOARCH, rel.TagName, s.opts.IsGUI)
	var assetURL, checksumsURL string
	var assetSize int64
	for _, a := range rel.Assets {
		switch a.Name {
		case archiveName:
			if s.allowedDownloadURL(a.BrowserDownloadURL) {
				assetURL = a.BrowserDownloadURL
				assetSize = a.Size
			}
		case "checksums.txt":
			if s.allowedDownloadURL(a.BrowserDownloadURL) {
				checksumsURL = a.BrowserDownloadURL
			}
		}
	}

	hasUpdate, isDev := hasNewerVersion(s.opts.CurrentVersion, rel.TagName)
	now := s.opts.Now()

	s.mu.Lock()
	s.state.LatestVersion = rel.TagName
	s.state.HasUpdate = hasUpdate
	s.state.IsDevBuild = isDev
	s.state.Supported = supported
	s.state.AssetName = archiveName
	s.state.AssetURL = assetURL
	s.state.AssetSize = assetSize
	s.state.ChecksumsURL = checksumsURL
	if rel.HTMLURL != "" && s.allowedDownloadURL(rel.HTMLURL) {
		s.state.ReleaseURL = rel.HTMLURL
	} else {
		s.state.ReleaseURL = "https://github.com/" + s.opts.Repo + "/releases/tag/" + rel.TagName
	}
	s.state.PublishedAt = rel.PublishedAt
	s.state.Notes = strings.TrimSpace(rel.Body)
	s.state.CheckedAt = now
	s.state.UpdatedAt = now
	s.state.Error = ""
	if hasUpdate {
		s.state.Status = StatusAvailable
		switch {
		case !supported:
			s.state.Message = fmt.Sprintf("发现新版本 %s，当前平台暂不支持一键更新，请前往 GitHub 手动下载。", rel.TagName)
		case assetURL == "" || checksumsURL == "":
			s.state.Message = fmt.Sprintf("发现新版本 %s，但发布资源尚未完整上传，请稍后重试或手动下载。", rel.TagName)
		case isDev:
			s.state.Message = fmt.Sprintf("当前为开发版 (%s)，可更新至最新正式版 %s。", s.opts.CurrentVersion, rel.TagName)
		default:
			s.state.Message = fmt.Sprintf("发现新版本 %s（当前 %s）。", rel.TagName, s.opts.CurrentVersion)
		}
	} else {
		s.state.Status = StatusUpToDate
		s.state.Message = fmt.Sprintf("当前已是最新版本（%s）。", s.opts.CurrentVersion)
	}
	st := s.state
	s.mu.Unlock()
	return st, nil
}

// StartApply begins downloading and applying the update in the background.
// When an update is already running it returns the current state.
func (s *Service) StartApply() State {
	s.mu.Lock()
	if s.state.Status == StatusDownloading || s.state.Status == StatusVerifying || s.state.Status == StatusApplying || s.state.Status == StatusRestarting {
		st := s.state
		s.mu.Unlock()
		return st
	}
	s.state.Status = StatusDownloading
	s.state.Message = "正在准备更新…"
	s.state.Error = ""
	s.state.UpdatedAt = s.opts.Now()
	st := s.state
	s.mu.Unlock()

	go func() {
		_, _ = s.applyInternal(context.Background())
	}()
	return st
}

// Apply synchronously checks (if needed), downloads, verifies, and installs the
// latest release binary, then invokes OnRestart.
func (s *Service) Apply(ctx context.Context) (State, error) {
	s.mu.Lock()
	if s.state.Status == StatusDownloading || s.state.Status == StatusVerifying || s.state.Status == StatusApplying || s.state.Status == StatusRestarting {
		st := s.state
		s.mu.Unlock()
		return st, nil
	}
	s.state.Status = StatusDownloading
	s.state.Message = "正在准备更新…"
	s.state.Error = ""
	s.state.UpdatedAt = s.opts.Now()
	s.mu.Unlock()
	return s.applyInternal(ctx)
}

func (s *Service) applyInternal(ctx context.Context) (State, error) {
	s.mu.Lock()
	needsCheck := s.state.LatestVersion == "" || s.state.AssetURL == "" || s.state.ChecksumsURL == ""
	s.mu.Unlock()

	if needsCheck {
		s.setProgress(StatusChecking, "正在获取最新版本信息…")
		if _, err := s.checkForApply(ctx); err != nil {
			return s.fail(fmt.Sprintf("检查更新失败：%v", err)), err
		}
	}

	s.mu.Lock()
	st := s.state
	s.mu.Unlock()

	if !st.HasUpdate {
		s.mu.Lock()
		s.state.Status = StatusUpToDate
		s.state.Message = fmt.Sprintf("当前已是最新版本（%s）。", s.opts.CurrentVersion)
		s.state.Error = ""
		s.state.UpdatedAt = s.opts.Now()
		out := s.state
		s.mu.Unlock()
		return out, nil
	}
	if !st.Supported {
		err := errors.New("unsupported platform for self-update")
		return s.fail("当前平台暂不支持一键更新，请前往 GitHub Releases 手动下载。"), err
	}
	if st.AssetURL == "" || st.ChecksumsURL == "" {
		err := errors.New("release asset or checksums.txt missing")
		return s.fail("发布文件或校验文件缺失，请稍后重试或前往 GitHub 手动下载。"), err
	}

	exePath, err := s.resolveExecutable()
	if err != nil {
		return s.fail(fmt.Sprintf("无法定位当前程序路径：%v", err)), err
	}
	_, targetBin, ok := TargetAsset(s.opts.GOOS, s.opts.GOARCH, st.LatestVersion, s.opts.IsGUI)
	if !ok {
		err = errors.New("unsupported platform")
		return s.fail("当前平台暂不支持一键更新。"), err
	}

	s.setProgress(StatusDownloading, fmt.Sprintf("正在下载校验文件与安装包 %s…", st.LatestVersion))
	expectedHex, err := s.fetchExpectedSHA256(ctx, st.ChecksumsURL, st.AssetName)
	if err != nil {
		return s.fail(fmt.Sprintf("获取校验信息失败：%v", err)), err
	}

	tmpArchive, gotHex, err := s.downloadToTemp(ctx, st.AssetURL, filepath.Dir(exePath))
	if tmpArchive != "" {
		defer os.Remove(tmpArchive)
	}
	if err != nil {
		return s.fail(fmt.Sprintf("下载更新包失败：%v", err)), err
	}

	s.setProgress(StatusVerifying, "正在校验安装包 SHA-256…")
	if !strings.EqualFold(gotHex, expectedHex) {
		err = fmt.Errorf("sha256 mismatch: got %s want %s", gotHex, expectedHex)
		return s.fail("安装包 SHA-256 校验失败，已中止更新。"), err
	}

	s.setProgress(StatusApplying, "正在解压并替换程序文件…")
	newBinPath := exePath + ".new"
	_ = os.Remove(newBinPath)
	if err := extractBinary(tmpArchive, st.AssetName, targetBin, newBinPath); err != nil {
		_ = os.Remove(newBinPath)
		return s.fail(fmt.Sprintf("解压更新包失败：%v", err)), err
	}

	if err := replaceExecutable(exePath, newBinPath, s.opts.GOOS == "windows", s.opts.Now()); err != nil {
		_ = os.Remove(newBinPath)
		return s.fail(fmt.Sprintf("替换可执行文件失败：%v", err)), err
	}

	s.mu.Lock()
	s.state.Status = StatusRestarting
	s.state.Message = fmt.Sprintf("已更新到 %s，正在重启网关…", st.LatestVersion)
	s.state.Error = ""
	s.state.UpdatedAt = s.opts.Now()
	out := s.state
	s.mu.Unlock()

	if s.opts.OnRestart != nil {
		s.opts.OnRestart()
	}
	return out, nil
}

func (s *Service) checkForApply(ctx context.Context) (State, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", s.opts.APIBaseURL, s.opts.Repo)
	rel, err := s.fetchLatestRelease(checkCtx, endpoint)
	if err != nil {
		return State{}, err
	}
	archiveName, _, supported := TargetAsset(s.opts.GOOS, s.opts.GOARCH, rel.TagName, s.opts.IsGUI)
	var assetURL, checksumsURL string
	var assetSize int64
	for _, a := range rel.Assets {
		switch a.Name {
		case archiveName:
			if s.allowedDownloadURL(a.BrowserDownloadURL) {
				assetURL = a.BrowserDownloadURL
				assetSize = a.Size
			}
		case "checksums.txt":
			if s.allowedDownloadURL(a.BrowserDownloadURL) {
				checksumsURL = a.BrowserDownloadURL
			}
		}
	}
	hasUpdate, isDev := hasNewerVersion(s.opts.CurrentVersion, rel.TagName)
	now := s.opts.Now()
	s.mu.Lock()
	s.state.LatestVersion = rel.TagName
	s.state.HasUpdate = hasUpdate
	s.state.IsDevBuild = isDev
	s.state.Supported = supported
	s.state.AssetName = archiveName
	s.state.AssetURL = assetURL
	s.state.AssetSize = assetSize
	s.state.ChecksumsURL = checksumsURL
	s.state.PublishedAt = rel.PublishedAt
	s.state.Notes = strings.TrimSpace(rel.Body)
	s.state.CheckedAt = now
	s.state.UpdatedAt = now
	if rel.HTMLURL != "" && s.allowedDownloadURL(rel.HTMLURL) {
		s.state.ReleaseURL = rel.HTMLURL
	}
	st := s.state
	s.mu.Unlock()
	return st, nil
}

func (s *Service) setProgress(status Status, msg string) {
	s.mu.Lock()
	s.state.Status = status
	s.state.Message = msg
	s.state.Error = ""
	s.state.UpdatedAt = s.opts.Now()
	s.mu.Unlock()
}

func (s *Service) fail(msg string) State {
	s.mu.Lock()
	s.state.Status = StatusError
	s.state.Error = msg
	s.state.Message = msg
	s.state.UpdatedAt = s.opts.Now()
	st := s.state
	s.mu.Unlock()
	return st
}

func (s *Service) resolveExecutable() (string, error) {
	if s.opts.ExecutablePath != "" {
		return filepath.Abs(s.opts.ExecutablePath)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Abs(exe)
}

func (s *Service) allowedDownloadURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	// Allow plain HTTP only when tests override APIBaseURL with an httptest server.
	return u.Scheme == "http" && strings.HasPrefix(s.opts.APIBaseURL, "http://")
}

func (s *Service) fetchLatestRelease(ctx context.Context, endpoint string) (githubRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "workbuddy-gateway/"+s.opts.CurrentVersion)

	resp, err := s.opts.HTTPClient.Do(req)
	if err != nil {
		return githubRelease{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return githubRelease{}, fmt.Errorf("GitHub API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return githubRelease{}, err
	}
	return rel, nil
}

func (s *Service) fetchExpectedSHA256(ctx context.Context, checksumsURL, assetName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "workbuddy-gateway/"+s.opts.CurrentVersion)

	resp, err := s.opts.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("checksums HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumBytes))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(path.Base(strings.ReplaceAll(fields[1], "\\", "/")), "*")
		if name == assetName {
			if len(sum) != 64 {
				return "", fmt.Errorf("invalid sha256 length for %s", assetName)
			}
			return sum, nil
		}
	}
	return "", fmt.Errorf("checksum for %s not found in checksums.txt", assetName)
}

func (s *Service) downloadToTemp(ctx context.Context, downloadURL, dir string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "workbuddy-gateway/"+s.opts.CurrentVersion)

	resp, err := s.opts.HTTPClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download HTTP %d", resp.StatusCode)
	}

	f, err := os.CreateTemp(dir, ".wb2api-update-*")
	if err != nil {
		return "", "", err
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		_ = f.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return tmpPath, "", err
	}
	if n > maxArchiveBytes {
		return tmpPath, "", errors.New("release archive exceeds maximum allowed size")
	}
	if err := f.Close(); err != nil {
		return tmpPath, "", err
	}
	cleanup = false
	return tmpPath, hex.EncodeToString(h.Sum(nil)), nil
}

func extractBinary(archivePath, archiveName, binaryName, destPath string) error {
	if strings.HasSuffix(strings.ToLower(archiveName), ".zip") {
		return extractFromZip(archivePath, binaryName, destPath)
	}
	if strings.HasSuffix(strings.ToLower(archiveName), ".tar.gz") {
		return extractFromTarGz(archivePath, binaryName, destPath)
	}
	return fmt.Errorf("unsupported archive format: %s", archiveName)
}

func extractFromZip(zipPath, binaryName, destPath string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		clean := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if clean != binaryName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeExtractedBinary(rc, destPath)
		_ = rc.Close()
		return err
	}
	return fmt.Errorf("binary %s not found in zip archive", binaryName)
}

func extractFromTarGz(tarPath, binaryName, destPath string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		clean := path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/"))
		if clean != binaryName {
			continue
		}
		return writeExtractedBinary(tr, destPath)
	}
	return fmt.Errorf("binary %s not found in tar.gz archive", binaryName)
}

func writeExtractedBinary(src io.Reader, destPath string) error {
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		_ = out.Close()
		if cleanup {
			_ = os.Remove(destPath)
		}
	}()
	n, err := io.Copy(out, io.LimitReader(src, maxBinaryBytes+1))
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("extracted binary is empty")
	}
	if n > maxBinaryBytes {
		return errors.New("extracted binary exceeds maximum allowed size")
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func replaceExecutable(exePath, newBinPath string, isWindows bool, now time.Time) error {
	if !isWindows {
		_ = os.Chmod(newBinPath, 0o755)
		return os.Rename(newBinPath, exePath)
	}
	backup := exePath + ".old"
	if _, err := os.Stat(backup); err == nil {
		if rmErr := os.Remove(backup); rmErr != nil {
			backup = exePath + ".old." + strconv.FormatInt(now.UnixNano(), 36)
		}
	}
	if err := os.Rename(exePath, backup); err != nil {
		return err
	}
	if err := os.Rename(newBinPath, exePath); err != nil {
		_ = os.Rename(backup, exePath)
		return err
	}
	// Best effort removal; on Windows the running process keeps it locked until
	// exit, so the restarted process cleans it up in CleanupOldExecutable.
	_ = os.Remove(backup)
	return nil
}

// CleanupOldExecutable removes leftover .old binaries from a previous self-update.
func CleanupOldExecutable(exePath string) {
	if exePath == "" {
		return
	}
	dir := filepath.Dir(exePath)
	base := filepath.Base(exePath)
	prefix := base + ".old"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == prefix || strings.HasPrefix(name, prefix+".") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

type semver struct {
	major      int
	minor      int
	patch      int
	prerelease string
}

func isDevVersion(raw string) bool {
	_, ok := parseSemver(raw)
	return !ok
}

func hasNewerVersion(current, latest string) (hasUpdate, isDev bool) {
	curV, curOK := parseSemver(current)
	latV, latOK := parseSemver(latest)
	if !latOK {
		return false, !curOK
	}
	if !curOK {
		return true, true
	}
	return compareSemver(latV, curV) > 0, false
}

func parseSemver(raw string) (semver, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return semver{}, false
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	var pre string
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre = s[i+1:]
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semver{}, false
	}
	return semver{major: maj, minor: min, patch: pat, prerelease: pre}, true
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		if a.major > b.major {
			return 1
		}
		return -1
	}
	if a.minor != b.minor {
		if a.minor > b.minor {
			return 1
		}
		return -1
	}
	if a.patch != b.patch {
		if a.patch > b.patch {
			return 1
		}
		return -1
	}
	switch {
	case a.prerelease == "" && b.prerelease == "":
		return 0
	case a.prerelease == "":
		return 1
	case b.prerelease == "":
		return -1
	case a.prerelease > b.prerelease:
		return 1
	case a.prerelease < b.prerelease:
		return -1
	default:
		return 0
	}
}
