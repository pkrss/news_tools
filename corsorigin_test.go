package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeCorsDomainList(t *testing.T) {
	list := normalizeCorsDomainList([]string{
		"pkrss.com",
		"*.pkrss.com",
		"https://News.PKRSS.com:8443/path",
		"# comment",
		"",
		"*",
		"bad domain.com",
	})
	if len(list) != 2 || list[0] != "pkrss.com" || list[1] != "news.pkrss.com" {
		t.Fatalf("normalizeCorsDomainList = %#v", list)
	}
}

func TestCorsOriginAllowed(t *testing.T) {
	off := normalizeSettings(Settings{})
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/rss", nil)
	req.Host = "127.0.0.1:18080"
	req.Header.Set("Origin", "https://evil.example")
	if !corsOriginAllowed(req, off) {
		t.Fatal("off should allow every origin")
	}

	s := normalizeSettings(Settings{
		CorsAllowedDomainsEnabled: true,
		CorsAllowedDomains:        []string{"pkrss.com"},
	})
	cases := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"no origin", "", "", true},
		{"same origin", "http://127.0.0.1:18080", "", true},
		{"domain", "https://pkrss.com", "", true},
		{"subdomain", "http://news.pkrss.com", "", true},
		{"deep subdomain", "https://a.b.pkrss.com", "", true},
		{"suffix trick", "https://notpkrss.com", "", false},
		{"other domain", "https://evil.example", "", false},
		{"null origin", "null", "", false},
		{"ftp scheme", "ftp://pkrss.com", "", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/rss", nil)
		r.Host = "127.0.0.1:18080"
		if c.host != "" {
			r.Host = c.host
		}
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := corsOriginAllowed(r, s); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestWithCORSOriginAllowlist(t *testing.T) {
	appSettings.mu.Lock()
	old := appSettings.s
	appSettings.s = normalizeSettings(Settings{
		CorsAllowedDomainsEnabled: true,
		CorsAllowedDomains:        []string{"pkrss.com"},
	})
	appSettings.mu.Unlock()
	t.Cleanup(func() {
		appSettings.mu.Lock()
		appSettings.s = old
		appSettings.mu.Unlock()
	})

	h := withCORS(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	allowed := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/rss", nil)
	allowed.Header.Set("Origin", "https://news.pkrss.com")
	rr := httptest.NewRecorder()
	h(rr, allowed)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("allowed status %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "https://news.pkrss.com" {
		t.Fatalf("allowed ACAO %q", got)
	}

	denied := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:18080/rss", nil)
	denied.Header.Set("Origin", "https://evil.example")
	rr = httptest.NewRecorder()
	h(rr, denied)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("denied status %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("denied ACAO %q", got)
	}

	// Missing Origin (curl, direct navigation) stays allowed.
	noOrigin := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/rss", nil)
	rr = httptest.NewRecorder()
	h(rr, noOrigin)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("no-origin status %d", rr.Code)
	}
}
