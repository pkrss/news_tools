package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAPIKeyAllowedForPath(t *testing.T) {
	s := Settings{
		CorsAPIKeyEnabled:      false,
		TranslateAPIKeyEnabled: false,
		TTSAPIKeyEnabled:       false,
		OpenBBAPIKeyEnabled:    false,
		RSSHubAPIKeyEnabled:    false,
	}
	cases := []struct {
		path string
		want bool
	}{
		{"/rss", false},
		{"/rss/", false},
		{"/translate", false},
		{"/translate/engines", false},
		{"/tts", false},
		{"/tts/voices", false},
		{"/openbb", false},
		{"/openbb/rss/news/rss", false},
		{"/rsshub", false},
		{"/rsshub/twitter/user/DIYgod", false},
		{"/api/settings", true},
	}
	for _, c := range cases {
		if got := s.apiKeyAllowedForPath(c.path); got != c.want {
			t.Errorf("apiKeyAllowedForPath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
	all := Settings{
		CorsAPIKeyEnabled:      true,
		TranslateAPIKeyEnabled: true,
		TTSAPIKeyEnabled:       true,
		OpenBBAPIKeyEnabled:    true,
		RSSHubAPIKeyEnabled:    true,
	}
	for _, path := range []string{"/rss", "/translate", "/tts", "/openbb", "/rsshub/twitter/user/DIYgod"} {
		if !all.apiKeyAllowedForPath(path) {
			t.Errorf("apiKeyAllowedForPath(%q) = false, want true", path)
		}
	}
}

func TestWithAPIKeyPerService(t *testing.T) {
	appSettings.mu.Lock()
	old := appSettings.s
	appSettings.mu.Unlock()
	t.Cleanup(func() {
		appSettings.mu.Lock()
		appSettings.s = old
		appSettings.mu.Unlock()
	})

	base := Settings{
		APIKey:                 "secret",
		CorsEnabled:            true,
		TranslateEnabled:       true,
		TTSEnabled:             true,
		OpenBBEnabled:          true,
		RSSHubEnabled:          true,
		CorsAPIKeyEnabled:      true,
		TranslateAPIKeyEnabled: true,
		TTSAPIKeyEnabled:       true,
		OpenBBAPIKeyEnabled:    true,
		RSSHubAPIKeyEnabled:    true,
	}
	set := func(s Settings) {
		appSettings.mu.Lock()
		appSettings.s = normalizeSettings(s)
		appSettings.mu.Unlock()
	}
	h := withAPIKey(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	call := func(target string) int {
		rr := httptest.NewRecorder()
		h(rr, httptest.NewRequest(http.MethodGet, target, nil))
		return rr.Code
	}

	set(base)
	for _, target := range []string{"/rss?url=x", "/tts?text=x", "/translate?q=x", "/openbb/_/rss/news/rss", "/rsshub/_/twitter/user/DIYgod"} {
		if got := call(target); got != http.StatusUnauthorized {
			t.Errorf("missing key %s = %d, want 401", target, got)
		}
	}
	if got := call("/rss?url=x&apiKey=secret"); got != http.StatusNoContent {
		t.Errorf("valid key = %d, want 204", got)
	}
	if got := call("/openbb/secret/rss/news/rss"); got != http.StatusNoContent {
		t.Errorf("bridge path key = %d, want 204", got)
	}

	s := base
	s.CorsAPIKeyEnabled = false
	s.TranslateAPIKeyEnabled = false
	s.TTSAPIKeyEnabled = false
	s.OpenBBAPIKeyEnabled = false
	s.RSSHubAPIKeyEnabled = false
	set(s)
	for _, target := range []string{
		"/rss?url=x",
		"/rss?url=x&apiKey=wrong",
		"/tts?text=x",
		"/translate?q=x",
		"/openbb/_/rss/news/rss",
		"/rsshub/_/twitter/user/DIYgod",
	} {
		if got := call(target); got != http.StatusNoContent {
			t.Errorf("disabled apiKey %s = %d, want 204", target, got)
		}
	}
}

func TestNewsEndpointURLAPIKeyFlag(t *testing.T) {
	appSettings.mu.Lock()
	old := appSettings.s
	appSettings.s = normalizeSettings(Settings{
		APIPrefix:              "rss_api",
		APIKey:                 "secret",
		TTSAPIKeyEnabled:       false,
		TranslateAPIKeyEnabled: true,
	})
	appSettings.mu.Unlock()
	t.Cleanup(func() {
		appSettings.mu.Lock()
		appSettings.s = old
		appSettings.mu.Unlock()
	})

	got := newsEndpointURL("/tts", "text={text}&lang={lang}")
	want := "http://127.0.0.1:18080/rss_api/tts?text={text}&lang={lang}"
	if got != want {
		t.Fatalf("tts URL = %q, want %q", got, want)
	}
	got = newsEndpointURL("/translate", "q={text}&tl={target}")
	want = "http://127.0.0.1:18080/rss_api/translate?apiKey=secret&q={text}&tl={target}"
	if got != want {
		t.Fatalf("translate URL = %q, want %q", got, want)
	}
}

func TestStripBridgeAPIKeyPathPlaceholder(t *testing.T) {
	cases := []struct {
		path, key, want string
	}{
		{"/secret/rss", "secret", "/rss"},
		{"/_/rss", "secret", "/rss"},
		{"/_/rss", "", "/rss"},
		{"/rss", "secret", "/rss"},
		{"/", "secret", "/"},
	}
	for _, c := range cases {
		if got := stripBridgeAPIKeyPath(c.path, c.key); got != c.want {
			t.Errorf("stripBridgeAPIKeyPath(%q, %q) = %q, want %q", c.path, c.key, got, c.want)
		}
	}
}
