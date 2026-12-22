package web

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRuntimeContractPathsAreUnderMulticaMount(t *testing.T) {
	home := "/home/ubuntu"
	paths := RuntimeContractForHome(home)
	wantDir := filepath.Join(home, ".multica", "web-runtime")
	if paths.Dir != wantDir {
		t.Fatalf("contract dir = %q, want %q", paths.Dir, wantDir)
	}
	if paths.Marker != filepath.Join(wantDir, "takeover.json") {
		t.Fatalf("marker path = %q", paths.Marker)
	}
	if paths.Lock != filepath.Join(wantDir, "runtime.lock") {
		t.Fatalf("lock path = %q", paths.Lock)
	}
	if paths.Marker == paths.Lock {
		t.Fatal("marker and lock must be distinct files")
	}
	if RuntimeContractDirName == "profiles" {
		t.Fatal("contract directory must stay outside the CLI profile glob")
	}
	if RuntimeContractOwner != "multica-web" {
		t.Fatalf("owner = %q", RuntimeContractOwner)
	}
}

func TestTakeoverMarkerDefaultsAndRoundTrip(t *testing.T) {
	marker := NewTakeoverMarker("main")
	if marker.Version != 2 {
		t.Fatalf("version = %d, want 2", marker.Version)
	}
	if marker.Owner != RuntimeContractOwner {
		t.Fatalf("owner = %q", marker.Owner)
	}
	if marker.Profile != "main" {
		t.Fatalf("profile = %q", marker.Profile)
	}
	if err := marker.Validate(); err != nil {
		t.Fatalf("default marker invalid: %v", err)
	}
	for _, service := range []string{ServiceMultica, ServiceMagpie} {
		mode, err := marker.ModeFor(service)
		if err != nil {
			t.Fatalf("ModeFor(%s): %v", service, err)
		}
		if mode != RuntimeModeInherited {
			t.Fatalf("default %s mode = %q, want %q", service, mode, RuntimeModeInherited)
		}
	}

	raw, err := json.Marshal(marker)
	if err != nil {
		t.Fatalf("marshal marker: %v", err)
	}
	parsed, err := ParseTakeoverMarker(raw)
	if err != nil {
		t.Fatalf("parse round-trip marker: %v", err)
	}
	if !reflect.DeepEqual(parsed, marker) {
		t.Fatalf("round-trip marker = %#v, want %#v", parsed, marker)
	}
}

func TestParseTakeoverMarkerAcceptsPerServiceModes(t *testing.T) {
	cases := []struct {
		name        string
		multica     string
		magpie      string
		wantMultica string
		wantMagpie  string
	}{
		{"both inherited", "inherited", "inherited", RuntimeModeInherited, RuntimeModeInherited},
		{"magpie takeover only", "inherited", "takeover", RuntimeModeInherited, RuntimeModeTakeover},
		{"multica takeover only", "takeover", "inherited", RuntimeModeTakeover, RuntimeModeInherited},
		{"multica disabled", "disabled", "inherited", RuntimeModeDisabled, RuntimeModeInherited},
		{"magpie disabled", "inherited", "disabled", RuntimeModeInherited, RuntimeModeDisabled},
		{"both takeover", "takeover", "takeover", RuntimeModeTakeover, RuntimeModeTakeover},
		{"mixed takeover disabled", "disabled", "takeover", RuntimeModeDisabled, RuntimeModeTakeover},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"` +
				tc.multica + `"},"magpie":{"mode":"` + tc.magpie + `"}}}`
			marker, err := ParseTakeoverMarker([]byte(input))
			if err != nil {
				t.Fatalf("ParseTakeoverMarker: %v", err)
			}
			gotMultica, err := marker.ModeFor(ServiceMultica)
			if err != nil {
				t.Fatalf("ModeFor(multica): %v", err)
			}
			gotMagpie, err := marker.ModeFor(ServiceMagpie)
			if err != nil {
				t.Fatalf("ModeFor(magpie): %v", err)
			}
			if gotMultica != tc.wantMultica || gotMagpie != tc.wantMagpie {
				t.Fatalf("modes = (%q, %q), want (%q, %q)", gotMultica, gotMagpie, tc.wantMultica, tc.wantMagpie)
			}
		})
	}
}

func TestParseTakeoverMarkerRejectsCorruptWithManualRecovery(t *testing.T) {
	valid := `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"takeover"}}}`
	cases := map[string]string{
		"empty":                      "",
		"malformed":                  `{"version":2`,
		"json array":                 `[]`,
		"json null":                  `null`,
		"unknown top field":          `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}},"extra":true}`,
		"unknown service field":      `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"},"other":{"mode":"inherited"}}}`,
		"unknown service mode field": `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited","extra":1},"magpie":{"mode":"inherited"}}}`,
		"missing services":           `{"version":2,"owner":"multica-web","profile":"main"}`,
		"null services":              `{"version":2,"owner":"multica-web","profile":"main","services":null}`,
		"missing multica":            `{"version":2,"owner":"multica-web","profile":"main","services":{"magpie":{"mode":"inherited"}}}`,
		"missing magpie":             `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"}}}`,
		"invalid multica mode":       `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"replace"},"magpie":{"mode":"inherited"}}}`,
		"invalid magpie mode":        `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":""}}}`,
		"version 1":                  `{"version":1,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"version 3":                  `{"version":3,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"wrong owner":                `{"version":2,"owner":"other","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"empty profile":              `{"version":2,"owner":"multica-web","profile":"","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"profile traversal":          `{"version":2,"owner":"multica-web","profile":"../main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"trailing JSON value":        valid + "\n{}",
		"duplicate top version":      `{"version":2,"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"duplicate top owner":        `{"version":2,"owner":"multica-web","owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"duplicate top services":     `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}},"services":{"multica":{"mode":"takeover"},"magpie":{"mode":"inherited"}}}`,
		"duplicate service key":      `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"multica":{"mode":"takeover"},"magpie":{"mode":"inherited"}}}`,
		"duplicate magpie key":       `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"},"magpie":{"mode":"takeover"}}}`,
		"duplicate mode":             `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited","mode":"takeover"},"magpie":{"mode":"inherited"}}}`,
		"duplicate mode magpie":      `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited","mode":"disabled"}}}`,
		"case alias version":         `{"Version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"case alias owner":           `{"version":2,"Owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"case alias profile":         `{"version":2,"owner":"multica-web","PROFILE":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"case alias services":        `{"version":2,"owner":"multica-web","profile":"main","Services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"case alias service key":     `{"version":2,"owner":"multica-web","profile":"main","services":{"Multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"case alias magpie key":      `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"MAGPIE":{"mode":"inherited"}}}`,
		"case alias mode":            `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"Mode":"inherited"},"magpie":{"mode":"inherited"}}}`,
		"escaped duplicate field":    `{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"inherited"}},"\u0076ersion":2}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseTakeoverMarker([]byte(input))
			if err == nil {
				t.Fatal("ParseTakeoverMarker accepted corrupt marker")
			}
			if !errors.Is(err, ErrRuntimeMarkerCorrupt) {
				t.Fatalf("error = %v, want ErrRuntimeMarkerCorrupt", err)
			}
			if !strings.Contains(err.Error(), "manually") || !strings.Contains(err.Error(), "restore") {
				t.Fatalf("corrupt error lacks manual recovery guidance: %v", err)
			}
		})
	}
}

func TestLoadTakeoverMarkerMissingValidAndCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, RuntimeTakeoverMarkerName)

	marker, exists, err := LoadTakeoverMarker(path)
	if err != nil || exists {
		t.Fatalf("missing marker = (%#v, %v, %v), want zero, false, nil", marker, exists, err)
	}
	if !reflect.DeepEqual(marker, TakeoverMarker{}) {
		t.Fatalf("missing marker value = %#v, want zero", marker)
	}

	valid := NewTakeoverMarker("main")
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	loaded, exists, err := LoadTakeoverMarker(path)
	if err != nil || !exists {
		t.Fatalf("valid marker = (%#v, %v, %v), want exists and nil error", loaded, exists, err)
	}
	if !reflect.DeepEqual(loaded, valid) {
		t.Fatalf("loaded marker = %#v, want %#v", loaded, valid)
	}

	t.Run("malformed file", func(t *testing.T) {
		bad := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(bad, []byte("{not-json\n"), 0o600); err != nil {
			t.Fatalf("write bad marker: %v", err)
		}
		_, exists, err := LoadTakeoverMarker(bad)
		if err == nil || !errors.Is(err, ErrRuntimeMarkerCorrupt) {
			t.Fatalf("error = %v, want ErrRuntimeMarkerCorrupt", err)
		}
		if !exists {
			t.Fatal("existing corrupt marker must report exists=true")
		}
	})

	t.Run("oversized file", func(t *testing.T) {
		large := filepath.Join(dir, "large.json")
		if err := os.WriteFile(large, []byte(strings.Repeat(" ", maximumRuntimeMarkerLen+1)), 0o600); err != nil {
			t.Fatalf("write large marker: %v", err)
		}
		_, exists, err := LoadTakeoverMarker(large)
		if err == nil || !errors.Is(err, ErrRuntimeMarkerCorrupt) || !exists {
			t.Fatalf("oversized marker = (exists=%v, err=%v), want corrupt error and exists", exists, err)
		}
	})

	t.Run("symlink marker", func(t *testing.T) {
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(path, link); err != nil {
			t.Fatalf("symlink marker: %v", err)
		}
		_, exists, err := LoadTakeoverMarker(link)
		if err == nil || !errors.Is(err, ErrRuntimeMarkerCorrupt) || !exists {
			t.Fatalf("symlink marker = (exists=%v, err=%v), want corrupt error and exists", exists, err)
		}
	})

	t.Run("directory marker", func(t *testing.T) {
		asDir := filepath.Join(dir, "dir.json")
		if err := os.Mkdir(asDir, 0o700); err != nil {
			t.Fatalf("mkdir marker: %v", err)
		}
		_, exists, err := LoadTakeoverMarker(asDir)
		if err == nil || !errors.Is(err, ErrRuntimeMarkerCorrupt) || !exists {
			t.Fatalf("directory marker = (exists=%v, err=%v), want corrupt error and exists", exists, err)
		}
	})
}

func TestRuntimeServiceModeMissingMarkerIsInherited(t *testing.T) {
	for _, service := range []string{ServiceMultica, ServiceMagpie} {
		mode, err := RuntimeServiceMode(TakeoverMarker{}, false, service)
		if err != nil {
			t.Fatalf("missing marker Mode(%s): %v", service, err)
		}
		if mode != RuntimeModeInherited {
			t.Fatalf("missing marker mode(%s) = %q, want %q", service, mode, RuntimeModeInherited)
		}
	}
	if _, err := RuntimeServiceMode(TakeoverMarker{}, false, "unknown"); err == nil {
		t.Fatal("unknown service must be rejected")
	} else if errors.Is(err, ErrRuntimeMarkerCorrupt) {
		t.Fatalf("unknown service should not look like a corrupt marker: %v", err)
	}
	corrupt := NewTakeoverMarker("main")
	corrupt.Version = 1
	if _, err := RuntimeServiceMode(corrupt, true, ServiceMultica); !errors.Is(err, ErrRuntimeMarkerCorrupt) {
		t.Fatalf("corrupt marker mode error = %v, want ErrRuntimeMarkerCorrupt", err)
	}
}

func TestRuntimeLegacyStartupAllowedSemantics(t *testing.T) {
	magpieTakeover := NewTakeoverMarker("main")
	magpieTakeover.Services.Magpie.Mode = RuntimeModeTakeover
	multicaTakeover := NewTakeoverMarker("main")
	multicaTakeover.Services.Multica.Mode = RuntimeModeTakeover
	multicaDisabled := NewTakeoverMarker("main")
	multicaDisabled.Services.Multica.Mode = RuntimeModeDisabled
	magpieDisabled := NewTakeoverMarker("main")
	magpieDisabled.Services.Magpie.Mode = RuntimeModeDisabled
	bothTakeover := NewTakeoverMarker("main")
	bothTakeover.Services.Multica.Mode = RuntimeModeTakeover
	bothTakeover.Services.Magpie.Mode = RuntimeModeTakeover

	cases := []struct {
		name        string
		marker      TakeoverMarker
		exists      bool
		service     string
		lockActive  bool
		wantAllowed bool
	}{
		{"missing marker multica idle", TakeoverMarker{}, false, ServiceMultica, false, true},
		{"missing marker magpie idle", TakeoverMarker{}, false, ServiceMagpie, false, true},
		{"missing marker lock active blocks multica", TakeoverMarker{}, false, ServiceMultica, true, false},
		{"missing marker lock active blocks magpie", TakeoverMarker{}, false, ServiceMagpie, true, false},
		{"default marker multica idle", NewTakeoverMarker("main"), true, ServiceMultica, false, true},
		{"default marker magpie idle", NewTakeoverMarker("main"), true, ServiceMagpie, false, true},
		{"magpie takeover leaves multica startup allowed", magpieTakeover, true, ServiceMultica, false, true},
		{"magpie takeover blocks magpie when lock idle", magpieTakeover, true, ServiceMagpie, false, false},
		{"magpie takeover persists after lock release", magpieTakeover, true, ServiceMagpie, false, false},
		{"multica takeover leaves magpie allowed", multicaTakeover, true, ServiceMagpie, false, true},
		{"multica takeover blocks multica", multicaTakeover, true, ServiceMultica, false, false},
		{"multica disabled blocks multica", multicaDisabled, true, ServiceMultica, false, false},
		{"multica disabled leaves magpie allowed", multicaDisabled, true, ServiceMagpie, false, true},
		{"magpie disabled blocks magpie", magpieDisabled, true, ServiceMagpie, false, false},
		{"magpie disabled leaves multica allowed", magpieDisabled, true, ServiceMultica, false, true},
		{"both takeover blocks both", bothTakeover, true, ServiceMultica, false, false},
		{"active lock blocks inherited multica", NewTakeoverMarker("main"), true, ServiceMultica, true, false},
		{"active lock blocks inherited magpie", NewTakeoverMarker("main"), true, ServiceMagpie, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allowed, err := RuntimeLegacyStartupAllowed(tc.marker, tc.exists, tc.service, tc.lockActive)
			if err != nil {
				t.Fatalf("RuntimeLegacyStartupAllowed: %v", err)
			}
			if allowed != tc.wantAllowed {
				t.Fatalf("allowed = %v, want %v", allowed, tc.wantAllowed)
			}
		})
	}

	t.Run("corrupt marker fails closed", func(t *testing.T) {
		corrupt := NewTakeoverMarker("main")
		corrupt.Owner = "someone-else"
		allowed, err := RuntimeLegacyStartupAllowed(corrupt, true, ServiceMultica, false)
		if err == nil || !errors.Is(err, ErrRuntimeMarkerCorrupt) {
			t.Fatalf("error = %v, want ErrRuntimeMarkerCorrupt", err)
		}
		if allowed {
			t.Fatal("corrupt marker must not allow startup")
		}
	})

	t.Run("unknown service rejected", func(t *testing.T) {
		if _, err := RuntimeLegacyStartupAllowed(NewTakeoverMarker("main"), true, "other", false); err == nil {
			t.Fatal("unknown service must be rejected")
		}
	})
}

func TestRuntimePATInjectionContract(t *testing.T) {
	if RuntimePATSecretName != "multica_pat" {
		t.Fatalf("PAT secret name = %q", RuntimePATSecretName)
	}
	if RuntimePATSecretPath != "/run/secrets/multica_pat" {
		t.Fatalf("PAT container path = %q", RuntimePATSecretPath)
	}
	if RuntimePATSecretPath != filepath.Join("/run/secrets", RuntimePATSecretName) {
		t.Fatalf("PAT paths are inconsistent: %q vs %q", RuntimePATSecretPath, RuntimePATSecretName)
	}
	secretsDir := filepath.Join("project", "secrets", "web")
	hostPath := RuntimePATHostPath(secretsDir)
	if hostPath != filepath.Join(secretsDir, "multica_pat") {
		t.Fatalf("host PAT path = %q", hostPath)
	}
	if filepath.Base(hostPath) != RuntimePATSecretName {
		t.Fatalf("host PAT basename = %q", filepath.Base(hostPath))
	}
	if hostPath == filepath.Join(secretsDir, "web_admin_digest") || hostPath == filepath.Join(secretsDir, "web_master") {
		t.Fatal("optional PAT path must stay distinct from Web initialization secrets")
	}
}

func TestNormalizeRuntimeProfile(t *testing.T) {
	if got := NormalizeRuntimeProfile(""); got != "main" {
		t.Fatalf("NormalizeRuntimeProfile(\"\") = %q, want main", got)
	}
	if got := NormalizeRuntimeProfile("main"); got != "main" {
		t.Fatalf("NormalizeRuntimeProfile(main) = %q", got)
	}
	if got := NormalizeRuntimeProfile("dev"); got != "dev" {
		t.Fatalf("NormalizeRuntimeProfile(dev) = %q", got)
	}
}

func TestRuntimeLegacyStartupDecisionMulticaInheritedIgnoresMarkerProfile(t *testing.T) {
	marker := NewTakeoverMarker("main")
	marker.Services.Magpie.Mode = RuntimeModeTakeover

	for _, tc := range []struct {
		name           string
		requested      string
		wantNormalized string
	}{
		{"empty defaults to main", "", "main"},
		{"same profile", "main", "main"},
		{"different profile is not a conflict", "dev", "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := RuntimeLegacyStartupDecision(marker, true, ServiceMultica, tc.requested, false)
			if err != nil {
				t.Fatalf("decision: %v", err)
			}
			if !decision.Allowed {
				t.Fatal("multica inherited must keep the legacy startup path open while lock is idle")
			}
			if decision.Mode != RuntimeModeInherited {
				t.Fatalf("mode = %q, want inherited", decision.Mode)
			}
			if decision.RecordedProfile != "main" || decision.RequestedProfile != tc.wantNormalized {
				t.Fatalf("profiles = (recorded %q, requested %q), want (main, %q)",
					decision.RecordedProfile, decision.RequestedProfile, tc.wantNormalized)
			}
			if decision.ProfileConflict {
				t.Fatal("multica inherited must not report a profile conflict")
			}
			if decision.Recovery != "" {
				t.Fatalf("unexpected recovery text: %q", decision.Recovery)
			}
		})
	}

	t.Run("missing marker keeps legacy path for any profile", func(t *testing.T) {
		decision, err := RuntimeLegacyStartupDecision(TakeoverMarker{}, false, ServiceMultica, "dev", false)
		if err != nil || !decision.Allowed {
			t.Fatalf("missing marker decision = (%#v, %v), want allowed", decision, err)
		}
		if decision.RecordedProfile != "" || decision.RequestedProfile != "dev" || decision.ProfileConflict {
			t.Fatalf("missing marker profile fields = %#v", decision)
		}
	})
}

func TestRuntimeLegacyStartupDecisionMulticaTakeoverOrDisabledBlocksAndReportsConflict(t *testing.T) {
	for _, mode := range []string{RuntimeModeTakeover, RuntimeModeDisabled} {
		t.Run(mode, func(t *testing.T) {
			marker := NewTakeoverMarker("main")
			marker.Services.Multica.Mode = mode

			for _, lockActive := range []bool{false, true} {
				for _, requested := range []string{"", "main"} {
					decision, err := RuntimeLegacyStartupDecision(marker, true, ServiceMultica, requested, lockActive)
					if err != nil {
						t.Fatalf("decision: %v", err)
					}
					if decision.Allowed {
						t.Fatalf("multica %s must block legacy startup (lockActive=%v requested=%q)", mode, lockActive, requested)
					}
					if decision.ProfileConflict {
						t.Fatalf("matching profile %q must not report a conflict", requested)
					}
					if decision.Mode != mode || decision.RecordedProfile != "main" || decision.RequestedProfile != "main" {
						t.Fatalf("decision = %#v", decision)
					}
					if decision.Recovery != "" {
						t.Fatalf("matching profile recovery = %q, want empty", decision.Recovery)
					}
				}

				decision, err := RuntimeLegacyStartupDecision(marker, true, ServiceMultica, "dev", lockActive)
				if err != nil {
					t.Fatalf("conflict decision: %v", err)
				}
				if decision.Allowed {
					t.Fatalf("multica %s must block legacy startup even when switching profile (lockActive=%v)", mode, lockActive)
				}
				if !decision.ProfileConflict {
					t.Fatalf("multica %s with different profile must report conflict", mode)
				}
				if decision.RecordedProfile != "main" || decision.RequestedProfile != "dev" {
					t.Fatalf("conflict profiles = (recorded %q, requested %q), want (main, dev)",
						decision.RecordedProfile, decision.RequestedProfile)
				}
				for _, needle := range []string{"manual recovery", "MULTICA_PROFILE", `"main"`, `"dev"`, "restart the legacy entry", "re-verify in Web", "explicitly switch"} {
					if !strings.Contains(decision.Recovery, needle) {
						t.Fatalf("recovery %q missing %q", decision.Recovery, needle)
					}
				}
				for _, forbidden := range []string{"restore takeover.json", "rewrite takeover.json", "edit takeover.json", "change takeover.json"} {
					if strings.Contains(strings.ToLower(decision.Recovery), forbidden) {
						t.Fatalf("recovery %q must not suggest rewriting the marker (%q)", decision.Recovery, forbidden)
					}
				}
			}
		})
	}
}

func TestRuntimeLegacyStartupDecisionMagpieIsProfileIndependent(t *testing.T) {
	for _, mode := range []string{RuntimeModeInherited, RuntimeModeTakeover, RuntimeModeDisabled} {
		for _, requested := range []string{"", "main", "dev"} {
			t.Run(mode+"/"+requested, func(t *testing.T) {
				marker := NewTakeoverMarker("main")
				marker.Services.Magpie.Mode = mode

				decision, err := RuntimeLegacyStartupDecision(marker, true, ServiceMagpie, requested, false)
				if err != nil {
					t.Fatalf("decision: %v", err)
				}
				wantAllowed := mode == RuntimeModeInherited
				if decision.Allowed != wantAllowed {
					t.Fatalf("allowed = %v, want %v for magpie %s", decision.Allowed, wantAllowed, mode)
				}
				if decision.ProfileConflict {
					t.Fatalf("magpie %s must never report a profile conflict", mode)
				}
				if decision.Recovery != "" {
					t.Fatalf("magpie %s recovery = %q, want empty", mode, decision.Recovery)
				}
				if decision.RecordedProfile != "main" || decision.RequestedProfile != NormalizeRuntimeProfile(requested) {
					t.Fatalf("magpie profiles = %#v", decision)
				}
			})
		}
	}
}

func TestRuntimeLegacyStartupDecisionActiveLockBlocksEveryProfile(t *testing.T) {
	marker := NewTakeoverMarker("main")
	for _, service := range []string{ServiceMultica, ServiceMagpie} {
		for _, requested := range []string{"", "main", "dev", "other"} {
			t.Run(service+"/"+requested, func(t *testing.T) {
				decision, err := RuntimeLegacyStartupDecision(marker, true, service, requested, true)
				if err != nil {
					t.Fatalf("decision: %v", err)
				}
				if decision.Allowed {
					t.Fatalf("%s must be blocked while runtime.lock is active (profile %q)", service, requested)
				}
				if !decision.LockActive {
					t.Fatal("decision must report LockActive")
				}
				if decision.ProfileConflict {
					t.Fatal("active lock with inherited service must not report a profile conflict")
				}
			})
		}
	}

	t.Run("missing marker active lock blocks every profile", func(t *testing.T) {
		for _, service := range []string{ServiceMultica, ServiceMagpie} {
			for _, requested := range []string{"", "main", "dev"} {
				decision, err := RuntimeLegacyStartupDecision(TakeoverMarker{}, false, service, requested, true)
				if err != nil {
					t.Fatalf("decision: %v", err)
				}
				if decision.Allowed {
					t.Fatalf("missing marker %s must be blocked by active lock (profile %q)", service, requested)
				}
				if decision.ProfileConflict {
					t.Fatal("missing marker must not report a profile conflict")
				}
			}
		}
	})
}
