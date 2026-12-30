package web

import (
	"crypto/rand"
	"encoding/base64"
	"sync"
	"time"
)

type sessionRecord struct {
	id        string
	csrfToken string
	createdAt time.Time
	lastSeen  time.Time
}

type preSessionRecord struct {
	id        string
	csrfToken string
	createdAt time.Time
	expiresAt time.Time
}

type loginAttemptRecord struct {
	windowStart time.Time
	failures    int
	inFlight    int
}

type loginAttemptReservation struct {
	ip     string
	record *loginAttemptRecord
}

type sessionManager struct {
	mu          sync.Mutex
	sessions    map[string]*sessionRecord
	preSessions map[string]*preSessionRecord
	attempts    map[string]*loginAttemptRecord
	idle        time.Duration
	maximum     time.Duration
	preTTL      time.Duration
	loginWindow time.Duration
	maxAttempts int
	now         func() time.Time
}

func newSessionManager(idle, maximum, preTTL, loginWindow time.Duration, maxAttempts int, now func() time.Time) *sessionManager {
	if now == nil {
		now = time.Now
	}
	return &sessionManager{
		sessions:    make(map[string]*sessionRecord),
		preSessions: make(map[string]*preSessionRecord),
		attempts:    make(map[string]*loginAttemptRecord),
		idle:        idle,
		maximum:     maximum,
		preTTL:      preTTL,
		loginWindow: loginWindow,
		maxAttempts: maxAttempts,
		now:         now,
	}
}

func randomToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (m *sessionManager) newPreSession() (id, csrf string, err error) {
	id, err = randomToken()
	if err != nil {
		return "", "", err
	}
	csrf, err = randomToken()
	if err != nil {
		return "", "", err
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	m.preSessions[id] = &preSessionRecord{
		id: id, csrfToken: csrf, createdAt: now, expiresAt: now.Add(m.preTTL),
	}
	return id, csrf, nil
}

func (m *sessionManager) preSession(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	record, ok := m.preSessions[id]
	if !ok {
		return "", false
	}
	if !now.Before(record.expiresAt) {
		delete(m.preSessions, id)
		return "", false
	}
	return record.csrfToken, true
}

// exchangePreSession atomically consumes a valid pre-session and creates the
// session it authorizes. Only one caller can exchange a given pre-session; the
// lookup, deletion and session insertion happen under the same lock so
// concurrent successful logins cannot both issue sessions from it.
func (m *sessionManager) exchangePreSession(id string) (sessionID, csrf string, ok bool, err error) {
	if id == "" {
		return "", "", false, nil
	}
	sessionID, err = randomToken()
	if err != nil {
		return "", "", false, err
	}
	csrf, err = randomToken()
	if err != nil {
		return "", "", false, err
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	if _, exists := m.preSessions[id]; !exists {
		return "", "", false, nil
	}
	delete(m.preSessions, id)
	m.sessions[sessionID] = &sessionRecord{id: sessionID, csrfToken: csrf, createdAt: now, lastSeen: now}
	return sessionID, csrf, true, nil
}

func (m *sessionManager) createSession() (id, csrf string, err error) {
	id, err = randomToken()
	if err != nil {
		return "", "", err
	}
	csrf, err = randomToken()
	if err != nil {
		return "", "", err
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	m.sessions[id] = &sessionRecord{id: id, csrfToken: csrf, createdAt: now, lastSeen: now}
	return id, csrf, nil
}

func (m *sessionManager) session(id string) (sessionRecord, bool) {
	if id == "" {
		return sessionRecord{}, false
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.sessions[id]
	if !ok {
		return sessionRecord{}, false
	}
	if !now.Before(record.createdAt.Add(m.maximum)) || !now.Before(record.lastSeen.Add(m.idle)) {
		delete(m.sessions, id)
		return sessionRecord{}, false
	}
	record.lastSeen = now
	return *record, true
}

// peekSession validates a session without extending its idle deadline. It is
// used by background page polling so periodic reads never keep an otherwise
// idle admin session alive.
func (m *sessionManager) peekSession(id string) (sessionRecord, bool) {
	if id == "" {
		return sessionRecord{}, false
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.sessions[id]
	if !ok {
		return sessionRecord{}, false
	}
	if !now.Before(record.createdAt.Add(m.maximum)) || !now.Before(record.lastSeen.Add(m.idle)) {
		delete(m.sessions, id)
		return sessionRecord{}, false
	}
	return *record, true
}

func (m *sessionManager) deleteSession(id string) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
}

func (m *sessionManager) pruneLocked(now time.Time) {
	for id, record := range m.preSessions {
		if !now.Before(record.expiresAt) {
			delete(m.preSessions, id)
		}
	}
	for id, record := range m.sessions {
		if !now.Before(record.createdAt.Add(m.maximum)) || !now.Before(record.lastSeen.Add(m.idle)) {
			delete(m.sessions, id)
		}
	}
	for ip, record := range m.attempts {
		if now.Sub(record.windowStart) >= m.loginWindow {
			record.failures = 0
			record.windowStart = now
			if record.inFlight == 0 {
				delete(m.attempts, ip)
			}
		}
	}
}

// beginLoginAttempt atomically reserves one of the per-peer login slots. The
// reservation counts against the limit while password verification is still
// running, so concurrent requests cannot all pass the check before failures
// are recorded. The caller must settle the returned reservation with
// finishLoginSuccess, finishLoginFailure or cancelLoginAttempt.
func (m *sessionManager) beginLoginAttempt(ip string) (*loginAttemptReservation, bool, time.Duration) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	record := m.attempts[ip]
	if record == nil {
		record = &loginAttemptRecord{windowStart: now}
		m.attempts[ip] = record
	}
	if record.failures+record.inFlight >= m.maxAttempts {
		retry := m.loginWindow - now.Sub(record.windowStart)
		if retry < 0 {
			retry = 0
		}
		return nil, false, retry
	}
	record.inFlight++
	return &loginAttemptReservation{ip: ip, record: record}, true, 0
}

func (m *sessionManager) finishLoginFailure(reservation *loginAttemptReservation) {
	if reservation == nil {
		return
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	record := reservation.record
	if record == nil {
		return
	}
	// Keep every reservation on the peer's current record. In particular, a
	// window expiry resets only the failure count and window start; slots that
	// are still being verified stay counted until each request settles.
	if record.inFlight > 0 {
		record.inFlight--
	}
	if now.Sub(record.windowStart) >= m.loginWindow {
		record.failures = 0
		record.windowStart = now
	}
	record.failures++
	m.attempts[reservation.ip] = record
}

func (m *sessionManager) finishLoginSuccess(reservation *loginAttemptReservation) {
	if reservation == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record := reservation.record
	if record == nil {
		return
	}
	if record.inFlight > 0 {
		record.inFlight--
	}
	// A successful login releases only its own reservation and clears the
	// peer's failures. Other in-flight requests remain reserved on the same
	// record; the record is removed only once nothing is left on it.
	record.failures = 0
	if current := m.attempts[reservation.ip]; current == record && record.inFlight == 0 {
		delete(m.attempts, reservation.ip)
	}
}

func (m *sessionManager) cancelLoginAttempt(reservation *loginAttemptReservation) {
	if reservation == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record := reservation.record
	if record == nil {
		return
	}
	if record.inFlight > 0 {
		record.inFlight--
	}
	if current := m.attempts[reservation.ip]; current == record && record.failures == 0 && record.inFlight == 0 {
		delete(m.attempts, reservation.ip)
	}
}

func (m *sessionManager) sessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}
