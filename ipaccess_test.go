package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCanonicalIPEntry(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"192.168.1.10", "192.168.1.10", true},
		{"  ::ffff:192.0.2.1 ", "192.0.2.1", true},
		{"[2001:db8::1]", "2001:db8::1", true},
		{"192.168.1.50/24", "192.168.1.0/24", true},
		{"[2001:db8::1]/32", "2001:db8::/32", true},
		{"::ffff:192.168.1.0/120", "192.168.1.0/24", true},
		{"not-an-ip", "", false},
		{"10.0.0.0/33", "", false},
		{"# comment", "", false},
	}
	for _, c := range cases {
		got, ok := canonicalIPEntry(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("canonicalIPEntry(%q) = %q %v, want %q %v", c.in, got, ok, c.want, c.ok)
		}
	}
	list := normalizeIPList([]string{"# skip", "10.1.1.1", "10.1.1.1", "2001:DB8::1", "nope"})
	if len(list) != 2 || list[0] != "10.1.1.1" || list[1] != "2001:db8::1" {
		t.Fatalf("normalizeIPList = %#v", list)
	}
	bad := invalidIPEntries([]string{"10.0.0.1", "nope", "# x"}, []string{"::gg"})
	if len(bad) != 2 || bad[0] != "nope" || bad[1] != "::gg" {
		t.Fatalf("invalidIPEntries = %#v", bad)
	}
}

func TestIPAllowed(t *testing.T) {
	v4 := net.ParseIP("192.168.1.10").To4()
	mapped := net.ParseIP("::ffff:192.168.1.10")
	v6 := net.ParseIP("2001:db8::5")
	other := net.ParseIP("10.0.0.1").To4()

	off := Settings{}
	if !off.ipAllowed(v4) || !off.ipAllowed(nil) {
		t.Fatal("off should allow")
	}

	black := normalizeSettings(Settings{
		IPBlacklistEnabled: true,
		IPBlacklist:        []string{"192.168.1.0/24", "2001:db8::/32"},
	})
	if black.ipAllowed(v4) || black.ipAllowed(mapped) || black.ipAllowed(v6) {
		t.Fatal("blacklist should block listed")
	}
	if !black.ipAllowed(other) {
		t.Fatal("blacklist should allow others")
	}
	if black.ipAllowed(nil) {
		t.Fatal("blacklist should reject unparsed ip")
	}

	white := normalizeSettings(Settings{
		IPBlacklistEnabled: true,
		IPWhitelistEnabled: true,
		IPWhitelist:        []string{"127.0.0.1", "::1"},
		IPBlacklist:        []string{"10.0.0.0/8"},
	})
	if white.IPBlacklistEnabled || !white.IPWhitelistEnabled {
		t.Fatal("whitelist should win when both are set")
	}
	if !white.ipAllowed(net.ParseIP("127.0.0.1")) || !white.ipAllowed(net.ParseIP("::1")) {
		t.Fatal("whitelist should allow listed")
	}
	if white.ipAllowed(other) || white.ipAllowed(nil) {
		t.Fatal("whitelist should block others")
	}

	localOnly := normalizeSettings(Settings{
		IPWhitelistEnabled: true,
		IPWhitelist:        []string{"10.0.0.0/8"},
	})
	for _, raw := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1"} {
		if !localOnly.ipAllowed(net.ParseIP(raw)) {
			t.Fatalf("whitelist should always allow %s", raw)
		}
	}
	if localOnly.ipAllowed(net.ParseIP("127.0.0.2")) || localOnly.ipAllowed(net.ParseIP("192.168.1.1")) {
		t.Fatal("whitelist should still block non-local clients")
	}

	blockLocal := normalizeSettings(Settings{
		IPBlacklistEnabled: true,
		IPBlacklist:        []string{"127.0.0.1", "::1", "10.0.0.0/8"},
	})
	if !blockLocal.ipAllowed(net.ParseIP("127.0.0.1")) || !blockLocal.ipAllowed(net.ParseIP("::1")) {
		t.Fatal("blacklist should always allow localhost")
	}
	if blockLocal.ipAllowed(other) {
		t.Fatal("blacklist should still block listed clients")
	}
}

func TestIPAccessMiddleware(t *testing.T) {
	appSettings.mu.Lock()
	old := appSettings.s
	appSettings.s = normalizeSettings(Settings{
		IPWhitelistEnabled: true,
		IPWhitelist:        []string{"10.1.2.0/24"},
	})
	appSettings.mu.Unlock()
	t.Cleanup(func() {
		appSettings.mu.Lock()
		appSettings.s = old
		appSettings.mu.Unlock()
	})

	h := withIPAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	deny := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	deny.RemoteAddr = "203.0.113.8:443"
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, deny)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("deny status %d", rr.Code)
	}

	allow := httptest.NewRequest(http.MethodGet, "/", nil)
	allow.RemoteAddr = "10.1.2.9:5000"
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, allow)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("allow status %d", rr.Code)
	}

	local := httptest.NewRequest(http.MethodGet, "/", nil)
	local.RemoteAddr = "127.0.0.1:9"
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, local)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("localhost allow status %d", rr.Code)
	}

	v6 := httptest.NewRequest(http.MethodGet, "/rss", nil)
	v6.RemoteAddr = "[::1]:9"
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, v6)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("v6 allow status %d", rr.Code)
	}
}
