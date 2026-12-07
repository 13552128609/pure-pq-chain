package rpcapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientKey(t *testing.T) {
	for _, c := range []struct{ remote, xff, real, want string }{
		{"203.0.113.7:5000", "", "", "203.0.113.7"},
		{"203.0.113.7:5000", "1.2.3.4", "", "203.0.113.7"}, // headers ignored from non-loopback
		{"127.0.0.1:5000", "", "", ""},                     // local: exempt
		{"127.0.0.1:5000", "9.9.9.9, 1.2.3.4", "", "1.2.3.4"},
		{"[::1]:5000", "", "5.6.7.8", "5.6.7.8"},
		{"[2001:db8:1:2:3:4:5:6]:5000", "", "", "2001:db8:1:2::/64"},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.real != "" {
			r.Header.Set("X-Real-IP", c.real)
		}
		if got := clientKey(r); got != c.want {
			t.Errorf("%s xff=%q real=%q: key %q, want %q", c.remote, c.xff, c.real, got, c.want)
		}
	}
}

func TestRateLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	rl := NewRateLimiter(10, 20)
	rl.now = func() time.Time { return now }
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	h := rl.Wrap(ok)
	send := func(remote, body string) int {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	one := `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"}`
	batch := func(n int) string { return "[" + strings.TrimSuffix(strings.Repeat(one+",", n), ",") + "]" }

	// Burst of 20 calls, then limited.
	for i := 0; i < 20; i++ {
		if c := send("203.0.113.7:1", one); c != 200 {
			t.Fatalf("call %d: %d", i, c)
		}
	}
	if c := send("203.0.113.7:1", one); c != http.StatusTooManyRequests {
		t.Fatalf("21st call: %d, want 429", c)
	}
	// Other IPs and loopback are unaffected.
	if c := send("198.51.100.1:1", one); c != 200 {
		t.Fatalf("other ip: %d", c)
	}
	for i := 0; i < 100; i++ {
		if c := send("127.0.0.1:1", one); c != 200 {
			t.Fatalf("loopback: %d", c)
		}
	}
	// Refill: 1 s at 10/s = 10 calls; a 10-call batch fits, the next call does not.
	now = now.Add(time.Second)
	if c := send("203.0.113.7:1", batch(10)); c != 200 {
		t.Fatalf("batch after refill: %d", c)
	}
	if c := send("203.0.113.7:1", one); c != http.StatusTooManyRequests {
		t.Fatalf("after batch: %d, want 429", c)
	}
	// A batch larger than the bucket needs a full bucket (not rejected forever).
	now = now.Add(10 * time.Second)
	if c := send("203.0.113.7:1", batch(50)); c != 200 {
		t.Fatalf("oversized batch on full bucket: %d", c)
	}
	// Idle buckets are swept.
	now = now.Add(2 * time.Minute)
	send("198.51.100.2:1", one)
	if n := len(rl.buckets); n != 1 {
		t.Fatalf("%d buckets after sweep, want 1", n)
	}
	// Disabled.
	if NewRateLimiter(0, 10) != nil {
		t.Fatal("rate 0 should disable")
	}
}
