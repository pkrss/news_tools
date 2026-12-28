package main

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// outboundClient builds an HTTP client that honors the configured proxy.
func outboundClient(timeout time.Duration, jar http.CookieJar) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if u := appSettings.get().proxyURLParsed(); u != nil {
		transport.Proxy = http.ProxyURL(u)
	}
	return &http.Client{
		Timeout:   timeout,
		Jar:       jar,
		Transport: transport,
	}
}

type rateLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{hits: make(map[string][]time.Time)}
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// clientLogIP is the address shown beside a log timestamp.
// Nginx reverse proxy sends the original client in X-Real-IP.
func clientLogIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	ip := clientIP(r)
	real := strings.TrimSpace(r.Header.Get("X-Real-IP"))
	if i := strings.IndexAny(real, ","); i >= 0 {
		real = strings.TrimSpace(real[:i])
	}
	if real == "" {
		return ip
	}
	if ip == "" {
		return "X-Real-IP: " + real
	}
	return ip + " X-Real-IP: " + real
}

func logClient(r *http.Request, level, category, message string) {
	appLogs.EmitIP(level, category, clientLogIP(r), message)
}

func requestIP(r *http.Request) net.IP {
	ip := net.ParseIP(clientIP(r))
	if ip == nil {
		return nil
	}
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

// normalizeIPList keeps unique IPv4, IPv6, and CIDR entries. Invalid lines are dropped.
func normalizeIPList(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, raw := range list {
		e := strings.TrimSpace(raw)
		if e == "" || strings.HasPrefix(e, "#") {
			continue
		}
		canon, ok := canonicalIPEntry(e)
		if !ok {
			continue
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// invalidIPEntries returns trimmed lines that are not an IP or CIDR.
func invalidIPEntries(lists ...[]string) []string {
	var bad []string
	for _, list := range lists {
		for _, raw := range list {
			e := strings.TrimSpace(raw)
			if e == "" || strings.HasPrefix(e, "#") {
				continue
			}
			if _, ok := canonicalIPEntry(e); !ok {
				bad = append(bad, e)
			}
		}
	}
	return bad
}

func canonicalIPEntry(s string) (string, bool) {
	s = unwrapIPBrackets(strings.TrimSpace(s))
	if s == "" {
		return "", false
	}
	if strings.Contains(s, "/") {
		_, n, err := net.ParseCIDR(s)
		if err != nil || n == nil {
			return "", false
		}
		return canonicalCIDR(n), true
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return "", false
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String(), true
	}
	return ip.String(), true
}

func unwrapIPBrackets(s string) string {
	if !strings.HasPrefix(s, "[") {
		return s
	}
	end := strings.IndexByte(s, ']')
	if end < 0 {
		return s
	}
	return s[1:end] + s[end+1:]
}

// canonicalCIDR stores IPv4-mapped networks as IPv4 CIDR when the prefix stays inside ::ffff:0:0/96.
func canonicalCIDR(n *net.IPNet) string {
	ones, bits := n.Mask.Size()
	if bits == 128 && ones >= 96 {
		if v4 := n.IP.To4(); v4 != nil {
			mask := net.CIDRMask(ones-96, 32)
			return (&net.IPNet{IP: v4.Mask(mask), Mask: mask}).String()
		}
	}
	return n.String()
}

func ipMatchesList(ip net.IP, list []string) bool {
	if ip == nil || len(list) == 0 {
		return false
	}
	for _, entry := range list {
		if ipMatchesEntry(ip, entry) {
			return true
		}
	}
	return false
}

func ipMatchesEntry(ip net.IP, entry string) bool {
	if strings.Contains(entry, "/") {
		_, n, err := net.ParseCIDR(entry)
		if err != nil || n == nil {
			return false
		}
		return cidrContains(n, ip)
	}
	other := net.ParseIP(entry)
	return other != nil && other.Equal(ip)
}

func cidrContains(n *net.IPNet, ip net.IP) bool {
	if n == nil || ip == nil {
		return false
	}
	if n.Contains(ip) {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return n.Contains(v4) || n.Contains(v4.To16())
	}
	return false
}

// isLocalhostIP is true for 127.0.0.1 and ::1, including the IPv4-mapped form.
func isLocalhostIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.Equal(net.IPv4(127, 0, 0, 1))
	}
	return ip.Equal(net.IPv6loopback)
}

// ipAllowed reports whether ip may connect. With both modes off, every address is allowed.
// 127.0.0.1 and ::1 stay allowed while a list is on.
func (s Settings) ipAllowed(ip net.IP) bool {
	if !s.IPWhitelistEnabled && !s.IPBlacklistEnabled {
		return true
	}
	if isLocalhostIP(ip) {
		return true
	}
	if s.IPWhitelistEnabled {
		return ipMatchesList(ip, s.IPWhitelist)
	}
	return ip != nil && !ipMatchesList(ip, s.IPBlacklist)
}

func (s Settings) ipFilterSummary() string {
	switch {
	case s.IPWhitelistEnabled:
		return "ip=whitelist:" + strconv.Itoa(len(s.IPWhitelist))
	case s.IPBlacklistEnabled:
		return "ip=blacklist:" + strconv.Itoa(len(s.IPBlacklist))
	default:
		return "ip=off"
	}
}

// withIPAccess rejects the control panel and every API when the client IP is filtered.
func withIPAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := appSettings.get()
		if !s.IPBlacklistEnabled && !s.IPWhitelistEnabled {
			next.ServeHTTP(w, r)
			return
		}
		ip := requestIP(r)
		if s.ipAllowed(ip) {
			next.ServeHTTP(w, r)
			return
		}
		shown := clientIP(r)
		mode := "blacklist"
		if s.IPWhitelistEnabled {
			mode = "whitelist"
		}
		logClient(r, "warn", "settings", "ip "+mode+" blocked "+r.Method+" "+r.URL.Path)
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "ip_filtered",
			"message": "client IP blocked by " + mode,
			"ip":      shown,
		})
	})
}

func (rl *rateLimiter) allow(r *http.Request) bool {
	s := appSettings.get()
	if !s.RateLimitEnabled || s.RateLimitPerMinute <= 0 {
		return true
	}
	ip := clientIP(r)
	now := time.Now()
	cutoff := now.Add(-time.Minute)

	rl.mu.Lock()
	defer rl.mu.Unlock()

	recent := rl.hits[ip][:0]
	for _, t := range rl.hits[ip] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= s.RateLimitPerMinute {
		rl.hits[ip] = recent
		return false
	}
	rl.hits[ip] = append(recent, now)

	// Opportunistic prune of idle IPs
	if len(rl.hits) > 256 {
		for k, ts := range rl.hits {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(rl.hits, k)
			}
		}
	}
	return true
}

func withRateLimit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !appRate.allow(r) {
			logClient(r, "warn", "settings", "rate limited "+r.Method+" "+r.URL.Path)
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":   "rate_limited",
				"message": "Client request rate limit exceeded",
			})
			return
		}
		next(w, r)
	}
}

func withAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := appSettings.get()
		key := strings.TrimSpace(s.APIKey)
		if key != "" && s.apiKeyAllowedForPath(r.URL.Path) {
			got := strings.TrimSpace(r.URL.Query().Get("apiKey"))
			if got == "" {
				got = apiKeyFromBridgePath(r.URL.Path, key, "rsshub", "openbb")
			}
			if got == "" || got != key {
				logClient(r, "warn", "settings", "apiKey rejected "+r.Method+" "+r.URL.Path)
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"error":   "unauthorized",
					"message": "missing or invalid apiKey",
				})
				return
			}
		}
		next(w, r)
	}
}

// apiKeyFromBridgePath returns the path key when /{bridge}/{apiKey}/… matches configured key.
func apiKeyFromBridgePath(path, key string, bridges ...string) string {
	if key == "" {
		return ""
	}
	for _, b := range bridges {
		prefix := "/" + b + "/"
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(path, prefix)
		seg, _, _ := strings.Cut(rest, "/")
		if seg == key {
			return seg
		}
	}
	return ""
}

// stripBridgeAPIKeyPath removes /{apiKey} or the empty-key placeholder after a bridge root.
func stripBridgeAPIKeyPath(path, key string) string {
	if path == "" || path == "/" {
		return path
	}
	if key != "" {
		prefix := "/" + key
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			path = strings.TrimPrefix(path, prefix)
			if path == "" {
				path = "/"
			}
			return path
		}
	}
	rest := strings.TrimPrefix(path, "/")
	seg, after, cut := strings.Cut(rest, "/")
	if seg == "_" || seg == "{apiKey}" {
		if !cut || after == "" {
			return "/"
		}
		return "/" + after
	}
	return path
}

func checkAdminAuth(w http.ResponseWriter, r *http.Request) bool {
	s := appSettings.get()
	if !s.adminAuthEnabled() {
		return true
	}
	user, pass, ok := r.BasicAuth()
	if ok && user == s.AdminUser && pass == s.AdminPassword {
		return true
	}
	logClient(r, "warn", "settings", "admin auth rejected "+r.Method+" "+r.URL.Path)
	w.Header().Set("WWW-Authenticate", `Basic realm="pkrss-helper"`)
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"error":   "unauthorized",
		"message": "missing or invalid admin credentials",
	})
	return false
}

func withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkAdminAuth(w, r) {
			return
		}
		next(w, r)
	}
}

func withAdminAuthHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkAdminAuth(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withServiceGate rejects news APIs when the matching enable flag is off.
func withServiceGate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := appSettings.get()
		path := r.URL.Path
		var enabled bool
		var name string
		switch {
		case path == "/rss" || strings.HasPrefix(path, "/rss/"):
			enabled, name = s.CorsEnabled, "cors"
		case path == "/translate" || strings.HasPrefix(path, "/translate/"):
			enabled, name = s.TranslateEnabled, "translate"
		case path == "/tts" || strings.HasPrefix(path, "/tts/"):
			enabled, name = s.TTSEnabled, "tts"
		case path == "/openbb/status" || path == "/openbb/status/" ||
			path == "/openbb/manage" || path == "/openbb/manage/":
			next(w, r)
			return
		case path == "/openbb/providers" || path == "/openbb/providers/":
			// Catalog is always readable so UIs can list providers before enabling.
			next(w, r)
			return
		case path == "/openbb" || strings.HasPrefix(path, "/openbb/"):
			enabled, name = s.OpenBBEnabled, "openbb"
		case path == "/rsshub/status" || path == "/rsshub/status/" ||
			path == "/rsshub/manage" || path == "/rsshub/manage/":
			next(w, r)
			return
		case path == "/rsshub" || strings.HasPrefix(path, "/rsshub/"):
			enabled, name = s.RSSHubEnabled, "rsshub"
		case path == "/lyrics" || strings.HasPrefix(path, "/lyrics/"):
			enabled, name = s.NotifyEnabled, "notify"
		default:
			next(w, r)
			return
		}
		if !enabled {
			logClient(r, "warn", "settings", name+" disabled "+r.Method+" "+path)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error":   "service_disabled",
				"message": name + " API is disabled",
			})
			return
		}
		next(w, r)
	}
}

func wrapAPI(next http.HandlerFunc) http.HandlerFunc {
	return withCORS(withRateLimit(withAPIKey(withServiceGate(next))))
}

// listLocalIPv4 returns unique IPv4 addresses (127.0.0.1 first, then others).
func listLocalIPv4() []string {
	seen := map[string]bool{"127.0.0.1": true}
	out := []string{"127.0.0.1"}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() {
				continue
			}
			s := ip4.String()
			if seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// stripAPIPrefix rewrites /{apiPrefix}/… → /… when a prefix is configured.
func stripAPIPrefix(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := normalizeAPIPrefix(appSettings.get().APIPrefix)
		if p != "" {
			pref := "/" + p
			if r.URL.Path == pref || strings.HasPrefix(r.URL.Path, pref+"/") {
				r2 := r.Clone(r.Context())
				u := *r.URL
				u.Path = strings.TrimPrefix(r.URL.Path, pref)
				if u.Path == "" {
					u.Path = "/"
				}
				r2.URL = &u
				r = r2
			}
		}
		next.ServeHTTP(w, r)
	})
}
