package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

type Settings struct {
	APIPrefix             string   `json:"apiPrefix"`
	APIKey                string   `json:"apiKey"`
	AdminUser             string   `json:"adminUser"`
	AdminPassword         string   `json:"adminPassword"`
	HumanInteract         bool     `json:"humanInteract"`
	CorsBlacklistEnabled  bool     `json:"corsBlacklistEnabled"`
	CorsWhitelistEnabled  bool     `json:"corsWhitelistEnabled"`
	CorsBlacklist         []string `json:"corsBlacklist"`
	CorsWhitelist         []string `json:"corsWhitelist"`
	RateLimitEnabled      bool     `json:"rateLimitEnabled"`
	RateLimitPerMinute    int      `json:"rateLimitPerMinute"`
	ProxyEnabled          bool     `json:"proxyEnabled"`
	ProxyURL              string   `json:"proxyURL"`
}

func defaultSettings() Settings {
	return Settings{
		APIPrefix:            "rss_api",
		APIKey:               randomAPIKey(),
		AdminUser:            "",
		AdminPassword:        "",
		HumanInteract:        true,
		CorsBlacklistEnabled: false,
		CorsWhitelistEnabled: false,
		CorsBlacklist:        nil,
		CorsWhitelist:        nil,
		RateLimitEnabled:     false,
		RateLimitPerMinute:   60,
		ProxyEnabled:         false,
		ProxyURL:             "",
	}
}

func randomAPIKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte("pkrss-fallback-key"))
	}
	return hex.EncodeToString(b)
}

func normalizeAPIPrefix(p string) string {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, "/")
	return p
}

func normalizeHostList(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, raw := range list {
		h := strings.ToLower(strings.TrimSpace(raw))
		h = strings.TrimPrefix(h, "*.")
		if h == "" || strings.HasPrefix(h, "#") {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeSettings(s Settings) Settings {
	out := s
	out.APIPrefix = normalizeAPIPrefix(out.APIPrefix)
	out.APIKey = strings.TrimSpace(out.APIKey)
	out.AdminUser = strings.TrimSpace(out.AdminUser)
	out.AdminPassword = strings.TrimSpace(out.AdminPassword)
	// Blacklist and whitelist are mutually exclusive; whitelist wins if both set.
	if out.CorsBlacklistEnabled && out.CorsWhitelistEnabled {
		out.CorsBlacklistEnabled = false
	}
	out.CorsBlacklist = normalizeHostList(out.CorsBlacklist)
	out.CorsWhitelist = normalizeHostList(out.CorsWhitelist)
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

// hostMatchesList reports whether host matches any entry (exact or subdomain of entry).
func hostMatchesList(host string, list []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || len(list) == 0 {
		return false
	}
	for _, entry := range list {
		if host == entry || strings.HasSuffix(host, "."+entry) {
			return true
		}
	}
	return false
}

// corsHostAllowed applies blacklist/whitelist to a request host. Neither mode → allow.
func (s Settings) corsHostAllowed(host string) bool {
	if s.CorsWhitelistEnabled {
		return hostMatchesList(host, s.CorsWhitelist)
	}
	if s.CorsBlacklistEnabled {
		return !hostMatchesList(host, s.CorsBlacklist)
	}
	return true
}

// adminAuthEnabled is true when username or password is set.
func (s Settings) adminAuthEnabled() bool {
	return s.AdminUser != "" || s.AdminPassword != ""
}

func settingsPath() string {
	return filepath.Join(dataDir(), "settings.json")
}

func loadSettingsFromDisk() (Settings, map[string]json.RawMessage, bool) {
	b, err := os.ReadFile(settingsPath())
	if err != nil {
		return Settings{}, nil, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return Settings{}, nil, false
	}
	var s Settings
	if err := json.Unmarshal(b, &s); err != nil {
		return Settings{}, nil, false
	}
	return s, raw, true
}

func saveSettingsToDisk(s Settings) {
	path := settingsPath()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0o600)
}

type settingsStore struct {
	mu sync.RWMutex
	s  Settings
}

func newSettingsStore() *settingsStore {
	s := defaultSettings()
	if loaded, raw, ok := loadSettingsFromDisk(); ok {
		s = loaded
		dirty := false
		if _, has := raw["apiKey"]; !has {
			s.APIKey = randomAPIKey()
			dirty = true
			if _, hasP := raw["apiPrefix"]; !hasP {
				s.APIPrefix = "rss_api"
			}
		}
		s = normalizeSettings(s)
		if dirty {
			saveSettingsToDisk(s)
		}
	} else {
		s = normalizeSettings(s)
		saveSettingsToDisk(s)
	}
	return &settingsStore{s: s}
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
	saveSettingsToDisk(st.s)
	return st.s
}

func (s Settings) summary() string {
	parts := []string{
		"apiPrefix=" + s.APIPrefix,
		"apiKey=" + strconv.FormatBool(s.APIKey != ""),
		"adminAuth=" + strconv.FormatBool(s.adminAuthEnabled()),
		"humanInteract=" + strconv.FormatBool(s.HumanInteract),
	}
	switch {
	case s.CorsWhitelistEnabled:
		parts = append(parts, "cors=whitelist:"+strconv.Itoa(len(s.CorsWhitelist)))
	case s.CorsBlacklistEnabled:
		parts = append(parts, "cors=blacklist:"+strconv.Itoa(len(s.CorsBlacklist)))
	default:
		parts = append(parts, "cors=off")
	}
	parts = append(parts, "rateLimit="+strconv.FormatBool(s.RateLimitEnabled))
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

// publicAPIBase is http://127.0.0.1:18080[/prefix]
func publicAPIBase() string {
	base := "http://127.0.0.1:18080"
	if p := normalizeAPIPrefix(appSettings.get().APIPrefix); p != "" {
		base += "/" + p
	}
	return base
}

// newsEndpointURL builds a news-facing URL with optional apiKey query.
func newsEndpointURL(path, query string) string {
	base := publicAPIBase() + path
	s := appSettings.get()
	q := query
	if s.APIKey != "" {
		ak := "apiKey=" + url.QueryEscape(s.APIKey)
		if q != "" {
			q = ak + "&" + q
		} else {
			q = ak
		}
	}
	if q != "" {
		return base + "?" + q
	}
	return base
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
