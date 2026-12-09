package main

import (
	"net/url"
	"strconv"
	"strings"
	"sync"
)

type Settings struct {
	HumanInteract      bool   `json:"humanInteract"`
	RateLimitEnabled   bool   `json:"rateLimitEnabled"`
	RateLimitPerMinute int    `json:"rateLimitPerMinute"`
	ProxyEnabled       bool   `json:"proxyEnabled"`
	ProxyURL           string `json:"proxyURL"`
}

func defaultSettings() Settings {
	return Settings{
		HumanInteract:      true,
		RateLimitEnabled:   false,
		RateLimitPerMinute: 60,
		ProxyEnabled:       false,
		ProxyURL:           "",
	}
}

func normalizeSettings(s Settings) Settings {
	out := s
	if out.RateLimitPerMinute <= 0 {
		out.RateLimitPerMinute = 60
	}
	if out.RateLimitPerMinute > 100000 {
		out.RateLimitPerMinute = 100000
	}
	out.ProxyURL = strings.TrimSpace(out.ProxyURL)
	if out.ProxyEnabled && out.ProxyURL != "" {
		if u, err := url.Parse(out.ProxyURL); err != nil || u.Scheme == "" || u.Host == "" {
			out.ProxyEnabled = false
		}
	}
	return out
}

type settingsStore struct {
	mu sync.RWMutex
	s  Settings
}

func newSettingsStore() *settingsStore {
	return &settingsStore{s: defaultSettings()}
}

func (st *settingsStore) get() Settings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.s
}

func (st *settingsStore) set(s Settings) Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.s = normalizeSettings(s)
	return st.s
}

func (s Settings) summary() string {
	parts := []string{
		"humanInteract=" + strconv.FormatBool(s.HumanInteract),
		"rateLimit=" + strconv.FormatBool(s.RateLimitEnabled),
	}
	if s.RateLimitEnabled {
		parts = append(parts, "rpm="+strconv.Itoa(s.RateLimitPerMinute))
	}
	parts = append(parts, "proxy="+strconv.FormatBool(s.ProxyEnabled))
	if s.ProxyEnabled && s.ProxyURL != "" {
		parts = append(parts, "proxyURL="+s.ProxyURL)
	}
	return strings.Join(parts, " ")
}

// proxyURLParsed returns the configured proxy URL when enabled.
func (s Settings) proxyURLParsed() *url.URL {
	if !s.ProxyEnabled || s.ProxyURL == "" {
		return nil
	}
	u, err := url.Parse(s.ProxyURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil
	}
	return u
}

// proxyEnvVars returns HTTP(S)_PROXY env vars when a proxy is enabled.
func (s Settings) proxyEnvVars() []string {
	u := s.proxyURLParsed()
	if u == nil {
		return nil
	}
	v := u.String()
	return []string{
		"HTTP_PROXY=" + v,
		"HTTPS_PROXY=" + v,
		"ALL_PROXY=" + v,
		"http_proxy=" + v,
		"https_proxy=" + v,
		"all_proxy=" + v,
	}
}

type challengeState struct {
	mu     sync.RWMutex
	active bool
	url    string
	err    string
}

func (c *challengeState) snapshot() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return map[string]any{
		"active": c.active,
		"url":    c.url,
		"error":  c.err,
	}
}

func (c *challengeState) begin(u string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = true
	c.url = u
	c.err = ""
}

func (c *challengeState) end(errMsg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = false
	c.err = errMsg
}
