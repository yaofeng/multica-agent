package web

import (
	"encoding/base64"
	"testing"
	"time"
)

func TestPreSessionRandomExpiryAndCSRF(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	manager := newSessionManager(30*time.Minute, 8*time.Hour, 30*time.Minute, time.Minute, 5, clock.Now)
	id, csrf, err := manager.newPreSession()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(raw) != 32 {
		t.Fatalf("pre-session id is not 256 bits: len=%d err=%v", len(raw), err)
	}
	if len(csrf) < 32 {
		t.Fatalf("csrf token too short: %d", len(csrf))
	}
	got, ok := manager.preSession(id)
	if !ok || !secureEqual(got, csrf) {
		t.Fatal("pre-session lookup failed")
	}
	if _, ok := manager.preSession("missing"); ok {
		t.Fatal("unknown pre-session accepted")
	}
	clock.Advance(30 * time.Minute)
	if _, ok := manager.preSession(id); ok {
		t.Fatal("pre-session did not expire after TTL")
	}
	id2, _, err := manager.newPreSession()
	if err != nil {
		t.Fatal(err)
	}
	manager.consumePreSession(id2)
	if _, ok := manager.preSession(id2); ok {
		t.Fatal("consumed pre-session still valid")
	}
}

func TestSessionRotationTokensIdleAndAbsoluteExpiry(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	manager := newSessionManager(30*time.Minute, 8*time.Hour, 30*time.Minute, time.Minute, 5, clock.Now)
	id1, csrf1, err := manager.createSession()
	if err != nil {
		t.Fatal(err)
	}
	id2, csrf2, err := manager.createSession()
	if err != nil {
		t.Fatal(err)
	}
	if id1 == id2 || csrf1 == csrf2 {
		t.Fatal("new sessions must have distinct IDs and CSRF tokens")
	}
	raw, err := base64.RawURLEncoding.DecodeString(id1)
	if err != nil || len(raw) != 32 {
		t.Fatalf("session id is not 256 bits: len=%d err=%v", len(raw), err)
	}
	if _, ok := manager.session(id1); !ok {
		t.Fatal("fresh session invalid")
	}

	// Activity every 20 minutes keeps an idle session alive, and refreshes lastSeen.
	for i := 0; i < 4; i++ {
		clock.Advance(20 * time.Minute)
		if _, ok := manager.session(id1); !ok {
			t.Fatalf("session expired during active use at step %d", i+1)
		}
	}
	// 30 minutes of inactivity expires the session.
	clock.Advance(30 * time.Minute)
	if _, ok := manager.session(id1); ok {
		t.Fatal("idle session did not expire at 30 minutes")
	}

	// Absolute limit: frequent activity cannot extend past 8 hours.
	created := clock.Now()
	maxID, _, err := manager.createSession()
	if err != nil {
		t.Fatal(err)
	}
	for clock.Now().Sub(created) <= 8*time.Hour {
		clock.Advance(25 * time.Minute)
		if clock.Now().Sub(created) >= 8*time.Hour {
			break
		}
		if _, ok := manager.session(maxID); !ok {
			t.Fatalf("session expired early at %s", clock.Now().Sub(created))
		}
	}
	if _, ok := manager.session(maxID); ok {
		t.Fatal("session survived past the absolute 8 hour limit")
	}

	deleteID, _, err := manager.createSession()
	if err != nil {
		t.Fatal(err)
	}
	manager.deleteSession(deleteID)
	if _, ok := manager.session(deleteID); ok {
		t.Fatal("deleted session still valid")
	}
}

func TestLoginRateLimitWindowAndPerIPIsolation(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	manager := newSessionManager(30*time.Minute, 8*time.Hour, 30*time.Minute, time.Minute, 5, clock.Now)
	ip := "192.0.2.10"
	for i := 0; i < 5; i++ {
		if allowed, _ := manager.loginAllowed(ip); !allowed {
			t.Fatalf("attempt %d unexpectedly limited", i+1)
		}
		manager.recordLoginFailure(ip)
	}
	allowed, retry := manager.loginAllowed(ip)
	if allowed {
		t.Fatal("sixth attempt should be rate limited")
	}
	if retry <= 0 || retry > time.Minute {
		t.Fatalf("retry-after = %v, want in (0, 1m]", retry)
	}
	if other, _ := manager.loginAllowed("192.0.2.11"); !other {
		t.Fatal("rate limit leaked to another client IP")
	}
	clock.Advance(59 * time.Second)
	if allowed, _ := manager.loginAllowed(ip); allowed {
		t.Fatal("limit lifted before the window elapsed")
	}
	clock.Advance(time.Second)
	if allowed, _ := manager.loginAllowed(ip); !allowed {
		t.Fatal("limit did not reset after the window")
	}
	manager.recordLoginFailure(ip)
	manager.resetLoginFailures(ip)
	for i := 0; i < 5; i++ {
		if allowed, _ := manager.loginAllowed(ip); !allowed {
			t.Fatalf("reset did not clear failures at %d", i+1)
		}
		manager.recordLoginFailure(ip)
	}
}
