package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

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

// waitCloudflareInBrowser opens a visible Chrome window so the user can pass
// Cloudflare, then stores cookies into jar.
func waitCloudflareInBrowser(parent context.Context, targetURL string, jar http.CookieJar, state *challengeState) error {
	state.begin(targetURL)

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.UserAgent("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36"),
	)
	if u := appSettings.get().proxyURLParsed(); u != nil {
		opts = append(opts, chromedp.ProxyServer(u.String()))
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(parent, opts...)
	defer allocCancel()

	// Old cdproto expects cookiePartitionKey as string; modern Chrome sends an object.
	// That mismatch is harmless noise — skip it. Other chromedp errors keep the feed URL.
	taskCtx, taskCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		if strings.Contains(msg, "could not unmarshal event") && strings.Contains(msg, "cookiePart") {
			return
		}
		appLogs.Emit("warn", "proxy", "chromedp: "+msg+" · "+targetURL)
	}))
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
				if body != "" && !looksLikeChallengeHTML(body) {
					cks, err := network.GetCookies().Do(ctx)
					if err != nil {
						return err
					}
					if jar != nil {
						if err := applyCookiesToJar(jar, targetURL, cks); err != nil {
							return err
						}
					}
					return nil
				}
				time.Sleep(time.Second)
			}
			return fmt.Errorf("cloudflare challenge timed out after 5 minutes")
		}),
	)
	if err != nil {
		state.end(err.Error())
		return err
	}
	state.end("")
	return nil
}

func newCookieJar() http.CookieJar {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil
	}
	return jar
}
