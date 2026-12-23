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

func TestLoadConfigBoundsMagpieTimeoutBelowFrontendWait(t *testing.T) {
	if MaxMagpieTimeout >= 20*time.Second || 20*time.Second-MaxMagpieTimeout < 5*time.Second {
		t.Fatalf("MaxMagpieTimeout = %v, want clearly below the 20s frontend wait", MaxMagpieTimeout)
	}
	t.Setenv("MULTICA_WEB_MAGPIE_TIMEOUT", "30s")
	if cfg := LoadConfig(); cfg.MagpieTimeout != DefaultMagpieTimeout {
		t.Fatalf("timeout above upper bound = %v, want default %v", cfg.MagpieTimeout, DefaultMagpieTimeout)
	}
	t.Setenv("MULTICA_WEB_MAGPIE_TIMEOUT", "12s")
	if cfg := LoadConfig(); cfg.MagpieTimeout != 12*time.Second {
		t.Fatalf("timeout within upper bound = %v, want 12s", cfg.MagpieTimeout)
	}
	t.Setenv("MULTICA_WEB_MAGPIE_TIMEOUT", "15s")
	if cfg := LoadConfig(); cfg.MagpieTimeout != MaxMagpieTimeout {
		t.Fatalf("timeout at upper bound = %v, want %v", cfg.MagpieTimeout, MaxMagpieTimeout)
	}
	t.Setenv("MULTICA_WEB_MAGPIE_TIMEOUT", "16s")
	if cfg := LoadConfig(); cfg.MagpieTimeout != DefaultMagpieTimeout {
		t.Fatalf("timeout above upper bound by 1s = %v, want default %v", cfg.MagpieTimeout, DefaultMagpieTimeout)
	}
	for _, raw := range []string{"0", "0s", "-5s", "invalid", ""} {
		t.Setenv("MULTICA_WEB_MAGPIE_TIMEOUT", raw)
		if cfg := LoadConfig(); cfg.MagpieTimeout != DefaultMagpieTimeout {
			t.Errorf("invalid timeout %q = %v, want default %v", raw, cfg.MagpieTimeout, DefaultMagpieTimeout)
		}
	}
}
