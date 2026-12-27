package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestSigninLimitGlobalBackoffAcrossRotatingIPs(t *testing.T) {
	g, h := testGate(t, t.TempDir(), ":3567", "", "")
	sess := setupAccount(t, g, h)

	now := time.Now()
	g.limit.now = func() time.Time { return now }

	// Rotate across signinGlobalFreeTries distinct source IPs so no single IP
	// hits the per-IP limit (signinFreeTries = 5), yet the global ceiling trips.
	for i := 1; i <= signinGlobalFreeTries; i++ {
		ip := fmt.Sprintf("10.0.1.%d", i)
		w := do(h, http.MethodPost, "/api/auth/login", `{"user":"admin","password":"wrong password"}`, "", ip)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("rotating try %d from %s: got %d, want 401", i, ip, w.Code)
		}
	}

	// Next login from a brand-new IP must be rejected with 429 + Retry-After.
	w := do(h, http.MethodPost, "/api/auth/login", `{"user":"admin","password":"wrong password"}`, "", "10.0.2.1")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("global backoff login from fresh IP: code=%d retry=%q, want 429", w.Code, w.Header().Get("Retry-After"))
	}

	// Step-up from another fresh IP is also protected by the global backoff ceiling.
	w = do(h, http.MethodPost, "/api/auth/step-up", `{"password":"wrong password"}`, sess, "10.0.2.2")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("global backoff step-up from fresh IP: code=%d retry=%q, want 429", w.Code, w.Header().Get("Retry-After"))
	}

	// Advance past the 1s global backoff; another wrong guess doubles it to 2s.
	now = now.Add(2 * time.Second)
	w = do(h, http.MethodPost, "/api/auth/login", `{"user":"admin","password":"wrong password"}`, "", "10.0.2.3")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("after 1s backoff elapsed: got %d, want 401", w.Code)
	}
	w = do(h, http.MethodPost, "/api/auth/login", `{"user":"admin","password":"wrong password"}`, "", "10.0.2.4")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "2" {
		t.Fatalf("expected 2s doubled global backoff, got code=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
	}

	// Advance past backoff; a legitimate sign-in succeeds and clears the global ceiling.
	now = now.Add(3 * time.Second)
	w = do(h, http.MethodPost, "/api/auth/login", `{"user":"admin","password":"correct horse battery"}`, "", "10.0.2.5")
	if w.Code != http.StatusOK {
		t.Fatalf("legitimate login after backoff: got %d (%s), want 200", w.Code, w.Body.String())
	}
	if d := g.limit.wait("10.0.2.6"); d > 0 {
		t.Fatalf("global backoff remained %v after valid sign-in", d)
	}

	// Quiet period past signinGlobalWindow resets accumulated global failures.
	for i := 1; i < signinGlobalFreeTries; i++ {
		g.limit.fail(fmt.Sprintf("10.0.3.%d", i))
	}
	now = now.Add(signinGlobalWindow + time.Minute)
	g.limit.fail("10.0.3.200")
	if d := g.limit.wait("10.0.3.201"); d > 0 {
		t.Fatalf("global failure count did not reset after quiet window: wait=%v", d)
	}
}
