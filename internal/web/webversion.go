package web

import (
	"fmt"
	"strconv"
	"strings"
)

// BuildVersion is the runtime-manager release version injected at build time
// through Go linker flags (-X github.com/yaofeng/multica-agent/internal/web.BuildVersion=...).
// Local builds without an explicit version keep the unknown "dev" marker,
// which is displayed as-is and disables in-place upgrades.
var BuildVersion = "dev"

const (
	// DefaultReleaseAPIURL is the GitHub "latest release" endpoint used for the
	// hourly update check. Only anonymous read-only requests are made; the
	// release payload is validated before a version is accepted.
	DefaultReleaseAPIURL = "https://api.github.com/repos/yaofeng/multica-agent/releases/latest"
	// DefaultReleaseDownloadBaseURL is the base URL used by the standalone
	// upgrade flow. Assets are always constructed server-side from the verified
	// target version; clients can never supply URLs or commands.
	DefaultReleaseDownloadBaseURL = "https://github.com/yaofeng/multica-agent/releases/download"
	DefaultReleaseRepositoryHost  = "github.com"
)

type semver struct {
	Major int
	Minor int
	Patch int
}

func parseVersionParts(raw string) (semver, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var parsed semver
	values := []*int{&parsed.Major, &parsed.Minor, &parsed.Patch}
	for index, part := range parts {
		if part == "" {
			return semver{}, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return semver{}, false
			}
		}
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return semver{}, false
		}
		*values[index] = value
	}
	return parsed, true
}

// normalizeCurrentVersion accepts the injected build version ("1.0.8" or
// "v1.0.8") and returns the canonical "X.Y.Z" form. Anything else (including
// "dev", dirty suffixes or pre-release tags) returns "", which means the
// running version is unknown and upgrades stay disabled.
func normalizeCurrentVersion(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "v")
	if _, ok := parseVersionParts(trimmed); !ok {
		return ""
	}
	return trimmed
}

// parseReleaseTag accepts only the stable release tag form vX.Y.Z. Draft and
// pre-release payloads are rejected by the caller before this runs.
func parseReleaseTag(tag string) (string, bool) {
	trimmed := strings.TrimSpace(tag)
	if !strings.HasPrefix(trimmed, "v") {
		return "", false
	}
	version := strings.TrimPrefix(trimmed, "v")
	if strings.HasPrefix(version, "v") {
		return "", false
	}
	if _, ok := parseVersionParts(version); !ok {
		return "", false
	}
	return version, true
}

func compareVersions(a, b string) (int, bool) {
	left, ok := parseVersionParts(strings.TrimPrefix(strings.TrimSpace(a), "v"))
	if !ok {
		return 0, false
	}
	right, ok := parseVersionParts(strings.TrimPrefix(strings.TrimSpace(b), "v"))
	if !ok {
		return 0, false
	}
	if left.Major != right.Major {
		if left.Major < right.Major {
			return -1, true
		}
		return 1, true
	}
	if left.Minor != right.Minor {
		if left.Minor < right.Minor {
			return -1, true
		}
		return 1, true
	}
	if left.Patch < right.Patch {
		return -1, true
	}
	if left.Patch > right.Patch {
		return 1, true
	}
	return 0, true
}

// CurrentVersion returns the canonical version of the running binary, or an
// empty string when the build version is unknown.
func CurrentVersion() string {
	return normalizeCurrentVersion(BuildVersion)
}

func currentVersionFor(cfg Config) string {
	if strings.TrimSpace(cfg.Version) != "" {
		return normalizeCurrentVersion(cfg.Version)
	}
	return CurrentVersion()
}

// VersionLabel renders the sidebar label: "v1.0.8" for known versions and
// "dev" for unknown local builds.
func VersionLabel(version string) string {
	if version == "" {
		return "dev"
	}
	return fmt.Sprintf("v%s", version)
}

func versionDisplay(version string) string {
	return "Web " + VersionLabel(version)
}
