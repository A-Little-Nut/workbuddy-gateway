package webui

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"git.nite07.com/nite/workbuddy-gateway/internal/updater"
	"git.nite07.com/nite/workbuddy-gateway/internal/version"
)

type updateView struct {
	Wired          bool
	CurrentVersion string
	LatestVersion  string
	HasUpdate      bool
	IsDevBuild     bool
	Supported      bool
	Busy           bool
	Restarting     bool
	Checked        bool
	CanApply       bool
	Platform       string
	AssetName      string
	AssetSize      string
	ReleaseURL     string
	PublishedAt    string
	CheckedAt      string
	Notes          string
	Status         string
	Message        string
	Error          string
}

func (s *Server) updateView() updateView {
	if s.opts.Updater == nil {
		return updateView{
			Wired:          false,
			CurrentVersion: version.Version,
			Status:         string(updater.StatusIdle),
			ReleaseURL:     "https://github.com/" + updater.DefaultRepo + "/releases",
			Message:        "当前运行模式未启用在线更新服务。",
		}
	}
	return s.projectUpdateView(s.opts.Updater.Snapshot())
}

func (s *Server) projectUpdateView(st updater.State) updateView {
	v := updateView{
		Wired:          true,
		CurrentVersion: st.CurrentVersion,
		LatestVersion:  st.LatestVersion,
		HasUpdate:      st.HasUpdate,
		IsDevBuild:     st.IsDevBuild,
		Supported:      st.Supported,
		Busy:           st.IsBusy(),
		Restarting:     st.Status == updater.StatusRestarting,
		Checked:        !st.CheckedAt.IsZero(),
		Platform:       st.Platform,
		AssetName:      st.AssetName,
		AssetSize:      formatUpdateSize(st.AssetSize),
		ReleaseURL:     st.ReleaseURL,
		Notes:          st.Notes,
		Status:         string(st.Status),
		Message:        st.Message,
		Error:          st.Error,
	}
	if !st.PublishedAt.IsZero() {
		v.PublishedAt = st.PublishedAt.In(s.now().Location()).Format("2006-01-02 15:04")
	}
	if !st.CheckedAt.IsZero() {
		v.CheckedAt = st.CheckedAt.In(s.now().Location()).Format("15:04:05")
	}
	v.CanApply = st.HasUpdate && st.Supported && st.AssetURL != "" && st.ChecksumsURL != "" && !v.Busy && !v.Restarting
	return v
}

func formatUpdateSize(n int64) string {
	if n <= 0 {
		return ""
	}
	const mb = 1024 * 1024
	if n >= mb {
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	}
	return fmt.Sprintf("%.0f KB", float64(n)/1024)
}

func (u updateView) dataAttr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (u updateView) alertClass() string {
	switch u.Status {
	case string(updater.StatusError):
		return "uk-alert uk-alert-destructive"
	default:
		return "uk-alert"
	}
}

func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	if s.opts.Updater == nil {
		v := s.updateView()
		v.Status = string(updater.StatusError)
		v.Error = "当前未启用在线更新服务。"
		v.Message = v.Error
		s.patchUpdateUI(w, r, v, v.Error, "")
		return
	}
	st, err := s.opts.Updater.Check(r.Context())
	v := s.projectUpdateView(st)
	toast := ""
	switch {
	case err != nil:
		toast = v.Error
	case v.HasUpdate:
		toast = "发现新版本 " + v.LatestVersion
	default:
		toast = "当前已是最新版本（" + v.CurrentVersion + "）。"
	}
	s.patchUpdateUI(w, r, v, toast, "")
}

func (s *Server) updateApply(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	if s.opts.Updater == nil {
		v := s.updateView()
		v.Status = string(updater.StatusError)
		v.Error = "当前未启用在线更新服务。"
		v.Message = v.Error
		s.patchUpdateUI(w, r, v, v.Error, "")
		return
	}
	st := s.opts.Updater.StartApply()
	v := s.projectUpdateView(st)
	script := "window.wbPollUpdate();"
	if v.Restarting {
		script = "window.wbWaitForRestart();"
	}
	s.patchUpdateUI(w, r, v, "", script)
}

func (s *Server) updateStatus(w http.ResponseWriter, r *http.Request) {
	v := s.updateView()
	script := ""
	toast := ""
	if v.Restarting {
		script = "window.wbWaitForRestart();"
	} else if v.Error != "" {
		toast = v.Error
	}
	s.patchUpdateUI(w, r, v, toast, script)
}

func (s *Server) patchUpdateUI(w http.ResponseWriter, r *http.Request, v updateView, toast, script string) {
	if !wantsDatastar(r) {
		http.Redirect(w, r, "/ui/overview", http.StatusSeeOther)
		return
	}
	panel, err := fragment(UpdatePanel(v))
	if err != nil {
		log.Printf("ERR: [ui] render UpdatePanel: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sidebar, err := fragment(SidebarUpdate(v))
	if err != nil {
		log.Printf("ERR: [ui] render SidebarUpdate: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sse := newSSE(w)
	sse.mergeFragments("#update-panel", "outer", panel)
	sse.mergeFragments("#sidebar-update", "outer", sidebar)
	if strings.TrimSpace(toast) != "" {
		sse.executeScript("window.wbToast(" + strconv.Quote(toast) + ");")
	}
	if script != "" {
		sse.executeScript(script)
	}
}
