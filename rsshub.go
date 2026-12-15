package main

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultRSSHubAPIURL = "http://127.0.0.1:1200"

func normalizeRSSHubAPIURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultRSSHubAPIURL
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return defaultRSSHubAPIURL
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func rsshubUpstreamBase() string {
	return normalizeRSSHubAPIURL(appSettings.get().RSSHubAPIURL)
}

func handleRSSHub(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/rsshub")
	if path == "" {
		path = "/"
	}
	if key := strings.TrimSpace(appSettings.get().APIKey); key != "" {
		prefix := "/" + key
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			path = strings.TrimPrefix(path, prefix)
			if path == "" {
				path = "/"
			}
		}
	}
	switch {
	case path == "/status" || path == "/status/":
		handleRSSHubStatus(w, r)
		return
	case path == "/manage" || path == "/manage/":
		handleBridgeManage(w, r, "rsshub")
		return
	default:
		handleRSSHubProxy(w, r, path)
	}
}

func handleRSSHubStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := rsshubUpstreamBase()
	s := appSettings.get()
	sampleBase := publicAPIBase() + "/rsshub/"
	if s.APIKey != "" {
		sampleBase += url.PathEscape(s.APIKey) + "/"
	} else {
		sampleBase += "{apiKey}/"
	}
	out := map[string]any{
		"enabled":   s.RSSHubEnabled,
		"apiURL":    base,
		"sampleRss": sampleBase,
		"reachable": false,
		"managed":   rsshubManageStatus(),
	}
	client := outboundClient(5*time.Second, nil)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/", nil)
	if err != nil {
		out["error"] = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	res, err := client.Do(req)
	if err != nil {
		out["error"] = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	out["reachable"] = res.StatusCode > 0 && res.StatusCode < 500
	out["upstreamStatus"] = res.StatusCode
	writeJSON(w, http.StatusOK, out)
}

func handleRSSHubProxy(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if path == "" || path == "/" {
		http.Error(w, "missing RSSHub route, e.g. /rsshub/twitter/user/DIYgod", http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	base := rsshubUpstreamBase()
	target := base + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	client := outboundClient(45*time.Second, nil)
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "rsshub_upstream_error",
			"message": err.Error(),
			"url":     target,
		})
		return
	}
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	} else {
		req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml, */*")
	}
	if ua := r.Header.Get("User-Agent"); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	res, err := client.Do(req)
	if err != nil {
		appLogs.Emit("error", "rsshub", "proxy failed: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "rsshub_upstream_error",
			"message": err.Error(),
			"url":     target,
		})
		return
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "rsshub_upstream_error",
			"message": err.Error(),
			"url":     target,
		})
		return
	}
	appLogs.Emit("info", "rsshub", "proxy "+strconv.Itoa(res.StatusCode)+" · "+target)
	ct := res.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/xml; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(body)
}
