package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const autoFetchServeLimit = 20

type autoFeed struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Source    string `json:"source,omitempty"` // opml | api
	FailCount int    `json:"failCount,omitempty"`
	LastFetch int64  `json:"lastFetch,omitempty"`
	LastError string `json:"lastError,omitempty"`
	ItemCount int    `json:"itemCount,omitempty"`
}

type autoItem struct {
	GUID        string `json:"guid"`
	Title       string `json:"title"`
	Link        string `json:"link"`
	PubDate     string `json:"pubDate,omitempty"`
	PubUnix     int64  `json:"pubUnix,omitempty"`
	Author      string `json:"author,omitempty"`
	Description string `json:"description,omitempty"`
}

type autoFeedStore struct {
	Feeds []autoFeed            `json:"feeds"`
	Items map[string][]autoItem `json:"items"` // key = feed URL
}

type autoFetchService struct {
	mu       sync.Mutex
	store    autoFeedStore
	wake     chan struct{}
	started  bool
	fetching bool
}

var appAutoFetch = newAutoFetchService()

func newAutoFetchService() *autoFetchService {
	s := &autoFetchService{
		store: autoFeedStore{Items: map[string][]autoItem{}},
		wake:  make(chan struct{}, 1),
	}
	s.load()
	return s
}

func autofetchPath() string {
	return filepath.Join(dataDir(), "autofetch.json")
}

func (a *autoFetchService) load() {
	b, err := os.ReadFile(autofetchPath())
	if err != nil {
		return
	}
	var st autoFeedStore
	if err := json.Unmarshal(b, &st); err != nil {
		return
	}
	if st.Items == nil {
		st.Items = map[string][]autoItem{}
	}
	a.store = st
}

func (a *autoFetchService) saveLocked() {
	path := autofetchPath()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if a.store.Items == nil {
		a.store.Items = map[string][]autoItem{}
	}
	b, err := json.MarshalIndent(a.store, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0o600)
}

func (a *autoFetchService) start() {
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return
	}
	a.started = true
	a.mu.Unlock()
	go a.loop()
}

func (a *autoFetchService) onSettings(s Settings) {
	a.start()
	if s.AutoFetchEnabled {
		a.nudge()
	}
}

func (a *autoFetchService) nudge() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *autoFetchService) loop() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-a.wake:
		}
		a.runOnce()
	}
}

func (a *autoFetchService) runOnce() {
	s := appSettings.get()
	if !s.AutoFetchEnabled || !s.CorsEnabled {
		return
	}
	a.mu.Lock()
	if a.fetching {
		a.mu.Unlock()
		return
	}
	a.fetching = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.fetching = false
		a.mu.Unlock()
	}()

	interval := time.Duration(s.AutoFetchIntervalMin) * time.Minute
	now := time.Now().Unix()
	due := a.listDue(s, now, interval)
	if len(due) == 0 {
		return
	}
	batch := s.AutoFetchBatchLimit
	if batch <= 0 {
		batch = 10
	}
	pause := time.Duration(s.AutoFetchBatchIntervalSec) * time.Second
	for i := 0; i < len(due); i += batch {
		end := i + batch
		if end > len(due) {
			end = len(due)
		}
		for _, feedURL := range due[i:end] {
			a.fetchOne(feedURL, s, false)
		}
		if end < len(due) && pause > 0 {
			time.Sleep(pause)
			s = appSettings.get()
			if !s.AutoFetchEnabled {
				return
			}
		}
	}
}

func (a *autoFetchService) listDue(s Settings, now int64, interval time.Duration) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.store.Feeds))
	sec := int64(interval.Seconds())
	for _, f := range a.store.Feeds {
		u, err := url.ParseRequestURI(f.URL)
		if err != nil {
			continue
		}
		host := u.Hostname()
		if !s.corsHostAllowed(host) {
			continue
		}
		if f.LastFetch > 0 && now-f.LastFetch < sec {
			continue
		}
		out = append(out, f.URL)
	}
	return out
}

func (a *autoFetchService) listFeeds() []autoFeed {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]autoFeed, len(a.store.Feeds))
	copy(out, a.store.Feeds)
	for i := range out {
		out[i].ItemCount = len(a.store.Items[out[i].URL])
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].URL < out[j].URL
	})
	return out
}

func (a *autoFetchService) upsertFeed(feedURL, title, source string) {
	feedURL = strings.TrimSpace(feedURL)
	if feedURL == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.store.Feeds {
		if a.store.Feeds[i].URL == feedURL {
			if title != "" {
				a.store.Feeds[i].Title = title
			}
			if source != "" && a.store.Feeds[i].Source == "" {
				a.store.Feeds[i].Source = source
			}
			a.saveLocked()
			return
		}
	}
	a.store.Feeds = append(a.store.Feeds, autoFeed{
		URL:    feedURL,
		Title:  title,
		Source: source,
	})
	a.saveLocked()
}

func (a *autoFetchService) deleteFeed(feedURL string) bool {
	feedURL = strings.TrimSpace(feedURL)
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.store.Feeds[:0]
	found := false
	for _, f := range a.store.Feeds {
		if f.URL == feedURL {
			found = true
			continue
		}
		out = append(out, f)
	}
	if !found {
		return false
	}
	a.store.Feeds = out
	delete(a.store.Items, feedURL)
	a.saveLocked()
	return true
}

func (a *autoFetchService) getItems(feedURL string, limit int) ([]autoItem, string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	items, ok := a.store.Items[feedURL]
	if !ok || len(items) == 0 {
		return nil, "", false
	}
	title := ""
	for _, f := range a.store.Feeds {
		if f.URL == feedURL {
			title = f.Title
			break
		}
	}
	if limit <= 0 || limit > len(items) {
		limit = len(items)
	}
	out := make([]autoItem, limit)
	copy(out, items[:limit])
	return out, title, true
}

func (a *autoFetchService) recordSuccess(feedURL, title string, items []autoItem, historyLimit int, source string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().Unix()
	found := false
	for i := range a.store.Feeds {
		if a.store.Feeds[i].URL == feedURL {
			found = true
			if title != "" {
				a.store.Feeds[i].Title = title
			}
			a.store.Feeds[i].FailCount = 0
			a.store.Feeds[i].LastError = ""
			a.store.Feeds[i].LastFetch = now
			if source != "" && a.store.Feeds[i].Source == "" {
				a.store.Feeds[i].Source = source
			}
			break
		}
	}
	if !found {
		a.store.Feeds = append(a.store.Feeds, autoFeed{
			URL:       feedURL,
			Title:     title,
			Source:    source,
			LastFetch: now,
		})
	}
	merged := mergeAutoItems(a.store.Items[feedURL], items, historyLimit)
	if a.store.Items == nil {
		a.store.Items = map[string][]autoItem{}
	}
	a.store.Items[feedURL] = merged
	a.saveLocked()
}

func (a *autoFetchService) recordFailure(feedURL, errMsg string, s Settings) {
	a.mu.Lock()
	var failCount int
	var host string
	now := time.Now().Unix()
	if u, err := url.ParseRequestURI(feedURL); err == nil {
		host = u.Hostname()
	}
	for i := range a.store.Feeds {
		if a.store.Feeds[i].URL == feedURL {
			a.store.Feeds[i].FailCount++
			a.store.Feeds[i].LastError = errMsg
			a.store.Feeds[i].LastFetch = now
			failCount = a.store.Feeds[i].FailCount
			break
		}
	}
	a.saveLocked()
	a.mu.Unlock()

	if !s.CorsBlacklistEnabled || host == "" {
		return
	}
	tol := s.AutoFetchFaultTolerance
	if tol < 0 {
		tol = 0
	}
	if failCount > tol {
		if appSettings.appendCorsBlacklist(host) {
			appLogs.Emit("warn", "autofetch", "fault tolerance → blacklist "+host+" after "+itoa(failCount)+" fails · "+feedURL)
		}
	}
}

func mergeAutoItems(existing, incoming []autoItem, limit int) []autoItem {
	if limit <= 0 {
		limit = 100
	}
	seen := map[string]struct{}{}
	out := make([]autoItem, 0, len(incoming)+len(existing))
	add := func(it autoItem) {
		key := it.GUID
		if key == "" {
			key = it.Link
		}
		if key == "" {
			key = it.Title + "|" + it.PubDate
		}
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, it)
	}
	for _, it := range incoming {
		add(it)
	}
	for _, it := range existing {
		add(it)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].PubUnix != out[j].PubUnix {
			return out[i].PubUnix > out[j].PubUnix
		}
		return out[i].GUID < out[j].GUID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (a *autoFetchService) fetchOne(feedURL string, s Settings, fromAPI bool) {
	u, err := url.ParseRequestURI(feedURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		a.recordFailure(feedURL, "invalid url", s)
		return
	}
	host := u.Hostname()
	if !s.corsHostAllowed(host) {
		appLogs.Emit("info", "autofetch", "skip filtered host · "+host)
		return
	}
	appLogs.Emit("info", "autofetch", "GET "+feedURL)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	status, ct, body, err := fetchRemoteRSS(ctx, feedURL, "")
	if err != nil {
		appLogs.Emit("error", "autofetch", "fail "+feedURL+": "+err.Error())
		a.recordFailure(feedURL, err.Error(), s)
		return
	}
	if status > 0 && isCorsBlockServerStatus(status) {
		msg := "http " + itoa(status)
		appLogs.Emit("warn", "autofetch", msg+" · "+feedURL)
		a.recordFailure(feedURL, msg, s)
		return
	}
	title, items, err := parseFeedItems(body)
	if err != nil {
		appLogs.Emit("warn", "autofetch", "parse "+feedURL+": "+err.Error())
		a.recordFailure(feedURL, err.Error(), s)
		return
	}
	source := "opml"
	if fromAPI {
		source = "api"
	}
	a.recordSuccess(feedURL, title, items, s.AutoFetchHistoryLimit, source)
	appLogs.Emit("info", "autofetch", "ok "+itoa(len(items))+" items · "+ct+" · "+feedURL)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// --- RSS/Atom parse & build ---

type rssDoc struct {
	Channel struct {
		Title string        `xml:"title"`
		Items []rssItemFull `xml:"item"`
	} `xml:"channel"`
}

type rssItemFull struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        string `xml:"guid"`
	PubDate     string `xml:"pubDate"`
	Author      string `xml:"author"`
	Creator     string `xml:"http://purl.org/dc/elements/1.1/ creator"`
	Description string `xml:"description"`
	Content     string `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
}

type atomDoc struct {
	Title   atomText    `xml:"title"`
	Entries []atomEntry `xml:"entry"`
}

type atomText struct {
	Value string `xml:",chardata"`
}

type atomEntry struct {
	ID        string   `xml:"id"`
	Title     atomText `xml:"title"`
	Published string   `xml:"published"`
	Updated   string   `xml:"updated"`
	Summary   atomText `xml:"summary"`
	Content   atomText `xml:"content"`
	Author    struct {
		Name string `xml:"name"`
	} `xml:"author"`
	Links []atomLink `xml:"link"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

func parseFeedItems(body []byte) (string, []autoItem, error) {
	trim := strings.TrimSpace(string(body))
	if trim == "" {
		return "", nil, errors.New("empty body")
	}
	lower := strings.ToLower(trim)
	if strings.Contains(lower, "<rss") || strings.Contains(lower, "<rdf:rdf") {
		var doc rssDoc
		if err := xml.Unmarshal(body, &doc); err != nil {
			return "", nil, err
		}
		items := make([]autoItem, 0, len(doc.Channel.Items))
		for _, it := range doc.Channel.Items {
			title := strings.TrimSpace(it.Title)
			link := strings.TrimSpace(it.Link)
			guid := strings.TrimSpace(it.GUID)
			if guid == "" {
				guid = link
			}
			if title == "" && link == "" {
				continue
			}
			desc := strings.TrimSpace(it.Description)
			if desc == "" {
				desc = strings.TrimSpace(it.Content)
			}
			author := strings.TrimSpace(it.Author)
			if author == "" {
				author = strings.TrimSpace(it.Creator)
			}
			items = append(items, autoItem{
				GUID:        guid,
				Title:       title,
				Link:        link,
				PubDate:     strings.TrimSpace(it.PubDate),
				PubUnix:     parsePubUnix(it.PubDate),
				Author:      author,
				Description: desc,
			})
		}
		return strings.TrimSpace(doc.Channel.Title), items, nil
	}
	if strings.Contains(lower, "<feed") {
		var doc atomDoc
		if err := xml.Unmarshal(body, &doc); err != nil {
			return "", nil, err
		}
		items := make([]autoItem, 0, len(doc.Entries))
		for _, e := range doc.Entries {
			link := ""
			for _, l := range e.Links {
				if l.Rel == "" || l.Rel == "alternate" {
					link = strings.TrimSpace(l.Href)
					if link != "" {
						break
					}
				}
			}
			if link == "" && len(e.Links) > 0 {
				link = strings.TrimSpace(e.Links[0].Href)
			}
			guid := strings.TrimSpace(e.ID)
			if guid == "" {
				guid = link
			}
			title := strings.TrimSpace(e.Title.Value)
			if title == "" && link == "" {
				continue
			}
			pub := strings.TrimSpace(e.Published)
			if pub == "" {
				pub = strings.TrimSpace(e.Updated)
			}
			desc := strings.TrimSpace(e.Summary.Value)
			if desc == "" {
				desc = strings.TrimSpace(e.Content.Value)
			}
			items = append(items, autoItem{
				GUID:        guid,
				Title:       title,
				Link:        link,
				PubDate:     pub,
				PubUnix:     parsePubUnix(pub),
				Author:      strings.TrimSpace(e.Author.Name),
				Description: desc,
			})
		}
		return strings.TrimSpace(doc.Title.Value), items, nil
	}
	return "", nil, errors.New("unrecognized feed format")
}

func parsePubUnix(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	layouts := []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func buildRSSFromItems(feedURL, title string, items []autoItem) []byte {
	if title == "" {
		title = feedURL
	}
	ch := rssChannel{
		Title:       title,
		Link:        feedURL,
		Description: "Cached by news_tools auto-fetch",
		Items:       make([]rssItem, 0, len(items)),
	}
	for _, it := range items {
		ch.Items = append(ch.Items, rssItem{
			Title:       it.Title,
			Link:        it.Link,
			GUID:        it.GUID,
			PubDate:     it.PubDate,
			Author:      it.Author,
			Description: it.Description,
		})
	}
	out, err := xml.MarshalIndent(rssFeed{Version: "2.0", Channel: ch}, "", "  ")
	if err != nil {
		return nil
	}
	return append([]byte(xml.Header), out...)
}

// --- OPML ---

type opmlDoc struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    opmlHead `xml:"head"`
	Body    opmlBody `xml:"body"`
}

type opmlHead struct {
	Title string `xml:"title"`
}

type opmlBody struct {
	Outlines []opmlOutline `xml:"outline"`
}

type opmlOutline struct {
	Text     string        `xml:"text,attr"`
	Title    string        `xml:"title,attr"`
	Type     string        `xml:"type,attr"`
	XMLURL   string        `xml:"xmlUrl,attr"`
	HTMLURL  string        `xml:"htmlUrl,attr"`
	Outlines []opmlOutline `xml:"outline"`
}

func collectOPMLFeeds(outlines []opmlOutline, into *[]autoFeed) {
	for _, o := range outlines {
		u := strings.TrimSpace(o.XMLURL)
		if u != "" {
			title := strings.TrimSpace(o.Title)
			if title == "" {
				title = strings.TrimSpace(o.Text)
			}
			*into = append(*into, autoFeed{URL: u, Title: title, Source: "opml"})
		}
		if len(o.Outlines) > 0 {
			collectOPMLFeeds(o.Outlines, into)
		}
	}
}

func (a *autoFetchService) importOPML(body []byte) (added int, err error) {
	var doc opmlDoc
	if err := xml.Unmarshal(body, &doc); err != nil {
		return 0, err
	}
	var feeds []autoFeed
	collectOPMLFeeds(doc.Body.Outlines, &feeds)
	a.mu.Lock()
	defer a.mu.Unlock()
	existing := map[string]struct{}{}
	for _, f := range a.store.Feeds {
		existing[f.URL] = struct{}{}
	}
	for _, f := range feeds {
		u, e := url.ParseRequestURI(f.URL)
		if e != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		if _, ok := existing[f.URL]; ok {
			continue
		}
		a.store.Feeds = append(a.store.Feeds, f)
		existing[f.URL] = struct{}{}
		added++
	}
	if added > 0 {
		a.saveLocked()
	}
	return added, nil
}

func (a *autoFetchService) exportOPML() ([]byte, error) {
	a.mu.Lock()
	feeds := make([]autoFeed, len(a.store.Feeds))
	copy(feeds, a.store.Feeds)
	a.mu.Unlock()
	sort.Slice(feeds, func(i, j int) bool { return feeds[i].URL < feeds[j].URL })
	outlines := make([]opmlOutline, 0, len(feeds))
	for _, f := range feeds {
		title := f.Title
		if title == "" {
			title = f.URL
		}
		outlines = append(outlines, opmlOutline{
			Text:   title,
			Title:  title,
			Type:   "rss",
			XMLURL: f.URL,
		})
	}
	doc := opmlDoc{
		Version: "2.0",
		Head:    opmlHead{Title: "news_tools feeds"},
		Body:    opmlBody{Outlines: outlines},
	}
	out, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), out...), nil
}

// --- HTTP handlers ---

func handleAutoFetchFeeds(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"feeds": appAutoFetch.listFeeds()})
	case http.MethodDelete:
		u := strings.TrimSpace(r.URL.Query().Get("url"))
		if u == "" {
			http.Error(w, "missing url", http.StatusBadRequest)
			return
		}
		if !appAutoFetch.deleteFeed(u) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleAutoFetchOPML(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		b, err := appAutoFetch.exportOPML()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="feeds.opml"`)
		_, _ = w.Write(b)
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		added, err := appAutoFetch.importOPML(body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		appAutoFetch.nudge()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "added": added, "feeds": appAutoFetch.listFeeds()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func hasRSSPagination(q url.Values) bool {
	for _, k := range []string{"page", "offset", "limit", "start", "per_page", "pageSize", "page_size"} {
		if strings.TrimSpace(q.Get(k)) != "" {
			return true
		}
	}
	return false
}

// tryServeAutoFetch returns true if the response was written from local cache.
func tryServeAutoFetch(w http.ResponseWriter, r *http.Request, feedURL string) bool {
	s := appSettings.get()
	if !s.AutoFetchEnabled {
		return false
	}
	if hasRSSPagination(r.URL.Query()) {
		return false
	}
	items, title, ok := appAutoFetch.getItems(feedURL, autoFetchServeLimit)
	if !ok {
		return false
	}
	body := buildRSSFromItems(feedURL, title, items)
	if body == nil {
		return false
	}
	logClient(r, "info", "proxy", "RSS autofetch hit · "+itoa(len(items))+" · "+feedURL)
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("X-AutoFetch", "1")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func maybeRecordAPIFeed(feedURL string, status int, body []byte) {
	s := appSettings.get()
	if !s.AutoFetchEnabled || !s.AutoFetchRecordAPI {
		return
	}
	if status > 0 && isCorsBlockServerStatus(status) {
		return
	}
	title, items, err := parseFeedItems(body)
	if err != nil || len(items) == 0 {
		appAutoFetch.upsertFeed(feedURL, "", "api")
		return
	}
	appAutoFetch.recordSuccess(feedURL, title, items, s.AutoFetchHistoryLimit, "api")
}
