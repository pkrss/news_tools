package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultOpenBBAPIURL = "http://127.0.0.1:6900"

func normalizeOpenBBAPIURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultOpenBBAPIURL
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return defaultOpenBBAPIURL
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func openbbUpstreamBase() string {
	return normalizeOpenBBAPIURL(appSettings.get().OpenBBAPIURL)
}

func handleOpenBB(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/openbb")
	if path == "" {
		path = "/"
	}
	switch {
	case path == "/status" || path == "/status/":
		handleOpenBBStatus(w, r)
		return
	case path == "/manage" || path == "/manage/":
		handleBridgeManage(w, r, "openbb")
		return
	case path == "/rss" || strings.HasPrefix(path, "/rss/"):
		handleOpenBBRSS(w, r, strings.TrimPrefix(path, "/rss"))
		return
	default:
		handleOpenBBProxy(w, r, path)
	}
}

func handleOpenBBStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := openbbUpstreamBase()
	out := map[string]any{
		"enabled":   appSettings.get().OpenBBEnabled,
		"apiURL":    base,
		"newsRss":   newsEndpointURL("/openbb/rss/news/world", "limit=20"),
		"reachable": false,
		"managed":   openbbManageStatus(),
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

func handleOpenBBProxy(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost && r.Method != http.MethodOptions {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := openbbUpstreamBase()
	target := base + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	proxyOpenBB(w, r, target, false)
}

func handleOpenBBRSS(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path = strings.TrimSpace(path)
	if path == "" || path == "/" {
		http.Error(w, "missing OpenBB path, e.g. /openbb/rss/news/world", http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// /rss/news/world → /api/v1/news/world
	apiPath := path
	if !strings.HasPrefix(apiPath, "/api/") {
		apiPath = "/api/v1" + path
	}
	q := r.URL.Query()
	q.Del("apiKey") // helper auth only; do not forward upstream
	// Company news works without paid keys via yfinance; world is FMP-only in this install.
	if strings.HasPrefix(apiPath, "/api/v1/news/company") && strings.TrimSpace(q.Get("provider")) == "" {
		q.Set("provider", "yfinance")
	}
	base := openbbUpstreamBase()
	target := base + apiPath
	if enc := q.Encode(); enc != "" {
		target += "?" + enc
	}
	body, status, err := fetchOpenBBJSON(r, target)
	if err != nil {
		appLogs.Emit("error", "openbb", "RSS fetch failed: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "openbb_upstream_error",
			"message": err.Error(),
			"url":     target,
		})
		return
	}
	if status >= 400 {
		appLogs.Emit("warn", "openbb", "RSS upstream "+strconv.Itoa(status)+" · "+target)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	rss, title, err := openbbJSONToRSS(body, target, path)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "openbb_rss_convert_failed",
			"message": err.Error(),
		})
		return
	}
	appLogs.Emit("info", "openbb", "RSS ok · "+title+" · "+target)
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(rss)
}

func proxyOpenBB(w http.ResponseWriter, r *http.Request, target string, _ bool) {
	body, status, err := fetchOpenBBRaw(r, target)
	if err != nil {
		appLogs.Emit("error", "openbb", "proxy failed: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "openbb_upstream_error",
			"message": err.Error(),
			"url":     target,
		})
		return
	}
	appLogs.Emit("info", "openbb", "proxy "+strconv.Itoa(status)+" · "+target)
	ct := "application/json; charset=utf-8"
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func fetchOpenBBJSON(r *http.Request, target string) ([]byte, int, error) {
	return fetchOpenBBRaw(r, target)
}

func fetchOpenBBRaw(r *http.Request, target string) ([]byte, int, error) {
	client := outboundClient(30*time.Second, nil)
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		return nil, 0, err
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, res.StatusCode, err
	}
	return body, res.StatusCode, nil
}

type openbbEnvelope struct {
	Results  json.RawMessage `json:"results"`
	Provider string          `json:"provider"`
}

type openbbArticle struct {
	Date    any    `json:"date"`
	Title   string `json:"title"`
	Author  string `json:"author"`
	Excerpt string `json:"excerpt"`
	Body    string `json:"body"`
	Summary string `json:"summary"`
	URL     string `json:"url"`
	Source  string `json:"source"`
	Site    string `json:"site"`
	ID      any    `json:"id"`
}

type rssFeed struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title       string    `xml:"title"`
	Link        string    `xml:"link"`
	Description string    `xml:"description"`
	Items       []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        string `xml:"guid"`
	PubDate     string `xml:"pubDate,omitempty"`
	Author      string `xml:"author,omitempty"`
	Description string `xml:"description,omitempty"`
}

func openbbJSONToRSS(body []byte, sourceURL, path string) ([]byte, string, error) {
	var env openbbEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, "", fmt.Errorf("invalid OpenBB JSON: %w", err)
	}
	var articles []openbbArticle
	if len(env.Results) > 0 && env.Results[0] == '[' {
		if err := json.Unmarshal(env.Results, &articles); err != nil {
			return nil, "", fmt.Errorf("invalid OpenBB results: %w", err)
		}
	} else if len(env.Results) > 0 && env.Results[0] == '{' {
		var one openbbArticle
		if err := json.Unmarshal(env.Results, &one); err != nil {
			return nil, "", fmt.Errorf("invalid OpenBB result: %w", err)
		}
		articles = []openbbArticle{one}
	} else {
		// Some builds return a bare list.
		if err := json.Unmarshal(body, &articles); err != nil {
			return nil, "", fmt.Errorf("no OpenBB results: %w", err)
		}
	}
	title := "OpenBB " + strings.Trim(path, "/")
	if env.Provider != "" {
		title += " (" + env.Provider + ")"
	}
	ch := rssChannel{
		Title:       title,
		Link:        sourceURL,
		Description: "OpenBB news via news_tools",
		Items:       make([]rssItem, 0, len(articles)),
	}
	for i, a := range articles {
		link := strings.TrimSpace(a.URL)
		guid := link
		if guid == "" {
			guid = fmt.Sprintf("%s#%d", sourceURL, i)
			if a.ID != nil {
				guid = fmt.Sprintf("%v", a.ID)
			}
		}
		desc := strings.TrimSpace(a.Excerpt)
		if desc == "" {
			desc = strings.TrimSpace(a.Summary)
		}
		if desc == "" {
			desc = strings.TrimSpace(a.Body)
		}
		itemTitle := strings.TrimSpace(a.Title)
		if itemTitle == "" {
			itemTitle = link
		}
		if itemTitle == "" {
			continue
		}
		author := strings.TrimSpace(a.Author)
		if author == "" {
			author = strings.TrimSpace(a.Source)
		}
		if author == "" {
			author = strings.TrimSpace(a.Site)
		}
		ch.Items = append(ch.Items, rssItem{
			Title:       itemTitle,
			Link:        link,
			GUID:        guid,
			PubDate:     formatOpenBBDate(a.Date),
			Author:      author,
			Description: desc,
		})
	}
	out, err := xml.MarshalIndent(rssFeed{Version: "2.0", Channel: ch}, "", "  ")
	if err != nil {
		return nil, "", err
	}
	return append([]byte(xml.Header), out...), title, nil
}

func formatOpenBBDate(v any) string {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return ""
		}
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
			"2006-01-02",
		}
		for _, layout := range layouts {
			if tm, err := time.Parse(layout, s); err == nil {
				return tm.UTC().Format(time.RFC1123Z)
			}
		}
		return s
	case float64:
		sec := int64(t)
		if t > 1e12 {
			sec = int64(t / 1000)
		}
		return time.Unix(sec, 0).UTC().Format(time.RFC1123Z)
	default:
		return ""
	}
}
