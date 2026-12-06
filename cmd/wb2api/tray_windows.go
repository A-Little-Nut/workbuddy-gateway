//go:build windows && wingui

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/updater"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")

	procCreateMutexW     = kernel32.NewProc("CreateMutexW")
	procCloseHandle      = kernel32.NewProc("CloseHandle")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")

	procRegisterClassExW       = user32.NewProc("RegisterClassExW")
	procCreateWindowExW        = user32.NewProc("CreateWindowExW")
	procDefWindowProcW         = user32.NewProc("DefWindowProcW")
	procGetMessageW            = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessageW       = user32.NewProc("DispatchMessageW")
	procPostMessageW           = user32.NewProc("PostMessageW")
	procPostQuitMessage        = user32.NewProc("PostQuitMessage")
	procDestroyWindow          = user32.NewProc("DestroyWindow")
	procLoadIconW              = user32.NewProc("LoadIconW")
	procLoadImageW             = user32.NewProc("LoadImageW")
	procGetSystemMetrics       = user32.NewProc("GetSystemMetrics")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procAppendMenuW            = user32.NewProc("AppendMenuW")
	procSetMenuDefaultItem     = user32.NewProc("SetMenuDefaultItem")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procRegisterWindowMessageW = user32.NewProc("RegisterWindowMessageW")
	procMessageBoxW            = user32.NewProc("MessageBoxW")

	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW    = shell32.NewProc("ShellExecuteW")
)

const (
	wmNull            = 0x0000
	wmDestroy         = 0x0002
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmContextMenu     = 0x007B
	wmLButtonUp       = 0x0202
	wmLButtonDblClk   = 0x0203
	wmRButtonUp       = 0x0205
	wmApp             = 0x8000
	wmTrayCallback    = wmApp + 1
	wmGatewayReady    = wmApp + 2
	wmGatewayFailed   = wmApp + 3
	wmQuitDone        = wmApp + 4

	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010

	niifInfo = 0x00000001

	mfString    = 0x00000000
	mfSeparator = 0x00000800

	tpmRightAlign  = 0x0008
	tpmBottomAlign = 0x0020
	tpmNonotify    = 0x0080
	tpmReturnCmd   = 0x0100

	mbOK            = 0x00000000
	mbIconError     = 0x00000010
	mbSetForeground = 0x00010000

	imageIcon      = 1
	lrDefaultColor = 0x00000000
	smCxSmIcon     = 49
	smCySmIcon     = 50
	idiApplication = 32512
	swShowNormal   = 1

	cmdOpenUI      = 1001
	cmdOpenDir     = 1002
	cmdOpenLog     = 1003
	cmdExit        = 1004
	cmdRestart     = 1005
	cmdCheckUpdate = 1006
	cmdApplyUpdate = 1007

	trayIconID  = 1
	maxLogBytes = 5 * 1024 * 1024
)

type point struct {
	X int32
	Y int32
}

type msg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type notifyIconDataW struct {
	CbSize            uint32
	Hwnd              uintptr
	UID               uint32
	UFlags            uint32
	UCallbackMessage  uint32
	HIcon             uintptr
	SzTip             [128]uint16
	DwState           uint32
	DwStateMask       uint32
	SzInfo            [256]uint16
	UTimeoutOrVersion uint32
	SzInfoTitle       [64]uint16
	DwInfoFlags       uint32
	GuidItem          guid
	HBalloonIcon      uintptr
}

type trayApp struct {
	hwnd          uintptr
	hIcon         uintptr
	wmTaskbar     uint32
	exePath       string
	workDir       string
	logPath       string
	updater       *updater.Service
	noOpen        bool
	cancel        context.CancelFunc
	serverDone    chan struct{}
	mu            sync.Mutex
	ready         bool
	url           string
	listen        string
	shuttingDown  bool
	restarting    bool
	trayAdded     bool
	serveErr      error
	lastBrowserAt time.Time
}

var activeTray *trayApp

func runApp(configPath string, noOpen bool) error {
	wd, err := os.Getwd()
	if err != nil {
		wd = "."
	}

	hMutex, exists, err := createSingleInstanceMutex(singleInstanceMutexName(wd))
	if err == nil && hMutex != 0 {
		defer func() {
			if hMutex != 0 {
				procCloseHandle.Call(hMutex)
			}
		}()
	}
	if exists {
		if !noOpen {
			url := "http://127.0.0.1:7863/ui/"
			if cfg, cfgErr := config.LoadAllowSetup(configPath); cfgErr == nil {
				url = uiURL(cfg)
			}
			openShellTarget(url)
		}
		return nil
	}

	logPath := filepath.Join(wd, "data", "wb2api.log")
	logFile, _ := setupLogFile(logPath)
	if logFile != nil {
		defer logFile.Close()
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	hIcon := loadTrayIcon(hInst)
	hIconLarge, _, _ := procLoadIconW.Call(hInst, uintptr(1))
	if hIconLarge == 0 {
		hIconLarge = hIcon
	}

	className, _ := syscall.UTF16PtrFromString("WorkBuddyGatewayTrayWindow")
	wndTitle, _ := syscall.UTF16PtrFromString("WorkBuddy 网关")

	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   syscall.NewCallback(trayWndProc),
		HInstance:     hInst,
		HIcon:         hIconLarge,
		LpszClassName: className,
		HIconSm:       hIcon,
	}
	atom, _, regErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	if atom == 0 {
		showErrorBox("无法初始化托盘窗口: " + regErr.Error())
		return regErr
	}

	taskbarMsgName, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	taskbarMsg, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(taskbarMsgName)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exePath, _ := os.Executable()
	if abs, absErr := filepath.Abs(exePath); absErr == nil {
		exePath = abs
	}
	var app *trayApp
	upd := updater.New(updater.Options{
		IsGUI:          true,
		ExecutablePath: exePath,
		OnRestart: func() {
			if app != nil {
				time.AfterFunc(400*time.Millisecond, app.beginRestart)
			}
		},
	})
	app = &trayApp{
		exePath:    exePath,
		updater:    upd,
		hIcon:      hIcon,
		wmTaskbar:  uint32(taskbarMsg),
		workDir:    wd,
		logPath:    logPath,
		noOpen:     noOpen,
		cancel:     cancel,
		serverDone: make(chan struct{}),
		url:        "http://127.0.0.1:7863/ui/",
	}
	activeTray = app
	defer func() { activeTray = nil }()

	hwnd, _, winErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(wndTitle)),
		0,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		showErrorBox("无法创建托盘宿主窗口: " + winErr.Error())
		return winErr
	}
	app.hwnd = hwnd
	app.addTrayIcon("WorkBuddy 网关 (正在启动...)")

	go func() {
		srvErr := serveContextWithUpdater(ctx, configPath, upd, func(cfg config.Config) {
			app.mu.Lock()
			app.ready = true
			app.listen = cfg.Listen
			app.url = uiURL(cfg)
			app.mu.Unlock()
			var setupFlag uintptr
			if cfg.UI.Enabled && cfg.UI.PasswordHash == "" {
				setupFlag = 1
			}
			procPostMessageW.Call(hwnd, wmGatewayReady, setupFlag, 0)
		})
		app.mu.Lock()
		app.serveErr = srvErr
		shuttingDown := app.shuttingDown
		app.mu.Unlock()
		close(app.serverDone)

		if srvErr != nil && !shuttingDown {
			procPostMessageW.Call(hwnd, wmGatewayFailed, 0, 0)
			return
		}
		procPostMessageW.Call(hwnd, wmQuitDone, 0, 0)
	}()

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	app.deleteTrayIcon()

	app.mu.Lock()
	restarting := app.restarting
	srvErr := app.serveErr
	shuttingDown := app.shuttingDown
	app.mu.Unlock()

	if restarting {
		select {
		case <-app.serverDone:
		case <-time.After(5 * time.Second):
		}
		if hMutex != 0 {
			procCloseHandle.Call(hMutex)
			hMutex = 0
		}
		exe := app.exePath
		if exe == "" {
			exe, _ = os.Executable()
		}
		if exe == "" {
			showErrorBox("重启网关失败: 无法定位可执行文件路径")
		} else {
			cmd := exec.Command(exe, os.Args[1:]...)
			cmd.Dir = wd
			if startErr := cmd.Start(); startErr != nil {
				showErrorBox("重启网关失败: " + startErr.Error())
			}
		}
		return nil
	}

	if srvErr != nil && !shuttingDown {
		return srvErr
	}
	return nil
}

func trayWndProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	app := activeTray
	if app != nil && app.wmTaskbar != 0 && message == app.wmTaskbar {
		app.trayAdded = false
		app.addTrayIcon(app.currentTip())
		return 0
	}

	switch message {
	case wmTrayCallback:
		if app == nil {
			return 0
		}
		ev := uint32(lParam)
		switch ev {
		case wmLButtonUp, wmLButtonDblClk:
			app.openBrowserDebounced()
		case wmRButtonUp, wmContextMenu:
			app.showContextMenu()
		}
		return 0
	case wmGatewayReady:
		if app == nil {
			return 0
		}
		u := app.currentURL()
		title := "WorkBuddy 网关已启动"
		body := fmt.Sprintf("服务运行在 %s\n点击托盘图标可打开管理后台，右键可退出。", u)
		if wParam == 1 {
			title = "WorkBuddy 网关首次启动"
			body = fmt.Sprintf("已自动生成 config.json 与随机 API 密钥，请在浏览器 %s 设置管理密码。", u)
		}
		app.updateTrayTipAndBalloon(
			app.currentTip(),
			title,
			body,
		)
		if !app.noOpen {
			app.openBrowserDebounced()
		}
		return 0
	case wmGatewayFailed:
		if app != nil {
			app.deleteTrayIcon()
			app.mu.Lock()
			srvErr := app.serveErr
			app.mu.Unlock()
			showErrorBox(formatStartupError(srvErr, app.logPath))
			procDestroyWindow.Call(hwnd)
		}
		return 0
	case wmQuitDone:
		if app != nil {
			app.deleteTrayIcon()
		}
		procDestroyWindow.Call(hwnd)
		return 0
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		if wParam != 0 && app != nil {
			app.beginShutdown()
			select {
			case <-app.serverDone:
			case <-time.After(3 * time.Second):
			}
			app.deleteTrayIcon()
		}
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}

	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return ret
}

func (a *trayApp) currentURL() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.url
}

func (a *trayApp) currentTip() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready {
		return "WorkBuddy 网关 (正在启动...)"
	}
	return "WorkBuddy 网关 · 运行中 (" + a.listen + ")"
}

func (a *trayApp) openBrowserDebounced() {
	a.mu.Lock()
	if time.Since(a.lastBrowserAt) < 500*time.Millisecond {
		a.mu.Unlock()
		return
	}
	a.lastBrowserAt = time.Now()
	u := a.url
	a.mu.Unlock()
	openShellTarget(u)
}

func (a *trayApp) addTrayIcon(tip string) {
	if a.hwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = a.hwnd
	nid.UID = trayIconID
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmTrayCallback
	nid.HIcon = a.hIcon
	copyUTF16(nid.SzTip[:], tip)
	r, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if r != 0 {
		a.trayAdded = true
	}
}

func (a *trayApp) updateTrayTipAndBalloon(tip, title, info string) {
	if a.hwnd == 0 {
		return
	}
	if !a.trayAdded {
		a.addTrayIcon(tip)
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = a.hwnd
	nid.UID = trayIconID
	nid.UFlags = nifTip | nifInfo
	nid.DwInfoFlags = niifInfo
	copyUTF16(nid.SzTip[:], tip)
	copyUTF16(nid.SzInfoTitle[:], title)
	copyUTF16(nid.SzInfo[:], info)
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func (a *trayApp) deleteTrayIcon() {
	if !a.trayAdded || a.hwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = a.hwnd
	nid.UID = trayIconID
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	a.trayAdded = false
}

func (a *trayApp) showContextMenu() {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	appendMenuStr(hMenu, cmdOpenUI, "打开管理后台")
	appendMenuStr(hMenu, cmdOpenDir, "打开网关目录")
	appendMenuStr(hMenu, cmdOpenLog, "查看运行日志")
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	if a.updater != nil {
		st := a.updater.Snapshot()
		if st.HasUpdate && st.Supported && !st.IsBusy() && st.Status != updater.StatusRestarting && st.LatestVersion != "" {
			appendMenuStr(hMenu, cmdApplyUpdate, "更新到 "+st.LatestVersion)
		} else if st.IsBusy() {
			appendMenuStr(hMenu, cmdCheckUpdate, "正在更新...")
		} else {
			appendMenuStr(hMenu, cmdCheckUpdate, "检查更新")
		}
	}
	appendMenuStr(hMenu, cmdRestart, "重启网关")
	appendMenuStr(hMenu, cmdExit, "退出")
	procSetMenuDefaultItem.Call(hMenu, cmdOpenUI, 0)

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(a.hwnd)

	cmd, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmRightAlign|tpmBottomAlign|tpmNonotify|tpmReturnCmd,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		a.hwnd,
		0,
	)
	procPostMessageW.Call(a.hwnd, wmNull, 0, 0)

	switch cmd {
	case cmdOpenUI:
		openShellTarget(a.currentURL())
	case cmdOpenDir:
		openShellTarget(a.workDir)
	case cmdOpenLog:
		if _, err := os.Stat(a.logPath); err == nil {
			openShellTarget(a.logPath)
		} else {
			openShellTarget(filepath.Dir(a.logPath))
		}
	case cmdCheckUpdate:
		go a.checkUpdateAsync()
	case cmdApplyUpdate:
		go a.applyUpdateAsync()
	case cmdRestart:
		a.beginRestart()
	case cmdExit:
		a.beginShutdown()
	}
}

func (a *trayApp) beginRestart() {
	a.shutdownWithTip(true, "WorkBuddy 网关 (正在重启...)")
}

func (a *trayApp) beginShutdown() {
	a.shutdownWithTip(false, "WorkBuddy 网关 (正在退出...)")
}

func (a *trayApp) shutdownWithTip(restart bool, tip string) {
	a.mu.Lock()
	if restart {
		a.restarting = true
	}
	if a.shuttingDown {
		a.mu.Unlock()
		return
	}
	a.shuttingDown = true
	a.mu.Unlock()

	a.updateTrayTipAndBalloon(tip, "", "")
	a.cancel()

	time.AfterFunc(5*time.Second, func() {
		procPostMessageW.Call(a.hwnd, wmQuitDone, 0, 0)
	})
}

func appendMenuStr(hMenu uintptr, id uintptr, text string) {
	p, _ := syscall.UTF16PtrFromString(text)
	procAppendMenuW.Call(hMenu, mfString, id, uintptr(unsafe.Pointer(p)))
}

func loadTrayIcon(hInst uintptr) uintptr {
	smW, _, _ := procGetSystemMetrics.Call(smCxSmIcon)
	smH, _, _ := procGetSystemMetrics.Call(smCySmIcon)
	if smW == 0 {
		smW = 16
	}
	if smH == 0 {
		smH = 16
	}
	hIcon, _, _ := procLoadImageW.Call(hInst, uintptr(1), imageIcon, smW, smH, lrDefaultColor)
	if hIcon != 0 {
		return hIcon
	}
	hIcon, _, _ = procLoadIconW.Call(hInst, uintptr(1))
	if hIcon != 0 {
		return hIcon
	}
	hIcon, _, _ = procLoadIconW.Call(0, idiApplication)
	return hIcon
}

func createSingleInstanceMutex(name string) (uintptr, bool, error) {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, false, err
	}
	r, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(p)))
	if r == 0 {
		return 0, false, callErr
	}
	if errors.Is(callErr, syscall.ERROR_ALREADY_EXISTS) {
		return r, true, nil
	}
	return r, false, nil
}

func singleInstanceMutexName(workDir string) string {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(abs))))
	return "Local\\WorkBuddyGateway-" + hex.EncodeToString(sum[:8])
}

func setupLogFile(logPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, err
	}
	if st, err := os.Stat(logPath); err == nil && st.Size() > maxLogBytes {
		bak := logPath + ".1"
		_ = os.Remove(bak)
		_ = os.Rename(logPath, bak)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	log.SetOutput(f)
	return f, nil
}

func uiURL(cfg config.Config) string {
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil || port == "" {
		return "http://127.0.0.1:7863/ui/"
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	path := "/ui/"
	if !cfg.UI.Enabled {
		path = "/healthz"
	}
	return "http://" + host + ":" + port + path
}

func openShellTarget(target string) {
	verb, _ := syscall.UTF16PtrFromString("open")
	pTarget, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return
	}
	procShellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(pTarget)), 0, 0, swShowNormal)
}

func showErrorBox(text string) {
	pText, _ := syscall.UTF16PtrFromString(text)
	pTitle, _ := syscall.UTF16PtrFromString("WorkBuddy 网关")
	procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(pText)),
		uintptr(unsafe.Pointer(pTitle)),
		mbOK|mbIconError|mbSetForeground,
	)
}

func formatStartupError(err error, logPath string) string {
	var b strings.Builder
	b.WriteString("WorkBuddy 网关启动失败：\n\n")
	if err != nil {
		msg := err.Error()
		low := strings.ToLower(msg)
		b.WriteString(msg)
		switch {
		case errors.Is(err, os.ErrNotExist):
			b.WriteString("\n\n未找到配置文件。使用默认 config.json 时程序会在首次启动自动创建并引导初始化；如通过 -config 指定了其他路径，请确认文件存在且目录可写。")
		case strings.Contains(low, "ui.password_hash") || strings.Contains(low, "api_key"):
			b.WriteString("\n\n请先检查 config.json 配置：需设置非空 api_key；若要通过网页端完成首次密码设置，可将 ui.password_hash 留空后重启，或运行 wb2api-cli.exe hash-password 生成哈希。")
		case strings.Contains(low, "only one usage of each socket address") || strings.Contains(low, "address already in use"):
			b.WriteString("\n\n端口已被其他程序占用，请检查是否有旧的网关进程正在运行，或修改 config.json 中的 listen 端口。")
		}
	} else {
		b.WriteString("未知错误")
	}
	b.WriteString("\n\n详细日志：" + logPath)
	return b.String()
}

func copyUTF16(dst []uint16, s string) {
	if len(dst) == 0 {
		return
	}
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		dst[0] = 0
		return
	}
	n := len(u)
	if n > len(dst) {
		n = len(dst)
	}
	copy(dst[:n], u[:n])
	dst[n-1] = 0
}

func (a *trayApp) checkUpdateAsync() {
	if a.updater == nil {
		return
	}
	st, err := a.updater.Check(context.Background())
	if err != nil {
		a.updateTrayTipAndBalloon(a.currentTip(), "检查更新失败", st.Error)
		return
	}
	if st.HasUpdate {
		body := "右键托盘菜单或打开管理后台可立即更新并重启。"
		if !st.Supported {
			body = "当前平台暂不支持一键更新，请前往 GitHub Releases 手动下载。"
		}
		a.updateTrayTipAndBalloon(a.currentTip(), "发现新版本 "+st.LatestVersion, body)
		return
	}
	a.updateTrayTipAndBalloon(a.currentTip(), "当前已是最新版本", "版本 "+st.CurrentVersion)
}

func (a *trayApp) applyUpdateAsync() {
	if a.updater == nil {
		return
	}
	cur := a.updater.Snapshot()
	ver := cur.LatestVersion
	if ver == "" {
		ver = "最新版本"
	}
	a.updateTrayTipAndBalloon("WorkBuddy 网关 (正在更新...)", "正在更新到 "+ver, "正在下载安装包并校验 SHA-256，完成后将自动重启。")
	st, err := a.updater.Apply(context.Background())
	if err != nil {
		a.updateTrayTipAndBalloon(a.currentTip(), "更新失败", st.Error)
		showErrorBox("更新失败：" + st.Error)
	}
}
