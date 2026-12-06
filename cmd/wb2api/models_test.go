package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

func TestModelStoreRequestRefreshTriggersImmediateFetch(t *testing.T) {
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if phase.Load() == 0 {
			if r.URL.Path == "/v3/config" {
				_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"model-a"}]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"model-a"}],"agents":[{"name":"cli","models":["model-a"]}]}}`)
			return
		}
		if r.URL.Path == "/v3/config" {
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"model-a"},{"id":"model-b"}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"model-a"},{"id":"model-b"}],"agents":[{"name":"cli","models":["model-a","model-b"]}]}}`)
	}))
	defer srv.Close()

	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", AccessToken: "tok", RealmName: auth.RealmCN}})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, ChatBaseGlobal: srv.URL}
	ms := newModelStore()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go refreshModels(ctx, ms, p, up, time.Hour)

	deadline := time.Now().Add(2 * time.Second)
	for len(ms.get()) != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(ms.get()); got != 1 {
		t.Fatalf("initial models len = %d, want 1", got)
	}

	phase.Store(1)
	ms.requestRefresh()

	deadline = time.Now().Add(2 * time.Second)
	for len(ms.get()) != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(ms.get()); got != 2 {
		t.Fatalf("refreshed models len = %d, want 2", got)
	}
}
