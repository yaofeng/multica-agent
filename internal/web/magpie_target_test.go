package web

import (
	"errors"
	"net"
	"strings"
	"testing"
)

func TestParseMagpieTargetNormalizesEquivalentRoots(t *testing.T) {
	inputs := []string{
		"https://magpie.example",
		"https://magpie.example/",
		"https://magpie.example/v1",
		"https://magpie.example/v1/",
		"  HTTPS://Magpie.Example/v1/  ",
	}
	want, _, err := ParseMagpieTarget("https://magpie.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range inputs {
		got, suggestion, err := ParseMagpieTarget(input)
		if err != nil || suggestion != "" {
			t.Errorf("ParseMagpieTarget(%q) err=%v suggestion=%q", input, err, suggestion)
			continue
		}
		if got != want {
			t.Errorf("ParseMagpieTarget(%q) = %+v, want %+v", input, got, want)
		}
		if display := DisplayMagpieTarget(got); display != "https://magpie.example" {
			t.Errorf("DisplayMagpieTarget(%q) = %q", input, display)
		}
		if endpoint := MagpieEndpointURL(got, magpieMeEndpoint); endpoint != "https://magpie.example/v1/magpie/me" {
			t.Errorf("endpoint(%q) = %q", input, endpoint)
		}
	}
}

func TestParseMagpieTargetKeepsProxyPrefixAndPort(t *testing.T) {
	target, _, err := ParseMagpieTarget("https://magpie.example:8443/proxy/gw/v1/")
	if err != nil {
		t.Fatal(err)
	}
	if target.PathPrefix != "/proxy/gw" || target.Port != 8443 {
		t.Fatalf("target = %+v", target)
	}
	if display := DisplayMagpieTarget(target); display != "https://magpie.example:8443/proxy/gw" {
		t.Fatalf("display = %q", display)
	}
	if endpoint := MagpieEndpointURL(target, magpieMeEndpoint); endpoint != "https://magpie.example:8443/proxy/gw/v1/magpie/me" {
		t.Fatalf("endpoint = %q", endpoint)
	}
	models := MagpieEndpointURL(target, magpieModelsEndpoint)
	if models != "https://magpie.example:8443/proxy/gw/v1/models" {
		t.Fatalf("models endpoint = %q", models)
	}
}

func TestParseMagpieTargetIPv6AndRejections(t *testing.T) {
	target, _, err := ParseMagpieTarget("https://[2001:db8::1]:9443/v1")
	if err != nil {
		t.Fatal(err)
	}
	if DisplayMagpieTarget(target) != "https://[2001:db8::1]:9443" {
		t.Fatalf("display = %q", DisplayMagpieTarget(target))
	}
	if got := MagpieEndpointURL(target, magpieMeEndpoint); got != "https://[2001:db8::1]:9443/v1/magpie/me" {
		t.Fatalf("endpoint = %q", got)
	}
	bad := []string{
		"", "http://magpie.example", "ftp://magpie.example", "magpie.example",
		"https://user:pass@magpie.example", "https://magpie.example/?x=1",
		"https://magpie.example/#frag", "https://magpie.example/a//b",
		"https://magpie.example/a/../b", "https://magpie.example/a/./b",
		"https://magpie.example/%2e%2e/x", "https://magpie.example/\\x",
		"https://magpie.example:0", "https://magpie.example:65536",
		"https://magpie.example:abc", "https://:443",
	}
	for _, input := range bad {
		if _, _, err := ParseMagpieTarget(input); err == nil {
			t.Errorf("ParseMagpieTarget(%q) succeeded, want error", input)
		}
	}
}

func TestParseMagpieTargetMeLinkSuggestsRoot(t *testing.T) {
	cases := []struct {
		input      string
		suggestion string
	}{
		{"https://magpie.example/me", "https://magpie.example"},
		{"https://magpie.example/v1/magpie/me", "https://magpie.example"},
		{"https://magpie.example/proxy/v1/magpie/me/", "https://magpie.example/proxy"},
		{"https://magpie.example:8443/me", "https://magpie.example:8443"},
	}
	for _, tc := range cases {
		_, suggestion, err := ParseMagpieTarget(tc.input)
		if err == nil {
			t.Errorf("ParseMagpieTarget(%q) succeeded, want /me rejection", tc.input)
			continue
		}
		if !strings.Contains(err.Error(), "请改填服务根地址") {
			t.Errorf("error(%q) = %q", tc.input, err.Error())
		}
		if suggestion != tc.suggestion {
			t.Errorf("suggestion(%q) = %q, want %q", tc.input, suggestion, tc.suggestion)
		}
	}
}

func TestMagpieTargetAllowlistRequiresExactNormalizedMatch(t *testing.T) {
	target, _, err := ParseMagpieTarget("https://magpie.example:8443/proxy/v1")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{
		"https://magpie.example:8443/proxy",
		"https://magpie.example:8443/proxy/v1/",
	} {
		if !magpieTargetAllowlisted(target, []string{entry}) {
			t.Errorf("entry %q did not match", entry)
		}
	}
	for _, entry := range []string{
		"https://magpie.example:8443",
		"https://magpie.example:8443/proxy/other",
		"http://magpie.example:8443/proxy",
		"https://other.example:8443/proxy",
	} {
		if magpieTargetAllowlisted(target, []string{entry}) {
			t.Errorf("entry %q unexpectedly matched", entry)
		}
	}
}

func TestMagpieTargetPolicyInheritedAllowsDeployerEnvWithoutAllowlist(t *testing.T) {
	cfg := Config{AllowedTargets: []string{"https://approved.example"}}
	target, _, _ := ParseMagpieTarget("https://deployer.example/prefix")
	if failure := magpieTargetPermitted(cfg, ConnectionModeInherited, target); failure != nil {
		t.Fatalf("inherited target rejected: %+v", failure)
	}
	if failure := magpieTargetPermitted(cfg, ConnectionModeTakeover, target); failure == nil || failure.Class != FailureTargetNotApproved {
		t.Fatalf("takeover unapproved failure = %+v", failure)
	}
	approved, _, _ := ParseMagpieTarget("https://approved.example")
	if failure := magpieTargetPermitted(cfg, ConnectionModeTakeover, approved); failure != nil {
		t.Fatalf("approved takeover rejected: %+v", failure)
	}
	if failure := magpieTargetPermitted(cfg, ConnectionModeDisabled, approved); failure == nil {
		t.Fatal("disabled mode permitted target")
	}
}

func TestResolveMagpieTargetRejectsForbiddenAddressesAndPinsValidatedIPs(t *testing.T) {
	target, _, _ := ParseMagpieTarget("https://magpie.example:8443")
	cfg := Config{
		AllowedTargets: []string{"https://magpie.example:8443"},
		ResolveHostIP: func(host string) ([]string, error) {
			if host != "magpie.example" {
				t.Fatalf("resolver host = %q", host)
			}
			return []string{"203.0.113.10", "203.0.113.10", "203.0.113.11"}, nil
		},
	}
	addrs, failure := resolveMagpieTargetForMode(cfg, ConnectionModeTakeover, target)
	if failure != nil {
		t.Fatalf("resolve failure = %+v", failure)
	}
	if len(addrs) != 2 || addrs[0] != "203.0.113.10" || addrs[1] != "203.0.113.11" {
		t.Fatalf("resolved addrs = %v", addrs)
	}
	for _, forbidden := range []string{"127.0.0.1", "::1", "169.254.169.254", "0.0.0.0", "224.0.0.1", "255.255.255.255", "fe80::1"} {
		cfg.ResolveHostIP = func(string) ([]string, error) { return []string{forbidden}, nil }
		if _, failure := resolveMagpieTargetForMode(cfg, ConnectionModeTakeover, target); failure == nil {
			t.Errorf("resolver address %q was not rejected", forbidden)
		}
	}
	cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"10.1.2.3"}, nil }
	if _, failure := resolveMagpieTargetForMode(cfg, ConnectionModeTakeover, target); failure != nil {
		t.Fatalf("private allowlisted address rejected: %+v", failure)
	}
	cfg.ResolveHostIP = func(string) ([]string, error) { return nil, errors.New("dns") }
	if _, failure := resolveMagpieTargetForMode(cfg, ConnectionModeTakeover, target); failure == nil || failure.Class != FailureNetwork {
		t.Fatalf("resolve error failure = %+v", failure)
	}
	loopbackTarget, _, _ := ParseMagpieTarget("https://127.0.0.1:8443")
	cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"203.0.113.10"}, nil }
	if _, failure := resolveMagpieTargetForMode(cfg, ConnectionModeTakeover, loopbackTarget); failure == nil || failure.Class != FailureTargetNotApproved {
		t.Fatalf("literal loopback failure = %+v", failure)
	}
}

func TestIsForbiddenMagpieIP(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "::1", "169.254.169.254", "fe80::1", "0.0.0.0", "::", "224.0.0.1"} {
		if !isForbiddenMagpieIP(net.ParseIP(raw)) {
			t.Errorf("%s should be forbidden", raw)
		}
	}
	for _, raw := range []string{"203.0.113.10", "10.0.0.1", "172.16.0.1", "2001:db8::1"} {
		if isForbiddenMagpieIP(net.ParseIP(raw)) {
			t.Errorf("%s should be allowed", raw)
		}
	}
	if !isForbiddenMagpieIP(nil) {
		t.Fatal("nil IP should be forbidden")
	}
}
