package web

import (
	"testing"
	"time"
)

func TestLoadConfigRemovesLoginRateLimitOverridesAndBoundsSessionDurations(t *testing.T) {
	t.Setenv("MULTICA_WEB_LOGIN_WINDOW", "2s")
	t.Setenv("MULTICA_WEB_LOGIN_MAX_ATTEMPTS", "99")
	t.Setenv("MULTICA_WEB_SESSION_IDLE", "2h")
	t.Setenv("MULTICA_WEB_SESSION_MAX", "24h")
	cfg := LoadConfig()
	if cfg.LoginWindow != DefaultLoginWindow {
		t.Fatalf("LoginWindow = %v, want fixed default %v", cfg.LoginWindow, DefaultLoginWindow)
	}
	if cfg.LoginMaxAttempts != DefaultLoginMaxAttempts {
		t.Fatalf("LoginMaxAttempts = %d, want fixed default %d", cfg.LoginMaxAttempts, DefaultLoginMaxAttempts)
	}
	if cfg.SessionIdle != DefaultSessionIdle {
		t.Fatalf("SessionIdle above 30m upper bound = %v, want %v", cfg.SessionIdle, DefaultSessionIdle)
	}
	if cfg.SessionMax != DefaultSessionMax {
		t.Fatalf("SessionMax above 8h upper bound = %v, want %v", cfg.SessionMax, DefaultSessionMax)
	}

	t.Setenv("MULTICA_WEB_SESSION_IDLE", "10m")
	t.Setenv("MULTICA_WEB_SESSION_MAX", "2h")
	cfg = LoadConfig()
	if cfg.SessionIdle != 10*time.Minute {
		t.Fatalf("SessionIdle within upper bound = %v, want 10m", cfg.SessionIdle)
	}
	if cfg.SessionMax != 2*time.Hour {
		t.Fatalf("SessionMax within upper bound = %v, want 2h", cfg.SessionMax)
	}
}
