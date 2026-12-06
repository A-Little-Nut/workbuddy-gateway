//go:build !windows || !wingui

package main

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/updater"
)

func runApp(configPath string, _ bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	exePath, _ := os.Executable()
	if abs, err := filepath.Abs(exePath); err == nil {
		exePath = abs
	}
	var restartRequested atomic.Bool
	upd := updater.New(updater.Options{
		IsGUI:          false,
		ExecutablePath: exePath,
		OnRestart: func() {
			restartRequested.Store(true)
			time.AfterFunc(400*time.Millisecond, cancel)
		},
	})

	if err := serveContextWithUpdater(ctx, configPath, upd, nil); err != nil {
		return err
	}
	if restartRequested.Load() && exePath != "" {
		return relaunchBinary(exePath)
	}
	return nil
}
