package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CorsTempBlock is a timed host block (unix seconds until expiry).
type CorsTempBlock struct {
	Host  string `json:"host"`
	Until int64  `json:"until"`
}

const (
	defaultTranslateMaxCachedModels = 3
	defaultTTSMaxCachedModels       = 4
	defaultTTSNumThreads            = 0 // 0 = auto
	maxWorkerCacheModels            = 32
	maxWorkerThreads                = 32
)

func clampWorkerValue(v, def, max int) int {
	if v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

func clampTTSThreads(v int) int {
	if v <= 0 {
		return 0
	}
	if v > maxWorkerThreads {
		return maxWorkerThreads
	}
	return v
}

type Settings struct {
	APIPrefix                   string          `json:"apiPrefix"`
	APIKey                      string          `json:"apiKey"`
	AdminUser                   string          `json:"adminUser"`
	AdminPassword               string          `json:"adminPassword"`
	IPBlacklistEnabled          bool            `json:"ipBlacklistEnabled"`
	IPWhitelistEnabled          bool            `json:"ipWhitelistEnabled"`
	IPBlacklist                 []string        `json:"ipBlacklist"`
	IPWhitelist                 []string        `json:"ipWhitelist"`
	CorsEnabled                 bool            `json:"corsEnabled"`
	CorsAPIKeyEnabled           bool            `json:"corsApiKeyEnabled"`
	TranslateEnabled            bool            `json:"translateEnabled"`
	TranslateAPIKeyEnabled      bool            `json:"translateApiKeyEnabled"`
	TranslateMaxCachedModels    int             `json:"translateMaxCachedModels"`
	TTSEnabled                  bool            `json:"ttsEnabled"`
	TTSAPIKeyEnabled            bool            `json:"ttsApiKeyEnabled"`
	TTSMaxCachedModels          int             `json:"ttsMaxCachedModels"`
	TTSNumThreads               int             `json:"ttsNumThreads"`
	OpenBBEnabled               bool            `json:"openbbEnabled"`
	OpenBBAPIKeyEnabled         bool            `json:"openbbApiKeyEnabled"`
	OpenBBAPIURL                string          `json:"openbbApiUrl"`
	OpenBBAutostart             bool            `json:"openbbAutostart"`
	OpenBBAutostop              bool            `json:"openbbAutostop"`
	RSSHubEnabled               bool            `json:"rsshubEnabled"`
	RSSHubAPIKeyEnabled         bool            `json:"rsshubApiKeyEnabled"`
	RSSHubAPIURL                string          `json:"rsshubApiUrl"`
	RSSHubAutostart             bool            `json:"rsshubAutostart"`
	RSSHubAutostop              bool            `json:"rsshubAutostop"`
	RSSHubAutoUpdate            bool            `json:"rsshubAutoUpdate"`
	RSSHubAutoUpdateDays        int             `json:"rsshubAutoUpdateDays"`
	RSSHubLastUpdateAt          int64           `json:"rsshubLastUpdateAt"`
	HumanInteract               bool            `json:"humanInteract"`
	ChromeFetchAfterChallenge   bool            `json:"chromeFetchAfterChallenge"`
	ChallengeFrontDisplay       bool            `json:"challengeFrontDisplay"`
	ChallengeCloseDelaySec      int             `json:"challengeCloseDelaySec"`
	CorsBlacklistEnabled        bool            `json:"corsBlacklistEnabled"`
	CorsWhitelistEnabled        bool            `json:"corsWhitelistEnabled"`
	CorsBlacklist               []string        `json:"corsBlacklist"`
	CorsWhitelist               []string        `json:"corsWhitelist"`
	CorsBlockServerErrorEnabled bool            `json:"corsBlockServerErrorEnabled"`
	CorsBlockServerErrorHours   int             `json:"corsBlockServerErrorHours"`
	CorsBlockServerErrorList    []CorsTempBlock `json:"corsBlockServerErrorList"`
	CorsBlockHumanFailEnabled   bool            `json:"corsBlockHumanFailEnabled"`
	CorsBlockHumanFailHours     int             `json:"corsBlockHumanFailHours"`
	CorsBlockHumanFailList      []CorsTempBlock `json:"corsBlockHumanFailList"`
	CorsAllowedDomainsEnabled   bool            `json:"corsAllowedDomainsEnabled"`
	CorsAllowedDomains          []string        `json:"corsAllowedDomains"`
	AutoFetchEnabled            bool            `json:"autoFetchEnabled"`
	AutoFetchRecordAPI          bool            `json:"autoFetchRecordAPI"`
	AutoFetchBatchLimit         int             `json:"autoFetchBatchLimit"`
	AutoFetchBatchIntervalSec   int             `json:"autoFetchBatchIntervalSec"`
	AutoFetchIntervalMin        int             `json:"autoFetchIntervalMin"`
	AutoFetchFaultTolerance     int             `json:"autoFetchFaultTolerance"`
	AutoFetchHistoryLimit       int             `json:"autoFetchHistoryLimit"`
	RateLimitEnabled            bool            `json:"rateLimitEnabled"`
	RateLimitPerMinute          int             `json:"rateLimitPerMinute"`
	ProxyEnabled                bool            `json:"proxyEnabled"`
	ProxyURL                    string          `json:"proxyURL"`
	NotifyEnabled               bool            `json:"notifyEnabled"`
	NotifyLyrics                bool            `json:"notifyLyrics"`
	NotifyAlwaysOnTop           bool            `json:"notifyAlwaysOnTop"`
	NotifyShowTranslation       bool            `json:"notifyShowTranslation"`
}

// humanChallengeOK is true when headed Chrome + a display can run CF verify.
func humanChallengeOK() bool {
	return probeSystemCapabilities().HumanChallenge.Supported
}

// clampSettingsForHost turns off GUI-only options on headless/CLI hosts.
func clampSettingsForHost(s *Settings) bool {
	if humanChallengeOK() {
		return false
	}
	dirty := false
	if s.HumanInteract {
		s.HumanInteract = false
		dirty = true
	}
	if s.ChromeFetchAfterChallenge {
		s.ChromeFetchAfterChallenge = false
		dirty = true
	}
	if s.ChallengeFrontDisplay {
		s.ChallengeFrontDisplay = false
		dirty = true
	}
	if s.CorsBlockHumanFailEnabled {
		s.CorsBlockHumanFailEnabled = false
		dirty = true
	}
	if s.NotifyEnabled {
		s.NotifyEnabled = false
		dirty = true
	}
	return dirty
}

func defaultSettings() Settings {
	humanOK := humanChallengeOK()
	return Settings{
		APIPrefix:                   "rss_api",
		APIKey:                      randomAPIKey(),
		AdminUser:                   "",
		AdminPassword:               "",
		IPBlacklistEnabled:          false,
		IPWhitelistEnabled:          false,
		IPBlacklist:                 nil,
		IPWhitelist:                 nil,
		CorsEnabled:                 true,
		CorsAPIKeyEnabled:           true,
		TranslateEnabled:            true,
		TranslateAPIKeyEnabled:      true,
		TranslateMaxCachedModels:    defaultTranslateMaxCachedModels,
		TTSEnabled:                  true,
		TTSAPIKeyEnabled:            false,
		TTSMaxCachedModels:          defaultTTSMaxCachedModels,
		TTSNumThreads:               defaultTTSNumThreads,
		OpenBBEnabled:               false,
		OpenBBAPIKeyEnabled:         true,
		OpenBBAPIURL:                defaultOpenBBAPIURL,
		OpenBBAutostart:             false,
		OpenBBAutostop:              false,
		RSSHubEnabled:               false,
		RSSHubAPIKeyEnabled:         true,
		RSSHubAPIURL:                defaultRSSHubAPIURL,
		RSSHubAutostart:             false,
		RSSHubAutostop:              false,
		RSSHubAutoUpdate:            false,
		RSSHubAutoUpdateDays:        1,
		RSSHubLastUpdateAt:          0,
		HumanInteract:               humanOK,
		ChromeFetchAfterChallenge:   humanOK,
		ChallengeFrontDisplay:       false,
		ChallengeCloseDelaySec:      3,
		CorsBlacklistEnabled:        false,
		CorsWhitelistEnabled:        false,
		CorsBlacklist:               nil,
		CorsWhitelist:               nil,
		CorsBlockServerErrorEnabled: true,
		CorsBlockServerErrorHours:   72,
		CorsBlockServerErrorList:    nil,
		CorsBlockHumanFailEnabled:   humanOK,
		CorsBlockHumanFailHours:     72,
		CorsBlockHumanFailList:      nil,
		CorsAllowedDomainsEnabled:   false,
		CorsAllowedDomains:          nil,
		AutoFetchEnabled:            false,
		AutoFetchRecordAPI:          true,
		AutoFetchBatchLimit:         10,
		AutoFetchBatchIntervalSec:   10,
		AutoFetchIntervalMin:        5,
		AutoFetchFaultTolerance:     2,
		AutoFetchHistoryLimit:       100,
		RateLimitEnabled:            false,
		RateLimitPerMinute:          60,
		ProxyEnabled:                false,
		ProxyURL:                    "",
		NotifyEnabled:               false,
		NotifyLyrics:                true,
		NotifyAlwaysOnTop:           false,
		NotifyShowTranslation:       false,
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
	if out.IPBlacklistEnabled && out.IPWhitelistEnabled {
		out.IPBlacklistEnabled = false
	}
	out.IPBlacklist = normalizeIPList(out.IPBlacklist)
	out.IPWhitelist = normalizeIPList(out.IPWhitelist)
	if out.CorsBlacklistEnabled && out.CorsWhitelistEnabled {
		out.CorsBlacklistEnabled = false
	}
	out.CorsBlacklist = normalizeHostList(out.CorsBlacklist)
	out.CorsWhitelist = normalizeHostList(out.CorsWhitelist)
	out.CorsBlockServerErrorHours = clampBlockHours(out.CorsBlockServerErrorHours)
	out.CorsBlockHumanFailHours = clampBlockHours(out.CorsBlockHumanFailHours)
	out.CorsBlockServerErrorList = normalizeTempBlocks(out.CorsBlockServerErrorList)
	out.CorsBlockHumanFailList = normalizeTempBlocks(out.CorsBlockHumanFailList)
	out.CorsAllowedDomains = normalizeCorsDomainList(out.CorsAllowedDomains)
	out.TranslateMaxCachedModels = clampWorkerValue(out.TranslateMaxCachedModels, defaultTranslateMaxCachedModels, maxWorkerCacheModels)
	out.TTSMaxCachedModels = clampWorkerValue(out.TTSMaxCachedModels, defaultTTSMaxCachedModels, maxWorkerCacheModels)
	out.TTSNumThreads = clampTTSThreads(out.TTSNumThreads)
	if out.AutoFetchBatchLimit <= 0 {
		out.AutoFetchBatchLimit = 10
	}
	if out.AutoFetchBatchLimit > 200 {
		out.AutoFetchBatchLimit = 200
	}
	if out.AutoFetchBatchIntervalSec <= 0 {
		out.AutoFetchBatchIntervalSec = 10
	}
	if out.AutoFetchBatchIntervalSec > 3600 {
		out.AutoFetchBatchIntervalSec = 3600
	}
	if out.AutoFetchIntervalMin <= 0 {
		out.AutoFetchIntervalMin = 5
	}
	if out.AutoFetchIntervalMin > 24*60 {
		out.AutoFetchIntervalMin = 24 * 60
	}
	if out.AutoFetchFaultTolerance < 0 {
		out.AutoFetchFaultTolerance = 0
	}
	if out.AutoFetchFaultTolerance > 100 {
		out.AutoFetchFaultTolerance = 100
	}
	if out.AutoFetchHistoryLimit <= 0 {
		out.AutoFetchHistoryLimit = 100
	}
	if out.AutoFetchHistoryLimit > 5000 {
		out.AutoFetchHistoryLimit = 5000
	}
	if out.ChallengeCloseDelaySec < 0 {
		out.ChallengeCloseDelaySec = 0
	}
	if out.ChallengeCloseDelaySec > 60 {
		out.ChallengeCloseDelaySec = 60
	}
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
	out.OpenBBAPIURL = normalizeOpenBBAPIURL(out.OpenBBAPIURL)
	out.RSSHubAPIURL = normalizeRSSHubAPIURL(out.RSSHubAPIURL)
	if !out.OpenBBAutostart {
		out.OpenBBAutostop = false
	}
	if !out.RSSHubAutostart {
		out.RSSHubAutostop = false
	}
	if out.RSSHubAutoUpdateDays <= 0 {
		out.RSSHubAutoUpdateDays = 1
	}
	if out.RSSHubAutoUpdateDays > 365 {
		out.RSSHubAutoUpdateDays = 365
	}
	if out.RSSHubLastUpdateAt < 0 {
		out.RSSHubLastUpdateAt = 0
	}
	return out
}

// canonicalCorsDomain normalizes one allowed origin domain (wildcards, scheme, port, and path stripped).
func canonicalCorsDomain(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || strings.HasPrefix(s, "#") {
		return "", false
	}
	s = strings.TrimPrefix(s, "*.")
	if strings.Contains(s, "*") {
		return "", false
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", false
		}
		s = u.Hostname()
	} else {
		if i := strings.IndexAny(s, "/?#"); i >= 0 {
			s = s[:i]
		}
		if h, _, err := net.SplitHostPort(s); err == nil {
			s = h
		}
		s = unwrapIPBrackets(s)
	}
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if s == "" {
		return "", false
	}
	if ip := net.ParseIP(s); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String(), true
		}
		return ip.String(), true
	}
	if strings.ContainsAny(s, " \t\r\n*/?#@:[]\\") || strings.Contains(s, "..") {
		return "", false
	}
	return s, true
}

func normalizeCorsDomainList(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, raw := range list {
		d, ok := canonicalCorsDomain(raw)
		if !ok {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// corsOriginAllowed reports whether a browser Origin may call the service.
// Requests without Origin and same-origin requests are always allowed.
func corsOriginAllowed(r *http.Request, s Settings) bool {
	if !s.CorsAllowedDomainsEnabled {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	host, ok := canonicalCorsDomain(u.Hostname())
	if !ok {
		return false
	}
	return hostMatchesList(host, s.CorsAllowedDomains)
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

func clampBlockHours(h int) int {
	if h <= 0 {
		return 72
	}
	if h > 24*365 {
		return 24 * 365
	}
	return h
}

func normalizeTempBlocks(list []CorsTempBlock) []CorsTempBlock {
	if len(list) == 0 {
		return nil
	}
	now := time.Now().Unix()
	out := make([]CorsTempBlock, 0, len(list))
	seen := make(map[string]int, len(list))
	for _, e := range list {
		h := strings.ToLower(strings.TrimSpace(e.Host))
		h = strings.TrimPrefix(h, "*.")
		if h == "" || e.Until <= now {
			continue
		}
		if i, ok := seen[h]; ok {
			if e.Until > out[i].Until {
				out[i].Until = e.Until
			}
			continue
		}
		seen[h] = len(out)
		out = append(out, CorsTempBlock{Host: h, Until: e.Until})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func tempBlockActive(host string, list []CorsTempBlock) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || len(list) == 0 {
		return false
	}
	now := time.Now().Unix()
	for _, e := range list {
		if e.Until <= now {
			continue
		}
		if host == e.Host || strings.HasSuffix(host, "."+e.Host) {
			return true
		}
	}
	return false
}

// isCorsBlockServerStatus is true for 404 and 5xx (502/503/etc).
func isCorsBlockServerStatus(code int) bool {
	return code == 404 || code >= 500
}

// corsTempBlocked reports whether host is in an active timed block list.
func (s Settings) corsTempBlocked(host string) (blocked bool, reason string) {
	if s.CorsBlockServerErrorEnabled && tempBlockActive(host, s.CorsBlockServerErrorList) {
		return true, "server_error"
	}
	if s.CorsBlockHumanFailEnabled && tempBlockActive(host, s.CorsBlockHumanFailList) {
		return true, "human_fail"
	}
	return false, ""
}

func upsertTempBlock(list []CorsTempBlock, host string, hours int) []CorsTempBlock {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return list
	}
	hours = clampBlockHours(hours)
	until := time.Now().Add(time.Duration(hours) * time.Hour).Unix()
	list = normalizeTempBlocks(list)
	for i := range list {
		if list[i].Host == host {
			if until > list[i].Until {
				list[i].Until = until
			}
			return list
		}
	}
	return append(list, CorsTempBlock{Host: host, Until: until})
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
		if _, has := raw["corsBlockServerErrorEnabled"]; !has {
			s.CorsBlockServerErrorEnabled = true
			if v, ok := raw["corsBlock404Hours"]; ok {
				_ = json.Unmarshal(v, &s.CorsBlockServerErrorHours)
			}
			if v, ok := raw["corsBlock404List"]; ok {
				_ = json.Unmarshal(v, &s.CorsBlockServerErrorList)
			}
			dirty = true
		}
		if _, has := raw["corsBlockHumanFailEnabled"]; !has {
			s.CorsBlockHumanFailEnabled = humanChallengeOK()
			dirty = true
		}
		if _, has := raw["corsAllowedDomainsEnabled"]; !has {
			s.CorsAllowedDomainsEnabled = false
			dirty = true
		}
		if _, has := raw["chromeFetchAfterChallenge"]; !has {
			s.ChromeFetchAfterChallenge = humanChallengeOK()
			dirty = true
		}
		if _, has := raw["challengeCloseDelaySec"]; !has {
			s.ChallengeCloseDelaySec = 3
			dirty = true
		}
		if _, has := raw["challengeFrontDisplay"]; !has {
			s.ChallengeFrontDisplay = false
			dirty = true
		}
		if _, has := raw["corsEnabled"]; !has {
			s.CorsEnabled = true
			dirty = true
		}
		if _, has := raw["corsApiKeyEnabled"]; !has {
			s.CorsAPIKeyEnabled = true
			dirty = true
		}
		if _, has := raw["autoFetchRecordAPI"]; !has {
			s.AutoFetchRecordAPI = true
			dirty = true
		}
		if _, has := raw["autoFetchBatchLimit"]; !has {
			s.AutoFetchBatchLimit = 10
			dirty = true
		}
		if _, has := raw["autoFetchBatchIntervalSec"]; !has {
			s.AutoFetchBatchIntervalSec = 10
			dirty = true
		}
		if _, has := raw["autoFetchIntervalMin"]; !has {
			s.AutoFetchIntervalMin = 5
			dirty = true
		}
		if _, has := raw["autoFetchFaultTolerance"]; !has {
			s.AutoFetchFaultTolerance = 2
			dirty = true
		}
		if _, has := raw["autoFetchHistoryLimit"]; !has {
			s.AutoFetchHistoryLimit = 100
			dirty = true
		}
		if _, has := raw["translateEnabled"]; !has {
			s.TranslateEnabled = true
			dirty = true
		}
		if _, has := raw["translateApiKeyEnabled"]; !has {
			s.TranslateAPIKeyEnabled = true
			dirty = true
		}
		if _, has := raw["translateMaxCachedModels"]; !has {
			s.TranslateMaxCachedModels = defaultTranslateMaxCachedModels
			dirty = true
		}
		if _, has := raw["ttsEnabled"]; !has {
			s.TTSEnabled = true
			dirty = true
		}
		if _, has := raw["ttsApiKeyEnabled"]; !has {
			s.TTSAPIKeyEnabled = false
			dirty = true
		}
		if _, has := raw["ttsMaxCachedModels"]; !has {
			s.TTSMaxCachedModels = defaultTTSMaxCachedModels
			dirty = true
		}
		if _, has := raw["ttsNumThreads"]; !has {
			s.TTSNumThreads = defaultTTSNumThreads
			dirty = true
		}
		if _, has := raw["openbbEnabled"]; !has {
			s.OpenBBEnabled = false
			dirty = true
		}
		if _, has := raw["openbbApiKeyEnabled"]; !has {
			s.OpenBBAPIKeyEnabled = true
			dirty = true
		}
		if _, has := raw["openbbApiUrl"]; !has {
			s.OpenBBAPIURL = defaultOpenBBAPIURL
			dirty = true
		}
		if _, has := raw["rsshubEnabled"]; !has {
			s.RSSHubEnabled = false
			dirty = true
		}
		if _, has := raw["rsshubApiKeyEnabled"]; !has {
			s.RSSHubAPIKeyEnabled = true
			dirty = true
		}
		if _, has := raw["rsshubApiUrl"]; !has {
			s.RSSHubAPIURL = defaultRSSHubAPIURL
			dirty = true
		}
		if _, has := raw["openbbAutostart"]; !has {
			s.OpenBBAutostart = false
			dirty = true
		}
		if _, has := raw["openbbAutostop"]; !has {
			s.OpenBBAutostop = false
			dirty = true
		}
		if _, has := raw["rsshubAutostart"]; !has {
			s.RSSHubAutostart = false
			dirty = true
		}
		if _, has := raw["rsshubAutostop"]; !has {
			s.RSSHubAutostop = false
			dirty = true
		}
		if _, has := raw["rsshubAutoUpdate"]; !has {
			s.RSSHubAutoUpdate = false
			dirty = true
		}
		if _, has := raw["rsshubAutoUpdateDays"]; !has {
			s.RSSHubAutoUpdateDays = 1
			dirty = true
		}
		s = normalizeSettings(s)
		if clampSettingsForHost(&s) {
			dirty = true
		}
		if dirty {
			saveSettingsToDisk(s)
		}
	} else {
		s = normalizeSettings(s)
		_ = clampSettingsForHost(&s)
		saveSettingsToDisk(s)
	}
	return &settingsStore{s: s}
}

func (st *settingsStore) get() Settings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.s
}

func (st *settingsStore) markRSSHubUpdated() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.s.RSSHubLastUpdateAt = time.Now().Unix()
	saveSettingsToDisk(st.s)
}

func (st *settingsStore) set(s Settings) Settings {
	st.mu.Lock()
	// Client forms omit server-managed timestamps; keep the existing value.
	if s.RSSHubLastUpdateAt == 0 && st.s.RSSHubLastUpdateAt > 0 {
		s.RSSHubLastUpdateAt = st.s.RSSHubLastUpdateAt
	}
	st.s = normalizeSettings(s)
	saveSettingsToDisk(st.s)
	out := st.s
	st.mu.Unlock()
	appLyrics.syncFromSettings(out)
	appAutoFetch.onSettings(out)
	nudgeRSSHubAutoUpdate()
	return out
}

// appendCorsBlacklist adds host to the CORS blacklist (creates list if needed).
func (st *settingsStore) appendCorsBlacklist(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimPrefix(host, "*.")
	if host == "" {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, h := range st.s.CorsBlacklist {
		if h == host {
			return false
		}
	}
	st.s.CorsBlacklist = append(st.s.CorsBlacklist, host)
	st.s = normalizeSettings(st.s)
	saveSettingsToDisk(st.s)
	return true
}

// addCorsBlockServerError records a timed host block after 404/5xx.
func (st *settingsStore) addCorsBlockServerError(host string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.s.CorsBlockServerErrorEnabled {
		return false
	}
	st.s.CorsBlockServerErrorList = upsertTempBlock(st.s.CorsBlockServerErrorList, host, st.s.CorsBlockServerErrorHours)
	st.s = normalizeSettings(st.s)
	saveSettingsToDisk(st.s)
	return true
}

// addCorsBlockHumanFail records a timed host block after human verification cancel/fail.
func (st *settingsStore) addCorsBlockHumanFail(host string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.s.CorsBlockHumanFailEnabled {
		return false
	}
	st.s.CorsBlockHumanFailList = upsertTempBlock(st.s.CorsBlockHumanFailList, host, st.s.CorsBlockHumanFailHours)
	st.s = normalizeSettings(st.s)
	saveSettingsToDisk(st.s)
	return true
}

// clearCorsTempBlocksForHost removes timed blocks for host (e.g. after successful CF fetch).
func (st *settingsStore) clearCorsTempBlocksForHost(host string) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.s.CorsBlockHumanFailList = removeTempBlock(st.s.CorsBlockHumanFailList, host)
	st.s.CorsBlockServerErrorList = removeTempBlock(st.s.CorsBlockServerErrorList, host)
	st.s = normalizeSettings(st.s)
	saveSettingsToDisk(st.s)
}

func removeTempBlock(list []CorsTempBlock, host string) []CorsTempBlock {
	if len(list) == 0 {
		return nil
	}
	out := list[:0]
	for _, b := range list {
		if b.Host != host {
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s Settings) summary() string {
	parts := []string{
		"apiPrefix=" + s.APIPrefix,
		"apiKey=" + strconv.FormatBool(s.APIKey != ""),
		"adminAuth=" + strconv.FormatBool(s.adminAuthEnabled()),
		s.ipFilterSummary(),
		"corsEnabled=" + strconv.FormatBool(s.CorsEnabled),
		"corsApiKey=" + strconv.FormatBool(s.CorsAPIKeyEnabled),
		"translateEnabled=" + strconv.FormatBool(s.TranslateEnabled),
		"translateApiKey=" + strconv.FormatBool(s.TranslateAPIKeyEnabled),
		"translateMaxCached=" + strconv.Itoa(s.TranslateMaxCachedModels),
		"ttsEnabled=" + strconv.FormatBool(s.TTSEnabled),
		"ttsApiKey=" + strconv.FormatBool(s.TTSAPIKeyEnabled),
		"ttsMaxCached=" + strconv.Itoa(s.TTSMaxCachedModels),
		"ttsNumThreads=" + strconv.Itoa(s.TTSNumThreads),
		"openbbEnabled=" + strconv.FormatBool(s.OpenBBEnabled),
		"openbbApiKey=" + strconv.FormatBool(s.OpenBBAPIKeyEnabled),
		"openbbApiUrl=" + s.OpenBBAPIURL,
		"openbbAutostart=" + strconv.FormatBool(s.OpenBBAutostart),
		"openbbAutostop=" + strconv.FormatBool(s.OpenBBAutostop),
		"rsshubEnabled=" + strconv.FormatBool(s.RSSHubEnabled),
		"rsshubApiKey=" + strconv.FormatBool(s.RSSHubAPIKeyEnabled),
		"rsshubApiUrl=" + s.RSSHubAPIURL,
		"rsshubAutostart=" + strconv.FormatBool(s.RSSHubAutostart),
		"rsshubAutostop=" + strconv.FormatBool(s.RSSHubAutostop),
		"rsshubAutoUpdate=" + strconv.FormatBool(s.RSSHubAutoUpdate),
		"rsshubAutoUpdateDays=" + strconv.Itoa(s.RSSHubAutoUpdateDays),
		"humanInteract=" + strconv.FormatBool(s.HumanInteract),
		"chromeFetchAfterChallenge=" + strconv.FormatBool(s.ChromeFetchAfterChallenge),
		"challengeFrontDisplay=" + strconv.FormatBool(s.ChallengeFrontDisplay),
		"challengeCloseDelaySec=" + strconv.Itoa(s.ChallengeCloseDelaySec),
	}
	switch {
	case s.CorsWhitelistEnabled:
		parts = append(parts, "cors=whitelist:"+strconv.Itoa(len(s.CorsWhitelist)))
	case s.CorsBlacklistEnabled:
		parts = append(parts, "cors=blacklist:"+strconv.Itoa(len(s.CorsBlacklist)))
	default:
		parts = append(parts, "cors=off")
	}
	if s.CorsBlockServerErrorEnabled {
		parts = append(parts, "blockServerErr="+strconv.Itoa(len(s.CorsBlockServerErrorList))+"@"+strconv.Itoa(s.CorsBlockServerErrorHours)+"h")
	}
	if s.CorsBlockHumanFailEnabled {
		parts = append(parts, "blockHumanFail="+strconv.Itoa(len(s.CorsBlockHumanFailList))+"@"+strconv.Itoa(s.CorsBlockHumanFailHours)+"h")
	}
	if s.CorsAllowedDomainsEnabled {
		parts = append(parts, "corsAllowedDomains="+strconv.Itoa(len(s.CorsAllowedDomains)))
	}
	parts = append(parts, "autoFetch="+strconv.FormatBool(s.AutoFetchEnabled))
	if s.AutoFetchEnabled {
		parts = append(parts,
			"autoFetchRecord="+strconv.FormatBool(s.AutoFetchRecordAPI),
			"autoFetchBatch="+strconv.Itoa(s.AutoFetchBatchLimit)+"/"+strconv.Itoa(s.AutoFetchBatchIntervalSec)+"s",
			"autoFetchInterval="+strconv.Itoa(s.AutoFetchIntervalMin)+"m",
			"autoFetchFault="+strconv.Itoa(s.AutoFetchFaultTolerance),
			"autoFetchHist="+strconv.Itoa(s.AutoFetchHistoryLimit),
		)
	}
	parts = append(parts, "rateLimit="+strconv.FormatBool(s.RateLimitEnabled))
	if s.RateLimitEnabled {
		parts = append(parts, "rpm="+strconv.Itoa(s.RateLimitPerMinute))
	}
	parts = append(parts, "proxy="+strconv.FormatBool(s.ProxyEnabled))
	if s.ProxyEnabled && s.ProxyURL != "" {
		parts = append(parts, "proxyURL="+s.ProxyURL)
	}
	parts = append(parts,
		"notify="+strconv.FormatBool(s.NotifyEnabled),
		"lyrics="+strconv.FormatBool(s.NotifyLyrics),
		"lyricsTop="+strconv.FormatBool(s.NotifyAlwaysOnTop),
		"notifyTr="+strconv.FormatBool(s.NotifyShowTranslation),
	)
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

// apiKeyAllowedForPath reports whether the service at path accepts/requires apiKey.
func (s Settings) apiKeyAllowedForPath(path string) bool {
	switch {
	case path == "/rss" || strings.HasPrefix(path, "/rss/"):
		return s.CorsAPIKeyEnabled
	case path == "/translate" || strings.HasPrefix(path, "/translate/"):
		return s.TranslateAPIKeyEnabled
	case path == "/tts" || strings.HasPrefix(path, "/tts/"):
		return s.TTSAPIKeyEnabled
	case path == "/openbb" || strings.HasPrefix(path, "/openbb/"):
		return s.OpenBBAPIKeyEnabled
	case path == "/rsshub" || strings.HasPrefix(path, "/rsshub/"):
		return s.RSSHubAPIKeyEnabled
	default:
		return true
	}
}

// newsEndpointURL builds a news-facing URL with optional apiKey query.
func newsEndpointURL(path, query string) string {
	base := publicAPIBase() + path
	s := appSettings.get()
	q := query
	if s.APIKey != "" && s.apiKeyAllowedForPath(path) {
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
