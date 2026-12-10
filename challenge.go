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

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

const chromeFeedCacheTTL = 30 * time.Minute

func chromeProfileDir() string {
	dir := filepath.Join(dataDir(), "chrome-cf-profile")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func isCloudflareChallenge(status int, h http.Header, body []byte) bool {
	text := string(body)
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
	server := strings.ToLower(h.Get("Server"))
	if strings.Contains(server, "cloudflare") && (status == 403 || status == 503 || status == 429) {
		return true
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

func fetchURLInBrowser(ctx context.Context, pageURL string) (*browserFetchResult, error) {
	var raw string
	js := fmt.Sprintf(`(async () => {
  const r = await fetch(%q, {
    credentials: 'include',
    cache: 'no-store',
    headers: {
      'Accept': 'application/rss+xml, application/atom+xml, application/xml, text/xml, */*'
    }
  });
  const text = await r.text();
  return JSON.stringify({
    status: r.status,
    ct: r.headers.get('content-type') || '',
    text: text
  });
})()`, pageURL)
	if err := chromedp.Evaluate(js, &raw).Do(ctx); err != nil {
		return nil, err
	}
	var payload struct {
		Status int    `json:"status"`
		CT     string `json:"ct"`
		Text   string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("parse browser fetch result: %w", err)
	}
	return &browserFetchResult{
		Body:        []byte(payload.Text),
		ContentType: payload.CT,
		StatusCode:  payload.Status,
	}, nil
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

func pageLooksClear(ctx context.Context) (bool, error) {
	var body string
	if err := chromedp.Evaluate(`document.documentElement ? document.documentElement.outerHTML : ""`, &body).Do(ctx); err != nil {
		return false, err
	}
	if body == "" || looksLikeChallengeHTML(body) {
		return false, nil
	}
	return true, nil
}

func waitPageClear(ctx context.Context, deadline time.Time) error {
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		ok, err := pageLooksClear(ctx)
		if err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if ok {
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

// cfBrowser keeps one headed Chrome process alive so clearance survives polls.
type cfBrowser struct {
	mu            sync.Mutex
	allocCancel   context.CancelFunc
	browserCtx    context.Context
	browserCancel context.CancelFunc
	tabs          map[string]context.Context    // host -> parked tab
	tabCancels    map[string]context.CancelFunc // host -> cancel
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

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.UserDataDir(chromeProfileDir()),
		chromedp.Flag("headless", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.UserAgent("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36"),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
	)
	if u := appSettings.get().proxyURLParsed(); u != nil {
		opts = append(opts, chromedp.ProxyServer(u.String()))
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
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

func (b *cfBrowser) ensureHostTabLocked(host, origin string) (context.Context, error) {
	if tab, ok := b.tabs[host]; ok && tab.Err() == nil {
		return tab, nil
	}
	b.dropTabLocked(host)

	tabCtx, tabCancel := chromedp.NewContext(b.browserCtx)
	if err := chromedp.Run(tabCtx, network.Enable(), chromedp.Navigate(origin)); err != nil {
		tabCancel()
		return nil, err
	}
	b.tabs[host] = tabCtx
	b.tabCancels[host] = tabCancel
	return tabCtx, nil
}

// fetchInPersistentChrome uses a long-lived headed Chrome. Prefers silent
// same-origin fetch from a parked tab; only navigates (and prompts) when CF blocks.
func (b *cfBrowser) fetchInPersistentChrome(targetURL string, jar http.CookieJar, state *challengeState) (*browserFetchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.ensureLocked(); err != nil {
		return nil, err
	}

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

	// Silent path: reuse clearance via fetch() without Navigate (no window flash).
	if clear, _ := pageLooksClear(tabCtx); clear {
		fr, ferr := fetchURLInBrowser(tabCtx, targetURL)
		if ferr == nil && fr != nil && !looksLikeChallengeHTML(string(fr.Body)) && fr.StatusCode != 403 {
			syncCookies(tabCtx, jar, targetURL)
			appLogs.Emit("info", "proxy", "Cloudflare: silent Chrome fetch (no prompt)")
			return fr, nil
		}
	}

	if state != nil {
		state.begin(targetURL)
	}
	appLogs.Emit("info", "proxy", "Cloudflare: need human verify · "+targetURL)

	runCtx, timeoutCancel := context.WithTimeout(tabCtx, waitFor)
	defer timeoutCancel()

	var result *browserFetchResult
	err = chromedp.Run(runCtx,
		chromedp.Navigate(targetURL),
		chromedp.ActionFunc(func(ctx context.Context) error {
			if err := waitPageClear(ctx, deadline); err != nil {
				return fmt.Errorf("cloudflare challenge timed out after %s", waitFor)
			}
			syncCookies(ctx, jar, targetURL)

			for time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
				fr, err := fetchURLInBrowser(ctx, targetURL)
				if err != nil {
					time.Sleep(time.Second)
					continue
				}
				if looksLikeChallengeHTML(string(fr.Body)) || fr.StatusCode == 403 {
					time.Sleep(time.Second)
					continue
				}
				result = fr
				appLogs.Emit("info", "proxy", "Cloudflare: human verification completed")
				// Park tab on origin so later polls can silent-fetch.
				_ = chromedp.Navigate(origin).Do(ctx)
				_ = waitPageClear(ctx, time.Now().Add(30*time.Second))
				return nil
			}
			return fmt.Errorf("cloudflare challenge timed out after %s", waitFor)
		}),
	)

	if state != nil {
		if err != nil {
			state.end(err.Error())
		} else {
			state.end("")
		}
	}
	if err != nil {
		b.dropTabLocked(host)
		if b.browserCtx != nil && b.browserCtx.Err() != nil {
			b.resetLocked()
		}
		return nil, err
	}
	return result, nil
}

// oneShotChrome opens a one-off Chrome window and copies cookies into jar.
func oneShotChrome(targetURL string, jar http.CookieJar, state *challengeState) error {
	if state != nil {
		state.begin(targetURL)
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.UserDataDir(chromeProfileDir()),
		chromedp.Flag("headless", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.UserAgent("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36"),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
	)
	if u := appSettings.get().proxyURLParsed(); u != nil {
		opts = append(opts, chromedp.ProxyServer(u.String()))
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer allocCancel()
	taskCtx, taskCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(chromedpErrorf(targetURL)))
	defer taskCancel()
	taskCtx, timeoutCancel := context.WithTimeout(taskCtx, 5*time.Minute)
	defer timeoutCancel()

	err := chromedp.Run(taskCtx,
		network.Enable(),
		chromedp.Navigate(targetURL),
		chromedp.ActionFunc(func(ctx context.Context) error {
			deadline := time.Now().Add(5 * time.Minute)
			if err := waitPageClear(ctx, deadline); err != nil {
				return fmt.Errorf("cloudflare challenge timed out after 5 minutes")
			}
			syncCookies(ctx, jar, targetURL)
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
