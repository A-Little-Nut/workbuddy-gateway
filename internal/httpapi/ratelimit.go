// Rate limiting for the /v1 surface.
package httpapi

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Limiter is a per-caller token bucket, refilled at a fixed rate.
//
// A sliding window was not used on purpose: a caller that bursts at a window
// boundary gets up to twice the limit with a fixed window, and a token bucket
// is what "N per minute, sustained" means. Capacity equals the per-minute
// budget, so an idle caller may spend it at once and steady traffic is capped
// at the configured rate.
type Limiter struct {
	mu       sync.Mutex
	rate     float64 // tokens per second
	capacity float64
	buckets  map[string]*bucket
	now      func() time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// NewLimiter returns a limiter allowing perMinute sustained requests per caller.
// A non-positive rate disables limiting and returns nil, which callers treat as
// "no limiter".
func NewLimiter(perMinute int) *Limiter {
	if perMinute <= 0 {
		return nil
	}
	return &Limiter{
		rate:     float64(perMinute) / 60,
		capacity: float64(perMinute),
		buckets:  make(map[string]*bucket),
		now:      time.Now,
	}
}

// Allow reports whether caller may issue one more request, and how long to
// wait when it may not.
func (l *Limiter) Allow(caller string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	b, ok := l.buckets[caller]
	if !ok {
		// New caller starts full: a first request should never be throttled.
		b = &bucket{tokens: l.capacity, last: now}
		l.buckets[caller] = b
		// Bound the map: callers are API keys, but a misconfigured deployment
		// that keys on something unbounded must not leak memory.
		if len(l.buckets) > 4096 {
			for k, v := range l.buckets {
				if now.Sub(v.last) > time.Minute {
					delete(l.buckets, k)
				}
			}
		}
	}

	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.capacity {
			b.tokens = l.capacity
		}
		b.last = now
	}

	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	// Time until the bucket holds one whole token again.
	need := (1 - b.tokens) / l.rate
	return false, time.Duration(need * float64(time.Second))
}

// callerKey identifies who is being limited. The API key is the unit: one key
// is one client as far as the gateway can tell. Without a key (open gateway)
// the client address is the next best thing, and "anonymous" is the fallback so
// the limiter never silently stops applying.
func callerKey(r *http.Request) string {
	if v := r.Header.Get("Authorization"); v != "" {
		return v
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "anonymous"
}

// middleware rejects the request with 429 and a Retry-After when the caller is
// over budget. The body matches the gateway's other error envelopes so clients
// parse one shape.
func (l *Limiter) middleware(next http.HandlerFunc) http.HandlerFunc {
	if l == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ok, wait := l.Allow(callerKey(r))
		if !ok {
			seconds := int(wait.Seconds())
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			writeErrorType(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limit_exceeded",
				"too many requests, slow down")
			return
		}
		next(w, r)
	}
}
