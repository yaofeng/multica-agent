package web

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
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

func TestParseMagpieTargetEdgeCases(t *testing.T) {
	base, _, err := ParseMagpieTarget("https://magpie.example")
	if err != nil {
		t.Fatal(err)
	}
	explicit, _, err := ParseMagpieTarget("https://magpie.example:443")
	if err != nil {
		t.Fatalf("explicit :443 rejected: %v", err)
	}
	if explicit != base || DisplayMagpieTarget(explicit) != "https://magpie.example" {
		t.Fatalf("explicit :443 = %+v display=%q, want %+v", explicit, DisplayMagpieTarget(explicit), base)
	}
	for _, raw := range []string{
		"https://magpie.example.",
		"https://m\u00e4gpie.example",
		"https://mag_pie.example",
	} {
		if target, _, err := ParseMagpieTarget(raw); err == nil {
			t.Errorf("ParseMagpieTarget(%q) = %+v, want error", raw, target)
		}
	}
	// An IPv4-mapped IPv6 literal canonicalizes to its IPv4 address and is
	// then rejected by the shared loopback policy.
	mapped, _, err := ParseMagpieTarget("https://[::ffff:127.0.0.1]")
	if err != nil {
		t.Fatalf("IPv4-mapped parser rejected: %v", err)
	}
	if mapped.Host != "127.0.0.1" {
		t.Fatalf("mapped host = %q, want 127.0.0.1", mapped.Host)
	}
	_, policyErr := validateMagpieSaveTarget(Config{}, "https://[::ffff:127.0.0.1]")
	if policyErr == nil || policyErr.Error() != "回环或未指定地址（127.0.0.1、::1、0.0.0.0、::、localhost）无法由 Web 登录出口代理约束，已拒绝；请部署者改用可经代理访问的地址。" {
		t.Fatalf("mapped loopback policy error = %v", policyErr)
	}
}

func TestMagpieTargetPolicyUsesSharedMulticaRules(t *testing.T) {
	publicCfg := Config{
		ResolveHostIP: func(string) ([]string, error) { return []string{"93.184.216.34"}, nil },
	}
	if _, err := validateMagpieSaveTarget(publicCfg, "https://public.example"); err != nil {
		t.Fatalf("public takeover target rejected: %v", err)
	}
	publicTarget, _, _ := ParseMagpieTarget("https://public.example")
	if err := validateCredentialTargetForMode(publicCfg, ConnectionModeInherited, publicTarget); err != nil {
		t.Fatalf("public inherited target rejected: %v", err)
	}

	privateCfg := Config{
		ResolveHostIP: func(string) ([]string, error) { return []string{"10.1.2.3"}, nil },
	}
	_, err := validateMagpieSaveTarget(privateCfg, "https://private.example")
	wantErr := "目标不受信任：默认只允许公网 HTTPS 地址；如确需此目标，请部署者在核准名单中逐字列出。"
	if err == nil || err.Error() != wantErr {
		t.Fatalf("private takeover error = %v, want %q", err, wantErr)
	}
	if _, multicaErr := ValidateMulticaTarget(privateCfg, "https://private.example"); multicaErr == nil || multicaErr.Error() != err.Error() {
		t.Fatalf("shared Multica wording = %v, want %q", multicaErr, err)
	}
	allowedCfg := privateCfg
	allowedCfg.AllowedTargets = []string{"https://PRIVATE.example:443/"}
	if _, err := validateMagpieSaveTarget(allowedCfg, "https://private.example"); err != nil {
		t.Fatalf("canonically allowlisted private target rejected: %v", err)
	}
	privateTarget, _, _ := ParseMagpieTarget("https://private.example")
	if err := validateCredentialTargetForMode(privateCfg, ConnectionModeInherited, privateTarget); err != nil {
		t.Fatalf("inherited deployer target should not need allowlist: %v", err)
	}

	loopbackCfg := Config{AllowedTargets: []string{"https://127.0.0.1:8443", "https://[::ffff:127.0.0.1]:8443", "https://localhost:8443", "https://0.0.0.0:8443", "https://[::]:8443"}}
	loopbackWant := "回环或未指定地址（127.0.0.1、::1、0.0.0.0、::、localhost）无法由 Web 登录出口代理约束，已拒绝；请部署者改用可经代理访问的地址。"
	for _, raw := range []string{"https://127.0.0.1:8443", "https://[::ffff:127.0.0.1]:8443", "https://localhost:8443", "https://0.0.0.0:8443", "https://[::]:8443"} {
		_, err := validateMagpieSaveTarget(loopbackCfg, raw)
		if err == nil || err.Error() != loopbackWant {
			t.Errorf("loopback save %q error = %v, want %q", raw, err, loopbackWant)
		}
		if _, multicaErr := ValidateMulticaTarget(loopbackCfg, raw); multicaErr == nil || multicaErr.Error() != loopbackWant {
			t.Errorf("shared Multica loopback %q error = %v, want %q", raw, multicaErr, loopbackWant)
		}
		target, _, parseErr := ParseMagpieTarget(raw)
		if parseErr != nil {
			t.Fatalf("parse loopback %q: %v", raw, parseErr)
		}
		if err := validateCredentialTargetForMode(loopbackCfg, ConnectionModeInherited, target); err == nil || err.Error() != loopbackWant {
			t.Errorf("inherited loopback %q error = %v, want %q", raw, err, loopbackWant)
		}
	}
}

func TestTargetAddressCategoriesSharedByModes(t *testing.T) {
	cases := []struct {
		name      string
		host      string
		nonPublic bool
		loopback  bool
	}{
		{"private IPv4", "10.1.2.3", true, false},
		{"private IPv6", "fc00::1", true, false},
		{"private IPv4-mapped IPv6", "::ffff:10.1.2.3", true, false},
		{"loopback IPv4", "127.0.0.1", true, true},
		{"loopback IPv6", "::1", true, true},
		{"loopback IPv4-mapped IPv6", "::ffff:127.0.0.1", true, true},
		{"unspecified IPv4", "0.0.0.0", true, true},
		{"unspecified IPv6", "::", true, true},
		{"unspecified IPv4-mapped IPv6", "::ffff:0.0.0.0", true, true},
		{"link-local IPv4", "169.254.1.1", true, false},
		{"link-local IPv6", "fe80::1", true, false},
		{"link-local IPv4-mapped IPv6", "::ffff:169.254.1.1", true, false},
		{"multicast IPv4", "224.0.0.1", true, false},
		{"multicast IPv6", "ff02::1", true, false},
		{"multicast IPv4-mapped IPv6", "::ffff:224.0.0.1", true, false},
		{"broadcast", "255.255.255.255", true, false},
		{"broadcast IPv4-mapped IPv6", "::ffff:255.255.255.255", true, false},
		{"public IPv4", "93.184.216.34", false, false},
		{"public IPv6", "2606:2800:220:1:248:1893:25c8:1946", false, false},
		{"public IPv4-mapped IPv6", "::ffff:93.184.216.34", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.host)
			if ip == nil {
				t.Fatalf("ParseIP(%q) failed", tc.host)
			}
			if got := isNonPublicIP(ip); got != tc.nonPublic {
				t.Errorf("isNonPublicIP(%s) = %v, want %v", tc.host, got, tc.nonPublic)
			}
			if got := isLoopbackIP(ip); got != tc.loopback {
				t.Errorf("isLoopbackIP(%s) = %v, want %v", tc.host, got, tc.loopback)
			}
			if got := isLoopbackTargetHost(tc.host); got != tc.loopback {
				t.Errorf("isLoopbackTargetHost(%s) = %v, want %v", tc.host, got, tc.loopback)
			}
			if got := isPrivateOrLocalHost(tc.host, nil); got != tc.nonPublic {
				t.Errorf("isPrivateOrLocalHost(%s) = %v, want %v", tc.host, got, tc.nonPublic)
			}
			resolver := func(string) ([]string, error) { return []string{tc.host}, nil }
			if got := isPrivateOrLocalHost("resolved.example", resolver); got != tc.nonPublic {
				t.Errorf("isPrivateOrLocalHost(resolved.example -> %s) = %v, want %v", tc.host, got, tc.nonPublic)
			}
			raw := "https://" + net.JoinHostPort(tc.host, "8443")
			target, _, err := ParseMagpieTarget(raw)
			if err != nil {
				t.Fatalf("ParseMagpieTarget(%q): %v", raw, err)
			}
			cfg := Config{
				ResolveHostIP: func(string) ([]string, error) { return []string{tc.host}, nil },
			}
			for _, mode := range []string{ConnectionModeTakeover, ConnectionModeInherited} {
				wantReject := tc.loopback || (mode == ConnectionModeTakeover && tc.nonPublic)
				policyErr := validateCredentialTargetForMode(cfg, mode, target)
				if (policyErr != nil) != wantReject {
					t.Errorf("validate %s %s error=%v wantReject=%v", mode, raw, policyErr, wantReject)
				}
				_, class, resolveErr := resolveMulticaTargetForMode(cfg, mode, target)
				if (resolveErr != nil) != wantReject {
					t.Errorf("resolve %s %s error=%v wantReject=%v", mode, raw, resolveErr, wantReject)
				}
				if wantReject && class != FailureTargetNotApproved {
					t.Errorf("resolve %s %s class=%q, want %q", mode, raw, class, FailureTargetNotApproved)
				}
			}
		})
	}
}

func TestDomainResolvingToUnspecifiedRejectedInBothModes(t *testing.T) {
	for _, ip := range []string{"0.0.0.0", "::"} {
		ip := ip
		t.Run(ip, func(t *testing.T) {
			target, _, err := ParseMagpieTarget("https://resolved.example")
			if err != nil {
				t.Fatal(err)
			}
			cfg := Config{ResolveHostIP: func(string) ([]string, error) { return []string{ip}, nil }}
			for _, mode := range []string{ConnectionModeTakeover, ConnectionModeInherited} {
				if addrs, class, resolveErr := resolveMulticaTargetForMode(cfg, mode, target); resolveErr == nil || class != FailureTargetNotApproved || addrs != nil {
					t.Fatalf("resolve %s domain -> %s = addrs %v class %q err %v, want %s", mode, ip, addrs, class, resolveErr, FailureTargetNotApproved)
				}
				if failure := checkTargetBeforeLogin(cfg, mode, target); failure == nil || failure.Class != FailureTargetNotApproved {
					t.Fatalf("check before login %s domain -> %s = %+v, want %s", mode, ip, failure, FailureTargetNotApproved)
				}
			}
		})
	}
}

func TestFetchMagpieJSONUsesSharedTargetApprovalFailures(t *testing.T) {
	var dialed int32
	baseCfg := func() Config {
		return Config{
			ResolveHostIP: func(string) ([]string, error) { return []string{"10.0.0.8"}, nil },
			DialProxy: func(ctx context.Context, network, addr string) (net.Conn, error) {
				atomic.AddInt32(&dialed, 1)
				return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
			},
		}
	}
	target := fetchTestTarget(t, "https://private.example")
	_, failure := fetchMagpieJSON(baseCfg(), ConnectionModeTakeover, target, "synthetic-key", magpieMeEndpoint)
	want := failureForClass(FailureTargetNotApproved)
	if failure == nil || *failure != want {
		t.Fatalf("unapproved takeover failure = %+v, want %+v", failure, want)
	}
	if atomic.LoadInt32(&dialed) != 0 {
		t.Fatal("unapproved target reached dialer")
	}

	inherited := baseCfg()
	_, failure = fetchMagpieJSON(inherited, ConnectionModeInherited, target, "synthetic-key", magpieMeEndpoint)
	if failure == nil || failure.Class == FailureTargetNotApproved {
		t.Fatalf("inherited private target failure = %+v", failure)
	}
	if atomic.LoadInt32(&dialed) == 0 {
		t.Fatal("inherited pre-approved target never reached dialer")
	}

	forbidden := 0
	loopbackCfg := baseCfg()
	loopbackCfg.ResolveHostIP = func(string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	loopbackCfg.AllowedTargets = []string{"https://loop.example"}
	loopbackCfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
		forbidden++
		return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
	}
	_, failure = fetchMagpieJSON(loopbackCfg, ConnectionModeTakeover, fetchTestTarget(t, "https://loop.example"), "synthetic-key", magpieMeEndpoint)
	if failure == nil || *failure != want {
		t.Fatalf("loopback resolution failure = %+v, want %+v", failure, want)
	}
	if forbidden != 0 {
		t.Fatal("loopback resolution reached dialer")
	}

	disabled := baseCfg()
	_, failure = fetchMagpieJSON(disabled, ConnectionModeDisabled, target, "synthetic-key", magpieMeEndpoint)
	if failure == nil || failure.Class != "已停用" {
		t.Fatalf("disabled mode failure = %+v", failure)
	}
}
