// Command wb2api runs the gateway.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/httpapi"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/tasks"
	"git.nite07.com/nite/workbuddy-gateway/internal/updater"
	"git.nite07.com/nite/workbuddy-gateway/internal/version"
	"git.nite07.com/nite/workbuddy-gateway/internal/webui"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("wb2api ")

	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		if err := hashPassword(); err != nil {
			log.Fatalf("hash-password: %v", err)
		}
		return
	}

	fs := flag.NewFlagSet("wb2api", flag.ExitOnError)
	configPath := fs.String("config", "config.json", "path to config.json")
	noOpen := fs.Bool("no-open", false, "do not open browser automatically in GUI mode")
	_ = fs.Parse(os.Args[1:])

	resolveConfigWorkdir(*configPath)
	if exe, err := os.Executable(); err == nil {
		updater.CleanupOldExecutable(exe)
	}

	if err := runApp(*configPath, *noOpen); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}

// resolveConfigWorkdir ensures double-clicking wb2api.exe (from the project root,
// bin/, or a shortcut with an arbitrary Start-In directory) locates config.json
// and resolves relative paths like ./auths and ./data/state.json properly.
func resolveConfigWorkdir(configPath string) {
	if filepath.Clean(configPath) != "config.json" {
		return
	}
	if _, err := os.Stat(configPath); err == nil {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	exeDir := filepath.Dir(exe)
	for _, dir := range []string{exeDir, filepath.Dir(exeDir)} {
		if _, err := os.Stat(filepath.Join(dir, "config.json")); err == nil {
			_ = os.Chdir(dir)
			return
		}
	}
	_ = os.Chdir(exeDir)
}

func hashPassword() error {
	fmt.Fprint(os.Stderr, "Password: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	hash, err := config.HashPassword(strings.TrimRight(line, "\r\n"))
	if err != nil {
		return err
	}
	fmt.Println(hash)
	return nil
}

func serve(configPath string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return serveContext(ctx, configPath, nil)
}

func serveContext(ctx context.Context, configPath string, onReady func(config.Config)) error {
	return serveContextWithUpdater(ctx, configPath, nil, onReady)
}

func serveContextWithUpdater(ctx context.Context, configPath string, upd *updater.Service, onReady func(config.Config)) error {
	if filepath.Clean(configPath) == "config.json" {
		created, err := config.EnsureInitial(configPath)
		if err != nil {
			return err
		}
		if created {
			log.Printf("initialized %s with a generated api_key", configPath)
		}
	}
	cfg, err := config.LoadAllowSetup(configPath)
	if err != nil {
		return err
	}
	if cfg.APIKey == "change-me" {
		log.Printf("WARN: api_key is still the example value; the gateway is reachable with a guessable key")
	}
	if cfg.UI.Enabled && cfg.UI.PasswordHash == "" {
		log.Printf("initial setup pending: open web UI to set admin password")
	}

	var liveAPIKey atomic.Pointer[string]
	initialKey := cfg.APIKey
	liveAPIKey.Store(&initialKey)

	p := pool.New(pool.Options{
		MinPickGap:        cfg.MinPickGap(),
		MaxInFlight:       cfg.Pool.MaxInFlight,
		SoftCooldown:      cfg.SoftCooldown(),
		SoftCooldownMax:   cfg.SoftCooldownMax(),
		HardCooldown:      cfg.HardCooldown(),
		BreakerThreshold:  cfg.Pool.BreakerThreshold,
		BreakerCooldown:   cfg.BreakerCooldown(),
		IdleWeightPerHour: cfg.Pool.IdleWeightPerHour,
		IdleWeightMax:     cfg.Pool.IdleWeightMax,
		SessionAffinity:   cfg.Pool.SessionAffinity,
		AffinityTTL:       cfg.AffinityTTL(),
		CreditFloor:       cfg.Pool.CreditFloor,
		ExpiryWarnDays:    cfg.Pool.ExpiryWarnDays,
		PreferExpiring:    cfg.Pool.PreferExpiring,
	})
	// Load once synchronously: the model refresh below needs an account, and a
	// goroutine-only load would race with it on startup.
	if accounts, errs := auth.LoadDir(cfg.AuthDir); len(errs) > 0 || len(accounts) > 0 {
		for _, err := range errs {
			log.Printf("auth dir: %v", err)
		}
		p.Sync(accounts)
	}
	go p.Watch(ctx, cfg.AuthDir, 5*time.Second, func(err error) {
		log.Printf("auth dir: %v", err)
	})
	if err := p.LoadState(cfg.StateFile); err != nil {
		log.Printf("state: %v (starting cold)", err)
	}

	up := newUpstreamClient(cfg)
	models := newModelStore()
	go refreshModels(ctx, models, p, up, 30*time.Minute)

	var sched *tasks.Scheduler
	var dataStore *store.Store
	if cfg.Tasks.Enabled || cfg.UI.Enabled {
		storeDir := filepath.Dir(cfg.StateFile)
		if err := store.MigrateLegacy(filepath.Join(storeDir, "data"), storeDir); err != nil {
			return fmt.Errorf("migrate store: %w", err)
		}
		dataStore, err = store.Open(storeDir)
		if err != nil {
			return fmt.Errorf("open store: %w", err)
		}
	}

	if cfg.Tasks.Enabled {
		sched = tasks.New(tasks.Options{
			Dir:        cfg.Tasks.Dir,
			AuthDir:    cfg.AuthDir,
			Hours:      cfg.Tasks.Hours,
			Pool:       p,
			Upstream:   up,
			AccountGap: 3 * time.Second,
			Store:      dataStore,
		})
		go sched.Run(ctx)
		log.Printf("tasks: enabled (%d kinds)", len(cfg.Tasks.Hours))
	}

	var ui http.Handler
	var uiServer *webui.Server
	if cfg.UI.Enabled {
		secretPath := filepath.Join(filepath.Dir(cfg.StateFile), "ui.session.key")
		secret, err := webui.LoadOrCreateSecret(secretPath)
		if err != nil {
			return fmt.Errorf("session secret: %w", err)
		}
		uiServer, err = webui.New(webui.Options{
			Pool:         p,
			Upstream:     up,
			Login:        &accountlogin.Service{Client: up},
			AuthDir:      cfg.AuthDir,
			PasswordHash: cfg.UI.PasswordHash,
			SessionTTL:   cfg.SessionTTL(),
			Secret:       secret,
			Store:        dataStore,
			Tasks:        sched,
			Config:       cfg,
			ConfigPath:   configPath,
			OnSetup: func(updated config.Config) {
				k := updated.APIKey
				liveAPIKey.Store(&k)
			},
			OnAccountsChanged: models.requestRefresh,
			Updater:           upd,
		})
		if err != nil {
			return fmt.Errorf("web ui: %w", err)
		}
		ui = uiServer
	}

	// Usage accounting feeds the credits page. A deployment without the UI has
	// no reader for it, so it does not write the file at all.
	usageStore := dataStore
	if !cfg.UI.Enabled {
		usageStore = nil
	}

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: httpapi.NewRouter(httpapi.Options{
			APIKey:       cfg.APIKey,
			APIKeySource: func() string { return *liveAPIKey.Load() },
			Models:       cfg.Models,
			ModelSource:  models.get,
			Pool:         p,
			Upstream:     up,
			Usage:        usageStore,
			UI:           ui,
			Limiter:      limiter(cfg),
			CORSOrigins:  cfg.CORSOrigins,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		// A client that stalls mid-body would otherwise hold an in-flight slot
		// forever; SSE responses are unaffected because ReadTimeout only bounds
		// reading the request.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	// Persist pool state periodically so a crash costs at most one interval of
	// credits and cooldown knowledge.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := p.SaveState(cfg.StateFile); err != nil {
					log.Printf("save state: %v", err)
				}
			}
		}
	}()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		if uiServer != nil {
			uiServer.Close()
		}
		return err
	}
	log.Printf("version %s listening on %s (accounts: %d, ui: %v)",
		version.Version, cfg.Listen, p.Len(), cfg.UI.Enabled)
	if upd != nil {
		go runAutoUpdateCheck(ctx, upd)
	}
	if onReady != nil {
		onReady(cfg)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		if uiServer != nil {
			uiServer.Close()
		}
		return err
	case <-ctx.Done():
		log.Print("shutting down")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	if err := p.SaveState(cfg.StateFile); err != nil {
		log.Printf("save state on exit: %v", err)
	}
	// Usage writes are debounced while traffic flows; the last interval would
	// otherwise be lost on a clean shutdown.
	if dataStore != nil {
		if err := dataStore.FlushUsage(); err != nil {
			log.Printf("flush usage: %v", err)
		}
	}
	if uiServer != nil {
		uiServer.Close()
	}
	return nil
}

// limiter builds the /v1 rate limiter from config. A disabled limiter is nil,
// which the router treats as unlimited.
func limiter(cfg config.Config) *httpapi.Limiter {
	if !cfg.RateLimit.Enabled {
		return nil
	}
	return httpapi.NewLimiter(cfg.RateLimit.PerMinute)
}

func runAutoUpdateCheck(ctx context.Context, upd *updater.Service) {
	if upd == nil {
		return
	}
	wait := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		}
	}
	if !wait(15 * time.Second) {
		return
	}
	for {
		_, _ = upd.CheckCached(ctx)
		if !wait(6 * time.Hour) {
			return
		}
	}
}
