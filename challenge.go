package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

const chromeFeedCacheTTL = 30 * time.Minute

// Prefer RSS/Atom over HTML for content-negotiating URLs (e.g. same path returns
// HTML in a browser, feed XML when Accept asks for rss/atom/xml).
const rssAcceptHeader = "application/rss+xml, application/atom+xml, application/xml, text/xml, */*"

func setRSSAcceptHeaders(ctx context.Context) error {
	return network.SetExtraHTTPHeaders(network.Headers{
		"Accept": rssAcceptHeader,
	}).Do(ctx)
}

func clearExtraHTTPHeaders(ctx context.Context) error {
	return network.SetExtraHTTPHeaders(network.Headers{}).Do(ctx)
}

func chromeProfileDir() string {
	dir := filepath.Join(dataDir(), "chrome-cf-profile")
	_ = os.MkdirAll(dir, 0o755)
	prepareChromeProfile(dir)
	return dir
}

// prepareChromeProfile quiets translate / crash-restore UI in the persistent profile.
func prepareChromeProfile(userDataDir string) {
	prefPath := filepath.Join(userDataDir, "Default", "Preferences")
	prefs := map[string]any{}
	if b, err := os.ReadFile(prefPath); err == nil {
		_ = json.Unmarshal(b, &prefs)
	}
	setPref := func(path []string, val any) {
		cur := prefs
		for i, key := range path {
			if i == len(path)-1 {
				cur[key] = val
				return
			}
			next, _ := cur[key].(map[string]any)
			if next == nil {
				next = map[string]any{}
				cur[key] = next
			}
			cur = next
		}
	}
	setPref([]string{"translate", "enabled"}, false)
	setPref([]string{"browser", "translate", "enabled"}, false)
	setPref([]string{"profile", "exit_type"}, "Normal")
	setPref([]string{"profile", "exited_cleanly"}, true)
	_ = os.MkdirAll(filepath.Dir(prefPath), 0o755)
	if b, err := json.Marshal(prefs); err == nil {
		_ = os.WriteFile(prefPath, b, 0o644)
	}
}

func isCloudflareChallenge(status int, h http.Header, body []byte) bool {
	text := string(body)
	if isCloudflareBlocked(text) {
		return true
	}
	markers := []string{
		"Just a moment...",
		"cf-browser-verification",
		"challenge-platform",
		"Checking your browser before accessing",
		"cdn-cgi/challenge",
		"_cf_chl_",
		"Attention Required! | Cloudflare",
		"Enable JavaScript and cookies to continue",
	}
	for _, m := range markers {
		if strings.Contains(text, m) {
			return true
		}
	}
	// Do not treat 429 as a challenge — rsshub often rate-limits after CF passes.
	server := strings.ToLower(h.Get("Server"))
	if strings.Contains(server, "cloudflare") && (status == 403 || status == 503) {
		if len(body) == 0 || strings.Contains(strings.ToLower(text), "cloudflare") {
			return true
		}
	}
	return false
}

// isCloudflareBlocked is a permanent WAF/IP ban page — not solvable by human verify.
func isCloudflareBlocked(body string) bool {
	markers := []string{
		"Sorry, you have been blocked",
		"You are unable to access",
		"has banned you from accessing this site",
		"Access denied |",
	}
	for _, m := range markers {
		if strings.Contains(body, m) {
			return true
		}
	}
	return false
}

func looksLikeChallengeHTML(body string) bool {
	return isCloudflareChallenge(403, http.Header{}, []byte(body))
}

func applyCookiesToJar(jar http.CookieJar, pageURL string, cookies []*network.Cookie) error {
	u, err := url.Parse(pageURL)
	if err != nil {
		return err
	}
	var httpCookies []*http.Cookie
	for _, c := range cookies {
		hc := &http.Cookie{
			Name:     c.Name,
			Value:    c.Value,
			Path:     c.Path,
			Domain:   c.Domain,
			Secure:   c.Secure,
			HttpOnly: c.HTTPOnly,
		}
		if c.Expires > 0 {
			hc.Expires = time.Unix(int64(c.Expires), 0)
		}
		httpCookies = append(httpCookies, hc)
	}
	jar.SetCookies(u, httpCookies)
	return nil
}

// browserFetchResult is a response body obtained inside the Chrome session.
type browserFetchResult struct {
	Body        []byte
	ContentType string
	StatusCode  int
}

type cachedFeed struct {
	Body        []byte
	ContentType string
	StatusCode  int
	Until       time.Time
}

var (
	feedCacheMu sync.Mutex
	feedCache   = map[string]cachedFeed{}

	chromeHostsMu sync.Mutex
	chromeHosts   = map[string]struct{}{}

	feedFlightMu sync.Mutex
	feedFlight   = map[string]*feedCall{}
)

type feedCall struct {
	done chan struct{}
	res  *browserFetchResult
	err  error
}

func getCachedFeed(rawURL string) *browserFetchResult {
	feedCacheMu.Lock()
	defer feedCacheMu.Unlock()
	c, ok := feedCache[rawURL]
	if !ok || time.Now().After(c.Until) {
		if ok {
			delete(feedCache, rawURL)
		}
		return nil
	}
	return &browserFetchResult{
		Body:        append([]byte(nil), c.Body...),
		ContentType: c.ContentType,
		StatusCode:  c.StatusCode,
	}
}

func putCachedFeed(rawURL string, r *browserFetchResult) {
	if r == nil || len(r.Body) == 0 {
		return
	}
	// Cache successful clearance results, including non-2xx like 429 rate limits.
	if looksLikeChallengeHTML(string(r.Body)) {
		return
	}
	feedCacheMu.Lock()
	defer feedCacheMu.Unlock()
	feedCache[rawURL] = cachedFeed{
		Body:        append([]byte(nil), r.Body...),
		ContentType: r.ContentType,
		StatusCode:  r.StatusCode,
		Until:       time.Now().Add(chromeFeedCacheTTL),
	}
}

func markChromeHost(host string) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return
	}
	chromeHostsMu.Lock()
	chromeHosts[host] = struct{}{}
	chromeHostsMu.Unlock()
}

func isChromeHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	chromeHostsMu.Lock()
	_, ok := chromeHosts[host]
	chromeHostsMu.Unlock()
	return ok
}

func chromeAllocatorOpts() []chromedp.ExecAllocatorOption {
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.UserDataDir(chromeProfileDir()),
		chromedp.Flag("headless", false),
		// false omits --enable-automation (avoids "controlled by automation" infobar).
		chromedp.Flag("enable-automation", false),
		// Do not use --disable-blink-features=AutomationControlled: Chrome shows a
		// bad-flags infobar that anti-bot checks can see. hideWebdriver covers this.
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.Flag("hide-crash-restore-bubble", true),
		chromedp.Flag("disable-crash-reporter", true),
		// Override defaults so Translate stays off on newer Chrome builds.
		chromedp.Flag("disable-features", "site-per-process,Translate,BlinkGenPropertyTrees"),
		// Use the real installed Chrome UA (do not spoof an old version).
	)
	if u := appSettings.get().proxyURLParsed(); u != nil {
		opts = append(opts, chromedp.ProxyServer(u.String()))
	}
	return opts
}

func hideWebdriver(ctx context.Context) error {
	_, err := page.AddScriptToEvaluateOnNewDocument(
		`Object.defineProperty(navigator, 'webdriver', { get: () => undefined });`,
	).Do(ctx)
	return err
}

// readDocumentResult reads the current navigated document (no second fetch()).
// A post-challenge fetch() often gets a fresh CF 403 under automation.
func readDocumentResult(ctx context.Context, statusHint int) (*browserFetchResult, error) {
	var raw string
	js := `(() => {
  const el = document.documentElement;
  if (!el) return JSON.stringify({ text: '', ct: '', title: '' });
  const ct = document.contentType || '';
  let text = '';
  if (ct.includes('xml') || el.localName === 'rss' || el.localName === 'feed' || el.localName === 'rdf:RDF') {
    text = new XMLSerializer().serializeToString(el);
  } else {
    text = el.outerHTML || '';
  }
  return JSON.stringify({ text: text, ct: ct, title: document.title || '' });
})()`
	if err := chromedp.Evaluate(js, &raw).Do(ctx); err != nil {
		return nil, err
	}
	var payload struct {
		Text  string `json:"text"`
		CT    string `json:"ct"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("parse document result: %w", err)
	}
	if payload.Text == "" {
		return nil, fmt.Errorf("empty document")
	}
	status := statusHint
	if status == 0 {
		status = 200
	}
	if looksLikeChallengeHTML(payload.Text) {
		status = 403
	} else if status == 200 {
		lower := strings.ToLower(payload.Text)
		if strings.Contains(lower, "too many requests") || payload.Title == "429" ||
			strings.Contains(payload.Title, "429") {
			status = 429
		}
	}
	ct := payload.CT
	if ct == "" {
		if strings.Contains(payload.Text, "<rss") || strings.Contains(payload.Text, "<feed") {
			ct = "application/xml; charset=utf-8"
		} else {
			ct = "text/html; charset=utf-8"
		}
	}
	return &browserFetchResult{
		Body:        []byte(payload.Text),
		ContentType: ct,
		StatusCode:  status,
	}, nil
}

func pageLooksClear(ctx context.Context) (bool, error) {
	fr, err := readDocumentResult(ctx, 0)
	if err != nil {
		return false, err
	}
	body := string(fr.Body)
	if isCloudflareBlocked(body) {
		return false, fmt.Errorf("cloudflare blocked access")
	}
	return !looksLikeChallengeHTML(body), nil
}

func waitPageClear(ctx context.Context, deadline time.Time) error {
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		fr, err := readDocumentResult(ctx, 0)
		if err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		body := string(fr.Body)
		if isCloudflareBlocked(body) {
			return fmt.Errorf("cloudflare blocked access")
		}
		if !looksLikeChallengeHTML(body) {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("cloudflare challenge timed out")
}

func syncCookies(ctx context.Context, jar http.CookieJar, pageURL string) {
	if jar == nil {
		return
	}
	cks, err := network.GetCookies().Do(ctx)
	if err != nil {
		return
	}
	_ = applyCookiesToJar(jar, pageURL, cks)
}

func chromedpErrorf(targetURL string) func(string, ...any) {
	return func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		if strings.Contains(msg, "could not unmarshal event") && strings.Contains(msg, "cookiePart") {
			return
		}
		appLogs.Emit("warn", "proxy", "chromedp: "+msg+" · "+targetURL)
	}
}

func originRoot(rawURL string) (string, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", err
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", fmt.Errorf("missing host")
	}
	return u.Scheme + "://" + u.Host + "/", host, nil
}

// navigateCapture loads url via document navigation and reads the document.
// Prefer this over window.fetch — CF often 403s automated fetch after verify.
func navigateCapture(ctx context.Context, targetURL string, deadline time.Time) (*browserFetchResult, error) {
	var (
		mu     sync.Mutex
		status int64
	)
	chromedp.ListenTarget(ctx, func(ev interface{}) {
		e, ok := ev.(*network.EventResponseReceived)
		if !ok || e.Type != network.ResourceTypeDocument {
			return
		}
		mu.Lock()
		status = e.Response.Status
		mu.Unlock()
	})

	if err := hideWebdriver(ctx); err != nil {
		return nil, err
	}
	// Chrome document navigation defaults to Accept: text/html; override so
	// content-negotiating feed URLs return RSS/XML instead of an HTML page.
	if err := setRSSAcceptHeaders(ctx); err != nil {
		return nil, err
	}
	defer func() { _ = clearExtraHTTPHeaders(ctx) }()

	if err := chromedp.Navigate(targetURL).Do(ctx); err != nil {
		return nil, err
	}
	// Navigate raises Chrome; when front display is off, tuck it away immediately
	// so the user's current window stays on top (Wayland often can't restore focus).
	minimizeChromeBackground(ctx)
	if err := waitPageClear(ctx, deadline); err != nil {
		return nil, err
	}

	mu.Lock()
	st := int(status)
	mu.Unlock()

	fr, err := readDocumentResult(ctx, st)
	if err != nil {
		return nil, err
	}
	if isCloudflareBlocked(string(fr.Body)) {
		return nil, fmt.Errorf("cloudflare blocked access")
	}
	if looksLikeChallengeHTML(string(fr.Body)) {
		return nil, fmt.Errorf("still challenged after navigation")
	}
	return fr, nil
}

// cfBrowser keeps one headed Chrome process alive so clearance survives polls.
type cfBrowser struct {
	mu            sync.Mutex
	allocCancel   context.CancelFunc
	browserCtx    context.Context
	browserCancel context.CancelFunc
	tabs          map[string]context.Context
	tabCancels    map[string]context.CancelFunc
}

var appCFBrowser = cfBrowser{
	tabs:       map[string]context.Context{},
	tabCancels: map[string]context.CancelFunc{},
}

func (b *cfBrowser) ensureLocked() error {
	if b.browserCtx != nil && b.browserCtx.Err() == nil {
		return nil
	}
	b.resetLocked()

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), chromeAllocatorOpts()...)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(chromedpErrorf("(browser)")))
	if err := chromedp.Run(browserCtx); err != nil {
		allocCancel()
		browserCancel()
		return fmt.Errorf("start chrome: %w", err)
	}
	b.allocCancel = allocCancel
	b.browserCtx = browserCtx
	b.browserCancel = browserCancel
	appLogs.Emit("info", "proxy", "Cloudflare: started persistent Chrome session")
	return nil
}

func (b *cfBrowser) resetLocked() {
	for host, cancel := range b.tabCancels {
		cancel()
		delete(b.tabCancels, host)
		delete(b.tabs, host)
	}
	if b.browserCancel != nil {
		b.browserCancel()
	}
	if b.allocCancel != nil {
		b.allocCancel()
	}
	b.browserCtx = nil
	b.browserCancel = nil
	b.allocCancel = nil
}

func (b *cfBrowser) dropTabLocked(host string) {
	if cancel, ok := b.tabCancels[host]; ok {
		cancel()
		delete(b.tabCancels, host)
	}
	delete(b.tabs, host)
}

func challengeCloseDelay() time.Duration {
	sec := appSettings.get().ChallengeCloseDelaySec
	if sec < 0 {
		sec = 0
	}
	if sec > 60 {
		sec = 60
	}
	return time.Duration(sec) * time.Second
}

// finishHumanTabLocked waits the configured delay, then closes the host tab
// (and quits Chrome if no tabs remain). Caller must hold b.mu.
func (b *cfBrowser) finishHumanTabLocked(host string) {
	if d := challengeCloseDelay(); d > 0 {
		time.Sleep(d)
	}
	b.dropTabLocked(host)
	if len(b.tabs) == 0 {
		b.resetLocked()
	}
}

func (b *cfBrowser) ensureHostTabLocked(host, origin string) (context.Context, error) {
	if tab, ok := b.tabs[host]; ok && tab.Err() == nil {
		return tab, nil
	}
	b.dropTabLocked(host)

	tabCtx, tabCancel, err := b.newHostTabLocked()
	if err != nil {
		return nil, err
	}
	if err := chromedp.Run(tabCtx,
		network.Enable(),
		chromedp.ActionFunc(hideWebdriver),
		chromedp.Navigate(origin),
	); err != nil {
		tabCancel()
		return nil, err
	}
	b.tabs[host] = tabCtx
	b.tabCancels[host] = tabCancel
	return tabCtx, nil
}

// minimizeChromeBackground minimizes the Chrome window when challengeFrontDisplay
// is off. More reliable than OS focus restore (esp. Wayland without xdotool).
// Uses .Do directly so it is safe inside an existing chromedp action.
func minimizeChromeBackground(ctx context.Context) {
	if ctx == nil || appSettings.get().ChallengeFrontDisplay {
		return
	}
	wid, _, err := browser.GetWindowForTarget().Do(ctx)
	if err != nil {
		return
	}
	_ = browser.SetWindowBounds(wid, &browser.Bounds{
		WindowState: browser.WindowStateMinimized,
	}).Do(ctx)
}

// newHostTabLocked creates a tab; with challengeFrontDisplay off, use background
// so Chrome does not raise itself when opening the verification page.
func (b *cfBrowser) newHostTabLocked() (context.Context, context.CancelFunc, error) {
	if !appSettings.get().ChallengeFrontDisplay {
		var tid target.ID
		err := chromedp.Run(b.browserCtx, chromedp.ActionFunc(func(ctx context.Context) error {
			id, err := target.CreateTarget("about:blank").WithBackground(true).Do(ctx)
			if err != nil {
				return err
			}
			tid = id
			return nil
		}))
		if err != nil {
			return nil, nil, err
		}
		tabCtx, tabCancel := chromedp.NewContext(b.browserCtx, chromedp.WithTargetID(tid))
		return tabCtx, tabCancel, nil
	}
	tabCtx, tabCancel := chromedp.NewContext(b.browserCtx)
	return tabCtx, tabCancel, nil
}

// fetchInPersistentChrome navigates for the feed body (no window.fetch).
// Human prompt only while the document still shows a CF challenge.
func (b *cfBrowser) fetchInPersistentChrome(targetURL string, jar http.CookieJar, state *challengeState) (*browserFetchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Keep focus on the user's current window for the whole Chrome session when
	// front display is off (launch, new tab, and Navigate all tend to raise).
	stopFocus := beginChallengeFocusGuard()
	defer func() { stopFocus() }()

	if err := b.ensureLocked(); err != nil {
		return nil, err
	}
	minimizeChromeBackground(b.browserCtx)

	origin, host, err := originRoot(targetURL)
	if err != nil {
		return nil, err
	}

	waitFor := 5 * time.Minute
	deadline := time.Now().Add(waitFor)

	tabCtx, err := b.ensureHostTabLocked(host, origin)
	if err != nil {
		return nil, err
	}
	minimizeChromeBackground(tabCtx)

	runCtx, timeoutCancel := context.WithTimeout(tabCtx, waitFor)
	defer timeoutCancel()

	// Probe without declaring human challenge yet: Navigate may auto-pass with cookies.
	challenged := false
	if clear, _ := pageLooksClear(runCtx); !clear {
		challenged = true
	}

	// Quick silent attempt: navigate to feed; if cookies still valid, no UI prompt.
	if !challenged {
		appLogs.Emit("info", "proxy", "Cloudflare: silent Navigate capture "+targetURL)
		fr, err := navigateCapture(runCtx, targetURL, time.Now().Add(45*time.Second))
		minimizeChromeBackground(runCtx)
		if err == nil && fr != nil && !looksLikeChallengeHTML(string(fr.Body)) {
			syncCookies(runCtx, jar, targetURL)
			_ = chromedp.Navigate(origin).Do(runCtx)
			minimizeChromeBackground(runCtx)
			appLogs.Emit("info", "proxy", "Cloudflare: silent capture OK · status="+fmt.Sprintf("%d", fr.StatusCode))
			return fr, nil
		}
		challenged = true
	}

	if state != nil {
		state.begin(targetURL)
	}
	// Refresh focus restore: Navigate for human verify often raises Chrome again.
	stopFocus()
	stopFocus = beginChallengeFocusGuard()
	appLogs.Emit("info", "proxy", "Cloudflare: need human verify · "+targetURL)

	var result *browserFetchResult
	err = chromedp.Run(runCtx, chromedp.ActionFunc(func(ctx context.Context) error {
		fr, err := navigateCapture(ctx, targetURL, deadline)
		if err != nil {
			return err
		}
		if looksLikeChallengeHTML(string(fr.Body)) {
			return fmt.Errorf("cloudflare challenge persisted")
		}
		syncCookies(ctx, jar, targetURL)
		result = fr
		appLogs.Emit("info", "proxy", "Cloudflare: human verification completed · status="+fmt.Sprintf("%d", fr.StatusCode))
		return nil
	}))

	if state != nil {
		if err != nil {
			state.end(err.Error())
		} else {
			state.end("")
		}
	}
	// Success or fail: brief delay so the result is visible, then close the tab.
	b.finishHumanTabLocked(host)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// oneShotChrome opens a one-off Chrome window and copies cookies into jar.
func oneShotChrome(targetURL string, jar http.CookieJar, state *challengeState) error {
	if state != nil {
		state.begin(targetURL)
	}
	stopFocus := beginChallengeFocusGuard()
	defer stopFocus()
	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), chromeAllocatorOpts()...)
	defer allocCancel()
	taskCtx, taskCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(chromedpErrorf(targetURL)))
	defer taskCancel()
	taskCtx, timeoutCancel := context.WithTimeout(taskCtx, 5*time.Minute)
	defer timeoutCancel()

	err := chromedp.Run(taskCtx,
		network.Enable(),
		chromedp.ActionFunc(hideWebdriver),
		chromedp.ActionFunc(setRSSAcceptHeaders),
		chromedp.Navigate(targetURL),
		chromedp.ActionFunc(func(ctx context.Context) error {
			minimizeChromeBackground(ctx)
			deadline := time.Now().Add(5 * time.Minute)
			if err := waitPageClear(ctx, deadline); err != nil {
				return err
			}
			syncCookies(ctx, jar, targetURL)
			_ = clearExtraHTTPHeaders(ctx)
			return nil
		}),
	)
	if state != nil {
		if err != nil {
			state.end(err.Error())
		} else {
			state.end("")
		}
	}
	if d := challengeCloseDelay(); d > 0 {
		time.Sleep(d)
	}
	return err
}

func doCloudflareChromeFetch(targetURL string, jar http.CookieJar, state *challengeState) (*browserFetchResult, error) {
	if cached := getCachedFeed(targetURL); cached != nil {
		appLogs.Emit("info", "proxy", "Cloudflare: serving cached feed")
		return cached, nil
	}
	appLogs.Emit("info", "proxy", "Cloudflare: persistent Chrome fetch "+targetURL)
	res, err := appCFBrowser.fetchInPersistentChrome(targetURL, jar, state)
	if err != nil {
		return nil, err
	}
	putCachedFeed(targetURL, res)
	if u, err := url.Parse(targetURL); err == nil {
		markChromeHost(u.Hostname())
	}
	return res, nil
}

// resolveCloudflareChallenge prefers persistent Chrome + feed cache when
// fetchInBrowser is set. Coalesces concurrent polls for the same URL.
func resolveCloudflareChallenge(targetURL string, jar http.CookieJar, state *challengeState, fetchInBrowser bool) (*browserFetchResult, error) {
	if !fetchInBrowser {
		appLogs.Emit("warn", "proxy", "Cloudflare challenge — opening browser: "+targetURL)
		if err := oneShotChrome(targetURL, jar, state); err != nil {
			return nil, err
		}
		return nil, nil
	}

	feedFlightMu.Lock()
	if c, ok := feedFlight[targetURL]; ok {
		feedFlightMu.Unlock()
		<-c.done
		if c.err != nil {
			return nil, c.err
		}
		if c.res == nil {
			return nil, fmt.Errorf("empty chrome fetch result")
		}
		return &browserFetchResult{
			Body:        append([]byte(nil), c.res.Body...),
			ContentType: c.res.ContentType,
			StatusCode:  c.res.StatusCode,
		}, nil
	}
	c := &feedCall{done: make(chan struct{})}
	feedFlight[targetURL] = c
	feedFlightMu.Unlock()

	res, err := doCloudflareChromeFetch(targetURL, jar, state)
	c.res, c.err = res, err
	close(c.done)

	feedFlightMu.Lock()
	delete(feedFlight, targetURL)
	feedFlightMu.Unlock()

	return res, err
}

func isClientCancel(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "context canceled") || strings.Contains(msg, "context deadline")
}

func newCookieJar() http.CookieJar {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil
	}
	return jar
}
