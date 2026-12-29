package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed web/*
var webFS embed.FS

var (
	appSettings  = newSettingsStore()
	appJar       = newCookieJar()
	appChallenge challengeState
	appLogs      = newLogHub()
	appRate      = newRateLimiter()
)

func corsOriginDeniedResponse(w http.ResponseWriter, r *http.Request, origin string) {
	logClient(r, "warn", "settings", "origin rejected "+r.Method+" "+r.URL.Path+" · "+origin)
	writeJSON(w, http.StatusForbidden, map[string]any{
		"error":   "origin_forbidden",
		"message": "cross-origin request blocked by allowed domains",
		"origin":  origin,
	})
}

func withCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := appSettings.get()
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		w.Header().Add("Vary", "Origin")
		if s.CorsAllowedDomainsEnabled {
			if !corsOriginAllowed(r, s) {
				corsOriginDeniedResponse(w, r, origin)
				return
			}
			if origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}
		} else {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		// Chrome Private Network Access: https://news.pkrss.com → http://127.0.0.1
		w.Header().Set("Access-Control-Allow-Private-Network", "true")
		w.Header().Set("Access-Control-Expose-Headers", "X-TTS-Engine, X-TTS-Voice, X-TTS-Lang")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"service": "pkrss-local-helper",
	})
}

func handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, appSettings.get())
	case http.MethodPost:
		var s Settings
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		if bad := invalidIPEntries(s.IPBlacklist, s.IPWhitelist); len(bad) > 0 {
			if len(bad) > 8 {
				bad = append(bad[:8], "…")
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_ip",
				"message": "invalid IP or CIDR: " + strings.Join(bad, ", "),
			})
			return
		}
		if next := normalizeSettings(s); !next.ipAllowed(requestIP(r)) {
			ip := clientIP(r)
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "ip_filter_lockout",
				"message": "refusing to save: this rule would block your current IP " + ip,
				"ip":      ip,
			})
			return
		}
		prev := appSettings.get()
		saved := appSettings.set(s)
		appLogs.Emit("info", "settings", saved.summary())
		proxyChanged := prev.ProxyEnabled != saved.ProxyEnabled || prev.ProxyURL != saved.ProxyURL
		if proxyChanged || prev.TranslateMaxCachedModels != saved.TranslateMaxCachedModels {
			appArgos.mu.Lock()
			appArgos.closeLocked()
			appArgos.mu.Unlock()
		}
		if proxyChanged || prev.TTSMaxCachedModels != saved.TTSMaxCachedModels || prev.TTSNumThreads != saved.TTSNumThreads {
			sherpaWorkerMu.Lock()
			if sherpaWorker != nil {
				sherpaWorker.mu.Lock()
				sherpaWorker.closeLocked()
				sherpaWorker.mu.Unlock()
			}
			sherpaWorkerMu.Unlock()
		}
		writeJSON(w, http.StatusOK, saved)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	s := appSettings.get()
	ch := appChallenge.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":     s,
		"challenge":    ch,
		"capabilities": probeSystemCapabilities(),
		"autostart":    probeAutostart(),
	})
}

func handleLocalIPs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ips": listLocalIPv4()})
}

func writeRSSBody(w http.ResponseWriter, statusCode int, contentType string, body []byte, host, fromIP string) {
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	if isCorsBlockServerStatus(statusCode) {
		if appSettings.addCorsBlockServerError(host) {
			appLogs.EmitIP("warn", "proxy", fromIP, "temp block server_error "+strconv.Itoa(statusCode)+": "+host)
		}
	}
	appLogs.EmitIP("info", "proxy", fromIP, "RSS "+strconv.Itoa(statusCode)+" · "+strconv.Itoa(len(body))+" bytes · "+host)
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	} else {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	}
	w.WriteHeader(statusCode)
	_, _ = w.Write(body)
}

func handleRSS(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		http.Error(w, "missing query param: url", http.StatusBadRequest)
		return
	}

	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		logClient(r, "warn", "proxy", "invalid RSS url: "+rawURL)
		http.Error(w, "invalid url", http.StatusBadRequest)
		return
	}

	host := parsed.Hostname()
	ip := clientLogIP(r)
	s := appSettings.get()
	if !s.corsHostAllowed(host) {
		mode := "blacklist"
		if s.CorsWhitelistEnabled {
			mode = "whitelist"
		}
		logClient(r, "warn", "proxy", "RSS blocked by "+mode+": "+host)
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "host_filtered",
			"message": "URL host blocked by CORS " + mode,
			"host":    host,
		})
		return
	}

	if tryServeAutoFetch(w, r, parsed.String()) {
		return
	}

	status, contentType, body, err := fetchRemoteRSS(r.Context(), parsed.String(), ip)
	if err != nil {
		var fe *rssFetchError
		if errors.As(err, &fe) {
			writeJSON(w, fe.Status, fe.Payload)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	maybeRecordAPIFeed(parsed.String(), status, body)
	writeRSSBody(w, status, contentType, body, host, ip)
}

type rssFetchError struct {
	Status  int
	Payload map[string]any
}

func (e *rssFetchError) Error() string {
	if e.Payload != nil {
		if m, ok := e.Payload["message"].(string); ok && m != "" {
			return m
		}
		if er, ok := e.Payload["error"].(string); ok {
			return er
		}
	}
	return "rss fetch failed"
}

// fetchRemoteRSS fetches a feed (Chrome CF path included). Used by /rss and auto-fetch.
// fromIP is the log address for /rss (connection IP, plus X-Real-IP when set); empty for background auto-fetch.
func fetchRemoteRSS(ctx context.Context, rawURL, fromIP string) (status int, contentType string, body []byte, err error) {
	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return 0, "", nil, &rssFetchError{Status: http.StatusBadRequest, Payload: map[string]any{"error": "invalid_url", "message": "invalid url"}}
	}
	host := parsed.Hostname()
	s := appSettings.get()
	fetchInChrome := s.ChromeFetchAfterChallenge
	emit := func(level, msg string) {
		appLogs.EmitIP(level, "proxy", fromIP, msg)
	}

	if fetchInChrome {
		if cached := getCachedFeed(parsed.String()); cached != nil {
			emit("info", "RSS cache hit · "+parsed.Host)
			return cached.StatusCode, cached.ContentType, cached.Body, nil
		}
	}

	if blocked, reason := s.corsTempBlocked(host); blocked {
		if !(fetchInChrome && s.HumanInteract && (isChromeHost(host) || reason == "human_fail")) {
			emit("warn", "RSS blocked by temp "+reason+": "+host)
			return 0, "", nil, &rssFetchError{
				Status: http.StatusForbidden,
				Payload: map[string]any{
					"error":   "host_temp_blocked",
					"message": "URL host temporarily blocked (" + reason + ")",
					"host":    host,
					"reason":  reason,
				},
			}
		}
		emit("info", "RSS temp "+reason+" bypassed for Chrome CF path: "+host)
	}

	emit("info", "RSS GET "+parsed.String())

	if fetchInChrome && s.HumanInteract && isChromeHost(host) {
		chromeBody, err := resolveCloudflareChallenge(parsed.String(), appJar, &appChallenge, true)
		if err != nil {
			emit("error", "Cloudflare verification failed: "+err.Error())
			if !isClientCancel(err) && appSettings.addCorsBlockHumanFail(host) {
				emit("warn", "temp block human_fail: "+host)
			}
			return 0, "", nil, &rssFetchError{
				Status: http.StatusForbidden,
				Payload: map[string]any{
					"error":   "cloudflare_challenge_failed",
					"message": err.Error(),
					"url":     parsed.String(),
				},
			}
		}
		appSettings.clearCorsTempBlocksForHost(host)
		return chromeBody.StatusCode, chromeBody.ContentType, chromeBody.Body, nil
	}

	client := outboundClient(15*time.Second, appJar)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return 0, "", nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36")
	req.Header.Set("Accept", rssAcceptHeader)

	resp, err := client.Do(req)
	if err != nil {
		emit("error", "RSS fetch failed: "+err.Error())
		return 0, "", nil, err
	}
	body, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		emit("error", "RSS read failed: "+err.Error())
		return 0, "", nil, err
	}

	if isCloudflareBlocked(string(body)) {
		emit("error", "Cloudflare hard block (not solvable): "+parsed.String())
		if appSettings.addCorsBlockHumanFail(host) {
			emit("warn", "temp block human_fail: "+host)
		}
		return 0, "", nil, &rssFetchError{
			Status: http.StatusForbidden,
			Payload: map[string]any{
				"error":   "cloudflare_blocked",
				"message": "Cloudflare blocked access (WAF/IP); human verify cannot clear this",
				"url":     parsed.String(),
			},
		}
	}

	if isCloudflareChallenge(resp.StatusCode, resp.Header, body) {
		if !appSettings.get().HumanInteract {
			emit("warn", "Cloudflare challenge blocked (humanInteract=false): "+parsed.String())
			return 0, "", nil, &rssFetchError{
				Status: http.StatusForbidden,
				Payload: map[string]any{
					"error":   "cloudflare_challenge",
					"message": "Cloudflare challenge detected; enable humanInteract to verify in a browser",
					"url":     parsed.String(),
				},
			}
		}

		chromeBody, err := resolveCloudflareChallenge(parsed.String(), appJar, &appChallenge, fetchInChrome)
		if err != nil {
			emit("error", "Cloudflare verification failed: "+err.Error())
			if !isClientCancel(err) && appSettings.addCorsBlockHumanFail(host) {
				emit("warn", "temp block human_fail: "+host)
			}
			return 0, "", nil, &rssFetchError{
				Status: http.StatusForbidden,
				Payload: map[string]any{
					"error":   "cloudflare_challenge_failed",
					"message": err.Error(),
					"url":     parsed.String(),
				},
			}
		}

		if fetchInChrome && chromeBody != nil {
			if isCloudflareChallenge(chromeBody.StatusCode, http.Header{}, chromeBody.Body) {
				emit("error", "Still blocked after verification: "+parsed.String())
				if appSettings.addCorsBlockHumanFail(host) {
					emit("warn", "temp block human_fail: "+host)
				}
				return 0, "", nil, &rssFetchError{
					Status: http.StatusForbidden,
					Payload: map[string]any{
						"error":   "cloudflare_challenge_persisted",
						"message": "Still blocked after verification; try again",
						"url":     parsed.String(),
					},
				}
			}
			appSettings.clearCorsTempBlocksForHost(host)
			return chromeBody.StatusCode, chromeBody.ContentType, chromeBody.Body, nil
		}

		emit("info", "Cloudflare verification OK, retrying fetch (Go HTTP)")
		resp2, err := client.Do(req.Clone(ctx))
		if err != nil {
			emit("error", "RSS retry failed: "+err.Error())
			return 0, "", nil, err
		}
		body, err = io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if err != nil {
			emit("error", "RSS retry read failed: "+err.Error())
			return 0, "", nil, err
		}
		if isCloudflareChallenge(resp2.StatusCode, resp2.Header, body) {
			emit("error", "Still blocked after verification: "+parsed.String())
			if appSettings.addCorsBlockHumanFail(host) {
				emit("warn", "temp block human_fail: "+host)
			}
			return 0, "", nil, &rssFetchError{
				Status: http.StatusForbidden,
				Payload: map[string]any{
					"error":   "cloudflare_challenge_persisted",
					"message": "Still blocked after verification; try again",
					"url":     parsed.String(),
				},
			}
		}
		resp = resp2
	}

	return resp.StatusCode, resp.Header.Get("Content-Type"), body, nil
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func main() {
	appLogs.hookStdLog()

	addr := "0.0.0.0:18080"
	mux := http.NewServeMux()
	mux.HandleFunc("/health", withCORS(handleHealth))
	mux.HandleFunc("/api/settings", withCORS(withAdminAuth(handleSettings)))
	mux.HandleFunc("/api/status", withCORS(withAdminAuth(handleStatus)))
	mux.HandleFunc("/api/autostart", withCORS(withAdminAuth(handleAutostart)))
	mux.HandleFunc("/api/local-ips", withCORS(withAdminAuth(handleLocalIPs)))
	mux.HandleFunc("/api/autofetch/feeds", withCORS(withAdminAuth(handleAutoFetchFeeds)))
	mux.HandleFunc("/api/autofetch/opml", withCORS(withAdminAuth(handleAutoFetchOPML)))
	mux.HandleFunc("/api/logs/ws", withAdminAuth(appLogs.ServeWS))
	mux.HandleFunc("/rss", wrapAPI(handleRSS))
	mux.HandleFunc("/tts", wrapAPI(handleTTSAudio))
	mux.HandleFunc("/tts/speak", wrapAPI(handleSpeak))
	mux.HandleFunc("/tts/status", wrapAPI(handleSpeakStatus))
	mux.HandleFunc("/tts/stop", wrapAPI(handleSpeakStop))
	mux.HandleFunc("/tts/voices", wrapAPI(handleTTSVoices))
	mux.HandleFunc("/tts/engines", wrapAPI(handleTTSEngines))
	mux.HandleFunc("/tts/models/download", wrapAPI(handleTTSModelDownload))
	mux.HandleFunc("/tts/install", wrapAPI(handleTTSInstall))
	mux.HandleFunc("/tts/windows/speech", wrapAPI(handleWindowsSpeech))
	mux.HandleFunc("/translate", wrapAPI(handleTranslate))
	mux.HandleFunc("/translate/engines", wrapAPI(handleTranslateEngines))
	mux.HandleFunc("/translate/install", wrapAPI(handleTranslateInstall))
	mux.HandleFunc("/openbb", wrapAPI(handleOpenBB))
	mux.HandleFunc("/openbb/", wrapAPI(handleOpenBB))
	mux.HandleFunc("/rsshub", wrapAPI(handleRSSHub))
	mux.HandleFunc("/rsshub/", wrapAPI(handleRSSHub))
	// Desktop lyrics companion (no apiKey; gated by NotifyEnabled).
	mux.HandleFunc("/lyrics", withCORS(withRateLimit(handleLyrics)))
	mux.HandleFunc("/lyrics/config", withCORS(handleLyricsConfig))
	mux.HandleFunc("/lyrics/preview", withCORS(withAdminAuth(handleLyricsPreview)))
	mux.HandleFunc("/lyrics/ws", handleLyricsWS)
	mux.HandleFunc("/lyrics-overlay.html", func(w http.ResponseWriter, r *http.Request) {
		b, err := webFS.ReadFile("web/lyrics-overlay.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
	static, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	mux.Handle("/", withAdminAuthHandler(http.FileServer(http.FS(static))))

	appAutoFetch.start()
	appAutoFetch.onSettings(appSettings.get())
	go startBridgeAutostart()
	go warmupSherpaTTS()
	startRSSHubAutoUpdate()

	log.Printf("pkrss-local-helper listening on http://%s", addr)
	if !hasAutostartFlag(os.Args[1:]) {
		go func() {
			time.Sleep(300 * time.Millisecond)
			openBrowser("http://127.0.0.1:18080/")
		}()
	}
	srv := &http.Server{Addr: addr, Handler: withIPAccess(stripAPIPrefix(mux))}
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		sig := <-sigCh
		log.Printf("shutting down (%v)", sig)
		stopBridgeAutostop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
