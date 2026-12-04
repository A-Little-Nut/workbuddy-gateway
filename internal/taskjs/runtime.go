// Package taskjs runs the gateway's task scripts in a pure-Go JavaScript
// engine. Scripts replace the Python helpers of the previous implementation:
// one engine, no interpreter on the host, no cgo.
package taskjs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/dop251/goja"
)

// Deps are the host services a script may use.
type Deps struct {
	HTTP *http.Client
	Logf func(format string, args ...any)
	Now  func() time.Time
}

// Runtime executes task scripts.
type Runtime struct {
	deps Deps
}

// New builds a runtime. Missing deps get harmless defaults.
func New(d Deps) *Runtime {
	if d.HTTP == nil {
		d.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	if d.Logf == nil {
		d.Logf = func(string, ...any) {}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Runtime{deps: d}
}

// Run evaluates src and calls its `run(ctx)` function with the supplied input.
//
// Scripts are synchronous by design: the host exposes blocking `sleep` and
// `http`, so a task reads top-to-bottom and there is no promise scheduler to
// reason about. Long sleeps are cancellable through ctx.
func (r *Runtime) Run(ctx context.Context, name, src string, input map[string]any) (any, error) {
	return r.RunBindings(ctx, name, src, input, nil)
}

// RunBindings is Run with extra host functions exposed to the script. Each value
// is bound as a global, so a task can call checkin() or refresh() that the
// scheduler closed over one account.
func (r *Runtime) RunBindings(ctx context.Context, name, src string, input map[string]any, extra map[string]any) (any, error) {
	vm := goja.New()
	vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))

	mustSet := func(k string, v any) {
		if err := vm.Set(k, v); err != nil {
			panic(err)
		}
	}

	mustSet("http", func(call goja.FunctionCall) goja.Value {
		req := call.Argument(0).Export()
		opts, ok := req.(map[string]any)
		if !ok {
			panic(vm.NewTypeError("http(): argument must be an object"))
		}
		resp, err := r.doHTTP(ctx, opts)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(resp)
	})

	mustSet("log", func(call goja.FunctionCall) goja.Value {
		parts := make([]any, 0, len(call.Arguments))
		for _, a := range call.Arguments {
			parts = append(parts, a.Export())
		}
		r.deps.Logf("[task:%s] %v", name, parts)
		return goja.Undefined()
	})

	mustSet("sleep", func(call goja.FunctionCall) goja.Value {
		ms := call.Argument(0).ToInteger()
		if ms > 0 {
			timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				panic(vm.NewGoError(ctx.Err()))
			case <-timer.C:
			}
		}
		return goja.Undefined()
	})

	for k, v := range extra {
		mustSet(k, v)
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			vm.Interrupt(ctx.Err())
		case <-done:
		}
	}()

	if _, err := vm.RunString(src); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	fn, ok := goja.AssertFunction(vm.Get("run"))
	if !ok {
		return nil, fmt.Errorf("%s: script must define function run(ctx)", name)
	}
	res, err := fn(goja.Undefined(), vm.ToValue(input))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return res.Export(), nil
}

func (r *Runtime) doHTTP(ctx context.Context, opts map[string]any) (map[string]any, error) {
	method := "GET"
	if v, ok := opts["method"].(string); ok && v != "" {
		method = strings.ToUpper(v)
	}
	url, _ := opts["url"].(string)
	if url == "" {
		return nil, errors.New("http(): url is required")
	}
	var body io.Reader
	if v, ok := opts["body"].(string); ok && v != "" {
		body = strings.NewReader(v)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if m, ok := opts["headers"].(map[string]any); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				req.Header.Set(k, s)
			}
		}
	}
	resp, err := r.deps.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"status": resp.StatusCode,
		"body":   string(raw),
	}, nil
}
