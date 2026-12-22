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

func TestLoginSuccessKeepsOtherInFlightReservations(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	manager := newSessionManager(30*time.Minute, 8*time.Hour, 30*time.Minute, time.Minute, 3, clock.Now)
	ip := "192.0.2.30"
	first, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("first reservation unexpectedly denied")
	}
	second, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("second reservation unexpectedly denied")
	}
	third, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("third reservation unexpectedly denied")
	}
	record := manager.attempts[ip]
	if first.record != record || second.record != record || third.record != record {
		t.Fatal("concurrent reservations did not share one attempt record")
	}

	// The successful login releases only its own slot and clears failures.
	manager.finishLoginSuccess(first)
	if got := manager.attempts[ip]; got != record {
		t.Fatal("success removed the shared record while other reservations are in flight")
	}
	if record.inFlight != 2 || record.failures != 0 {
		t.Fatalf("after success: inFlight=%d failures=%d, want 2 and 0", record.inFlight, record.failures)
	}

	// Two reservations remain active, so exactly one more admission fits and
	// the next request must be rejected: the per-peer concurrent cap holds.
	fourth, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("one free slot was not admitted after a success released its reservation")
	}
	if fifth, allowed, _ := manager.beginLoginAttempt(ip); allowed {
		t.Fatal("concurrent admissions exceeded the cap after a success overlapped in-flight attempts")
	} else if fifth != nil {
		t.Fatal("denied concurrent admission returned a reservation")
	}

	// Settling the remaining reservations must update the same record.
	manager.finishLoginFailure(second)
	if record.inFlight != 2 || record.failures != 1 {
		t.Fatalf("after one failed overlap: inFlight=%d failures=%d, want 2 and 1", record.inFlight, record.failures)
	}
	manager.cancelLoginAttempt(fourth)
	if record.inFlight != 1 || record.failures != 1 {
		t.Fatalf("after cancelled overlap: inFlight=%d failures=%d, want 1 and 1", record.inFlight, record.failures)
	}
	manager.finishLoginFailure(third)
	if got := manager.attempts[ip]; got != record {
		t.Fatal("attempt record was replaced while settling reservations")
	}
	if record.inFlight != 0 || record.failures != 2 {
		t.Fatalf("after all overlaps settled: inFlight=%d failures=%d, want 0 and 2", record.inFlight, record.failures)
	}

	// The record now has failures but no reservations: it must remain until a
	// success clears the failures.
	next, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("attempt below the failure limit was denied")
	}
	manager.finishLoginSuccess(next)
	if _, exists := manager.attempts[ip]; exists {
		t.Fatal("record with zero failures and zero in-flight reservations was retained after success")
	}
}

func TestLoginWindowExpiryKeepsInFlightReservations(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	manager := newSessionManager(30*time.Minute, 8*time.Hour, 30*time.Minute, time.Minute, 3, clock.Now)
	ip := "192.0.2.31"
	for i := 0; i < 2; i++ {
		reservation, allowed, _ := manager.beginLoginAttempt(ip)
		if !allowed {
			t.Fatalf("failure reservation %d unexpectedly denied", i+1)
		}
		manager.finishLoginFailure(reservation)
	}
	inFlight, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("third attempt unexpectedly denied before the window expired")
	}
	record := manager.attempts[ip]
	clock.Advance(time.Minute + time.Second)
	expiredAt := clock.Now()

	// Pruning an expired window clears failures and restarts the window, but
	// keeps the record because one reservation is still in flight. That slot
	// still counts against the cap, so only two new admissions are possible.
	firstNew, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("attempt after window expiry was denied despite free capacity")
	}
	if got := manager.attempts[ip]; got != record {
		t.Fatal("prune replaced a record that still had an in-flight reservation")
	}
	if record.failures != 0 || !record.windowStart.Equal(expiredAt) {
		t.Fatalf("after expiry prune: failures=%d windowStart=%s, want 0 and %s", record.failures, record.windowStart, expiredAt)
	}
	if record.inFlight != 2 {
		t.Fatalf("after expiry prune: inFlight=%d, want 2", record.inFlight)
	}
	secondNew, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("second post-expiry admission unexpectedly denied")
	}
	if thirdNew, allowed, _ := manager.beginLoginAttempt(ip); allowed {
		t.Fatal("window expiry allowed concurrent admissions to exceed the cap")
	} else if thirdNew != nil {
		t.Fatal("denied post-expiry admission returned a reservation")
	}

	// Releasing one reservation after expiry keeps the record, clears the
	// success's failures, and restores exactly one admission slot.
	manager.finishLoginSuccess(inFlight)
	if got := manager.attempts[ip]; got != record {
		t.Fatal("success after expiry pruned a still-active record")
	}
	if record.inFlight != 2 || record.failures != 0 {
		t.Fatalf("after post-expiry success: inFlight=%d failures=%d, want 2 and 0", record.inFlight, record.failures)
	}
	if _, allowed, _ := manager.beginLoginAttempt(ip); !allowed {
		t.Fatal("success did not release exactly its own post-expiry reservation")
	}
	if _, allowed, _ := manager.beginLoginAttempt(ip); allowed {
		t.Fatal("post-expiry success released more slots than its own reservation")
	}
	manager.finishLoginFailure(firstNew)
	if record.inFlight != 2 || record.failures != 1 {
		t.Fatalf("after post-expiry failure: inFlight=%d failures=%d, want 2 and 1", record.inFlight, record.failures)
	}
	if _, allowed, _ := manager.beginLoginAttempt(ip); allowed {
		t.Fatal("post-expiry failure was not counted on the shared record")
	}
	manager.cancelLoginAttempt(secondNew)
	if got := manager.attempts[ip]; got != record {
		t.Fatal("cancelling a post-expiry reservation replaced the shared record")
	}
}

func TestLoginFailureAfterWindowExpiryKeepsSharedRecord(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	manager := newSessionManager(30*time.Minute, 8*time.Hour, 30*time.Minute, time.Minute, 2, clock.Now)
	ip := "192.0.2.32"
	first, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("first reservation unexpectedly denied")
	}
	record := manager.attempts[ip]
	second, allowed, _ := manager.beginLoginAttempt(ip)
	if !allowed {
		t.Fatal("second reservation unexpectedly denied")
	}
	clock.Advance(time.Minute + time.Second)
	expiredAt := clock.Now()
	manager.finishLoginFailure(first)
	if got := manager.attempts[ip]; got != record {
		t.Fatal("failure after window expiry replaced the shared record")
	}
	if record.inFlight != 1 || record.failures != 1 || !record.windowStart.Equal(expiredAt) {
		t.Fatalf("after expired failure: inFlight=%d failures=%d windowStart=%s, want 1, 1, %s", record.inFlight, record.failures, record.windowStart, expiredAt)
	}
	if _, allowed, _ := manager.beginLoginAttempt(ip); allowed {
		t.Fatal("expired failure did not reserve capacity while its peer stayed in flight")
	}
	manager.finishLoginSuccess(second)
	if _, exists := manager.attempts[ip]; exists {
		t.Fatal("fully settled success record was retained")
	}
	if record.inFlight != 0 || record.failures != 0 {
		t.Fatalf("after clearing expired failure: inFlight=%d failures=%d, want 0 and 0", record.inFlight, record.failures)
	}
}
