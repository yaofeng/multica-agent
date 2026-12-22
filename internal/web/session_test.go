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
	id2, csrf2, err := manager.newPreSession()
	if err != nil {
		t.Fatal(err)
	}
	sessionID, sessionCSRF, exchanged, err := manager.exchangePreSession(id2)
	if err != nil || !exchanged {
		t.Fatalf("pre-session exchange failed: exchanged=%v err=%v", exchanged, err)
	}
	if sessionID == "" || sessionCSRF == "" || sessionID == id2 || sessionCSRF == csrf2 {
		t.Fatal("exchange did not issue distinct session credentials")
	}
	if _, ok := manager.preSession(id2); ok {
		t.Fatal("exchanged pre-session still valid")
	}
	if _, _, exchanged, err := manager.exchangePreSession(id2); err != nil || exchanged {
		t.Fatalf("second exchange of same pre-session succeeded: exchanged=%v err=%v", exchanged, err)
	}
	if _, ok := manager.session(sessionID); !ok {
		t.Fatal("exchanged session missing")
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
		reservation, allowed, _ := manager.beginLoginAttempt(ip)
		if !allowed {
			t.Fatalf("attempt %d unexpectedly limited", i+1)
		}
		manager.finishLoginFailure(reservation)
	}
	reservation, allowed, retry := manager.beginLoginAttempt(ip)
	if allowed {
		t.Fatal("sixth attempt should be rate limited")
	}
	if reservation != nil {
		t.Fatal("denied attempt returned a reservation")
	}
	if retry <= 0 || retry > time.Minute {
		t.Fatalf("retry-after = %v, want in (0, 1m]", retry)
	}
	other, allowed, _ := manager.beginLoginAttempt("192.0.2.11")
	if !allowed {
		t.Fatal("rate limit leaked to another client IP")
	}
	manager.cancelLoginAttempt(other)
	clock.Advance(59 * time.Second)
	if _, allowed, _ := manager.beginLoginAttempt(ip); allowed {
		t.Fatal("limit lifted before the window elapsed")
	}
	clock.Advance(time.Second)
	reservation, allowed, _ = manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("limit did not reset after the window")
	}
	manager.finishLoginFailure(reservation)
	reservation, allowed, _ = manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("attempt after one failure unexpectedly limited")
	}
	manager.finishLoginSuccess(reservation)
	for i := 0; i < 5; i++ {
		reservation, allowed, _ := manager.beginLoginAttempt(ip)
		if !allowed {
			t.Fatalf("reset did not clear failures at %d", i+1)
		}
		manager.finishLoginFailure(reservation)
	}
}

func TestLoginRateLimitCountsInFlightAdmissions(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	manager := newSessionManager(30*time.Minute, 8*time.Hour, 30*time.Minute, time.Minute, 5, clock.Now)
	ip := "192.0.2.20"
	reservations := make([]*loginAttemptReservation, 0, 5)
	for i := 0; i < 5; i++ {
		reservation, allowed, _ := manager.beginLoginAttempt(ip)
		if !allowed {
			t.Fatalf("in-flight reservation %d unexpectedly denied", i+1)
		}
		reservations = append(reservations, reservation)
	}
	if _, allowed, _ := manager.beginLoginAttempt(ip); allowed {
		t.Fatal("sixth concurrent admission allowed while five attempts are in flight")
	}
	for _, reservation := range reservations {
		manager.cancelLoginAttempt(reservation)
	}
	if _, allowed, _ := manager.beginLoginAttempt(ip); !allowed {
		t.Fatal("cancelled in-flight attempts did not release their slots")
	}
}
