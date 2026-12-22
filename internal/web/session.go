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

func (m *sessionManager) consumePreSession(id string) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.preSessions, id)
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
			delete(m.attempts, ip)
		}
	}
}

func (m *sessionManager) loginAllowed(ip string) (bool, time.Duration) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.attempts[ip]
	if !ok {
		return true, 0
	}
	if elapsed := now.Sub(record.windowStart); elapsed >= m.loginWindow {
		delete(m.attempts, ip)
		return true, 0
	} else if record.failures >= m.maxAttempts {
		retry := m.loginWindow - elapsed
		if retry < 0 {
			retry = 0
		}
		return false, retry
	}
	return true, 0
}

func (m *sessionManager) recordLoginFailure(ip string) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.attempts[ip]
	if !ok || now.Sub(record.windowStart) >= m.loginWindow {
		m.attempts[ip] = &loginAttemptRecord{windowStart: now, failures: 1}
		return
	}
	record.failures++
}

func (m *sessionManager) resetLoginFailures(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.attempts, ip)
}

func (m *sessionManager) sessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}
