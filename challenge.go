package main

import (
	"context"
	"encoding/json"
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

var chromeProfileMu sync.Mutex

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

func chromeAllocatorOpts(headless bool) []chromedp.ExecAllocatorOption {
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.UserDataDir(chromeProfileDir()),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.UserAgent("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36"),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
	)
	if headless {
		opts = append(opts, chromedp.Flag("headless", "new"))
	} else {
		opts = append(opts, chromedp.Flag("headless", false))
	}
	if u := appSettings.get().proxyURLParsed(); u != nil {
		opts = append(opts, chromedp.ProxyServer(u.String()))
	}
	return opts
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

// runChromeFetch navigates in Chrome (optional headed human wait), copies cookies
// to jar, and optionally returns a same-session fetch of targetURL.
// headless+shortTimeout is used to reuse a persisted profile without UI.
func runChromeFetch(parent context.Context, targetURL string, jar http.CookieJar, state *challengeState, headless, fetchInBrowser bool, waitFor time.Duration) (*browserFetchResult, error) {
	chromeProfileMu.Lock()
	defer chromeProfileMu.Unlock()

	if state != nil && !headless {
		state.begin(targetURL)
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(parent, chromeAllocatorOpts(headless)...)
	defer allocCancel()

	taskCtx, taskCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(chromedpErrorf(targetURL)))
	defer taskCancel()

	taskCtx, timeoutCancel := context.WithTimeout(taskCtx, waitFor)
	defer timeoutCancel()

	var result *browserFetchResult
	err := chromedp.Run(taskCtx,
		network.Enable(),
		chromedp.Navigate(targetURL),
		chromedp.ActionFunc(func(ctx context.Context) error {
			deadline := time.Now().Add(waitFor)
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
					if err := applyCookiesToJar(jar, targetURL, cks); err != nil {
						return err
					}
				}
				if !fetchInBrowser {
					return nil
				}

				fr, err := fetchURLInBrowser(ctx, targetURL)
				if err != nil {
					time.Sleep(time.Second)
					continue
				}
				// DOM may clear before clearance is usable; keep waiting.
				if looksLikeChallengeHTML(string(fr.Body)) || fr.StatusCode == 403 {
					time.Sleep(time.Second)
					continue
				}
				result = fr
				return nil
			}
			if headless {
				return fmt.Errorf("chrome profile still challenged")
			}
			return fmt.Errorf("cloudflare challenge timed out after %s", waitFor)
		}),
	)
	if state != nil && !headless {
		if err != nil {
			state.end(err.Error())
		} else {
			state.end("")
		}
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// resolveCloudflareChallenge tries a silent Chrome profile reuse first when
// fetchInBrowser is set, then falls back to a visible human verification window.
func resolveCloudflareChallenge(parent context.Context, targetURL string, jar http.CookieJar, state *challengeState, fetchInBrowser bool) (*browserFetchResult, error) {
	if fetchInBrowser {
		appLogs.Emit("info", "proxy", "Cloudflare: trying saved Chrome profile (headless): "+targetURL)
		res, err := runChromeFetch(parent, targetURL, jar, nil, true, true, 25*time.Second)
		if err == nil && res != nil {
			appLogs.Emit("info", "proxy", "Cloudflare: reused Chrome profile, no human prompt")
			return res, nil
		}
		if err != nil {
			appLogs.Emit("info", "proxy", "Cloudflare: profile reuse failed ("+err.Error()+"), opening browser")
		}
	} else {
		appLogs.Emit("warn", "proxy", "Cloudflare challenge — opening browser: "+targetURL)
	}

	if fetchInBrowser {
		appLogs.Emit("warn", "proxy", "Cloudflare challenge — opening browser: "+targetURL)
	}
	return runChromeFetch(parent, targetURL, jar, state, false, fetchInBrowser, 5*time.Minute)
}

func newCookieJar() http.CookieJar {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil
	}
	return jar
}
