package rpcapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RateLimiter is per-client-IP JSON-RPC rate limiting for the HTTP endpoint:
// a token bucket per IP (IPv6 per /64) refilled at Rate calls per second,
// holding at most Burst. A batch costs one token per call in it.
//
// Requests from loopback are not limited, so local tools (pqnode attach over
// HTTP, an explorer on the same host) are unaffected. A reverse proxy on the
// same host should set X-Forwarded-For or X-Real-IP: for loopback requests
// carrying one, the client address from that header is limited instead. The
// headers are ignored on requests from any other address.
type RateLimiter struct {
	Rate  float64 // calls per second per IP; <= 0 disables limiting
	Burst int     // bucket size (max calls at once)

	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
	now       func() time.Time // for tests
}

type bucket struct {
	tokens float64
	last   time.Time
}

// maxPeekBody matches geth's default HTTP body limit; larger bodies are
// rejected by the rpc server anyway.
const maxPeekBody = 5 * 1024 * 1024

// NewRateLimiter returns a limiter (nil when rate <= 0).
func NewRateLimiter(rate float64, burst int) *RateLimiter {
	if rate <= 0 {
		return nil
	}
	if burst < 1 {
		burst = int(math.Ceil(rate))
	}
	return &RateLimiter{Rate: rate, Burst: burst, buckets: map[string]*bucket{}, now: time.Now}
}

// Wrap returns next guarded by the limiter (next itself when rl is nil).
func (rl *RateLimiter) Wrap(next http.Handler) http.Handler {
	if rl == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := clientKey(r)
		if key == "" || r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		cost := 1
		if r.Body != nil {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxPeekBody+1))
			r.Body.Close()
			if err != nil {
				http.Error(w, "cannot read request", http.StatusBadRequest)
				return
			}
			cost = callCount(body)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		if wait, ok := rl.allow(key, cost); !ok {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", fmt.Sprint(int(math.Ceil(wait.Seconds()))))
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32005,"message":"rate limit exceeded"}}`+"\n")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allow takes cost tokens from key's bucket; when it cannot, it reports how
// long until enough tokens are back.
func (rl *RateLimiter) allow(key string, cost int) (time.Duration, bool) {
	c := float64(cost)
	if c > float64(rl.Burst) {
		c = float64(rl.Burst) // a batch bigger than the bucket needs a full bucket
	}
	now := rl.now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if now.Sub(rl.lastSweep) > time.Minute {
		full := time.Duration(float64(rl.Burst) / rl.Rate * float64(time.Second))
		for k, b := range rl.buckets {
			if now.Sub(b.last) > full {
				delete(rl.buckets, k) // refilled anyway
			}
		}
		rl.lastSweep = now
	}
	b := rl.buckets[key]
	if b == nil {
		b = &bucket{tokens: float64(rl.Burst), last: now}
		rl.buckets[key] = b
	}
	b.tokens = math.Min(float64(rl.Burst), b.tokens+now.Sub(b.last).Seconds()*rl.Rate)
	b.last = now
	if b.tokens < c {
		return time.Duration((c - b.tokens) / rl.Rate * float64(time.Second)), false
	}
	b.tokens -= c
	return 0, true
}

// callCount is the number of calls in a JSON-RPC body (1 unless a batch).
func callCount(body []byte) int {
	t := bytes.TrimLeft(body, " \t\r\n")
	if len(t) == 0 || t[0] != '[' {
		return 1
	}
	var batch []json.RawMessage
	if json.Unmarshal(t, &batch) != nil || len(batch) == 0 {
		return 1
	}
	return len(batch)
}

// clientKey is the rate-limit key of r: the client IP (IPv6: its /64), or ""
// for an unlimited local request.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if ip.IsLoopback() {
		fwd := strings.TrimSpace(r.Header.Get("X-Real-IP"))
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			fwd = strings.TrimSpace(parts[len(parts)-1]) // appended by our proxy
		}
		if ip = net.ParseIP(fwd); ip == nil || ip.IsLoopback() {
			return ""
		}
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}
