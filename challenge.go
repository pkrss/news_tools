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
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

const chromeFeedCacheTTL = 10 * time.Minute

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
)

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

// cfBrowser keeps one headed Chrome process alive so clearance survives polls.
type cfBrowser struct {
	mu            sync.Mutex
	allocCancel   context.CancelFunc
	browserCtx    context.Context
	browserCancel context.CancelFunc
}

var appCFBrowser cfBrowser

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

func closeTab(ctx context.Context) {
	t := chromedp.FromContext(ctx)
	if t == nil || t.Target == nil {
		return
	}
	_ = target.CloseTarget(t.Target.TargetID).Do(ctx)
}

// fetchInPersistentChrome uses a long-lived headed Chrome. Independent of the
// HTTP request context so client timeouts do not abort verification.
func (b *cfBrowser) fetchInPersistentChrome(targetURL string, jar http.CookieJar, state *challengeState) (*browserFetchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.ensureLocked(); err != nil {
		return nil, err
	}

	// Child tab contexts must not pass BrowserOptions (e.g. WithErrorf).
	tabCtx, tabCancel := chromedp.NewContext(b.browserCtx)
	defer tabCancel()

	waitFor := 5 * time.Minute
	if state != nil {
		state.begin(targetURL)
	}
	tabCtx, timeoutCancel := context.WithTimeout(tabCtx, waitFor)
	defer timeoutCancel()

	var result *browserFetchResult
	err := chromedp.Run(tabCtx,
		network.Enable(),
		chromedp.Navigate(targetURL),
		chromedp.ActionFunc(func(ctx context.Context) error {
			deadline := time.Now().Add(waitFor)
			challenged := false
			for time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				default:
				}

				var body string
				if err := chromedp.Evaluate(`document.documentElement ? document.documentElement.outerHTML : ""`, &body).Do(ctx); err != nil {
					time.Sleep(500 * time.Millisecond)
					continue
				}
				if body == "" || looksLikeChallengeHTML(body) {
					challenged = true
					time.Sleep(time.Second)
					continue
				}

				cks, err := network.GetCookies().Do(ctx)
				if err != nil {
					return err
				}
				if jar != nil {
					_ = applyCookiesToJar(jar, targetURL, cks)
				}

				fr, err := fetchURLInBrowser(ctx, targetURL)
				if err != nil {
					time.Sleep(time.Second)
					continue
				}
				if looksLikeChallengeHTML(string(fr.Body)) || fr.StatusCode == 403 {
					challenged = true
					time.Sleep(time.Second)
					continue
				}
				if challenged {
					appLogs.Emit("info", "proxy", "Cloudflare: human verification completed")
				} else {
					appLogs.Emit("info", "proxy", "Cloudflare: reused persistent Chrome (no prompt)")
				}
				result = fr
				return nil
			}
			return fmt.Errorf("cloudflare challenge timed out after %s", waitFor)
		}),
	)
	closeTab(tabCtx)

	if state != nil {
		if err != nil {
			state.end(err.Error())
		} else {
			state.end("")
		}
	}
	if err != nil {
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
			for time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
				var body string
				if err := chromedp.Evaluate(`document.documentElement ? document.documentElement.outerHTML : ""`, &body).Do(ctx); err != nil {
					time.Sleep(500 * time.Millisecond)
					continue
				}
				if body == "" || looksLikeChallengeHTML(body) {
					time.Sleep(time.Second)
					continue
				}
				cks, err := network.GetCookies().Do(ctx)
				if err != nil {
					return err
				}
				if jar != nil {
					return applyCookiesToJar(jar, targetURL, cks)
				}
				return nil
			}
			return fmt.Errorf("cloudflare challenge timed out after 5 minutes")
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

// resolveCloudflareChallenge prefers persistent Chrome + feed cache when
// fetchInBrowser is set. Never binds to the HTTP request context.
func resolveCloudflareChallenge(targetURL string, jar http.CookieJar, state *challengeState, fetchInBrowser bool) (*browserFetchResult, error) {
	if fetchInBrowser {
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

	appLogs.Emit("warn", "proxy", "Cloudflare challenge — opening browser: "+targetURL)
	if err := oneShotChrome(targetURL, jar, state); err != nil {
		return nil, err
	}
	return nil, nil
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
