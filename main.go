package main

import (
	"embed"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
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

func withCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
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
		prev := appSettings.get()
		saved := appSettings.set(s)
		appLogs.Emit("info", "settings", saved.summary())
		if prev.ProxyEnabled != saved.ProxyEnabled || prev.ProxyURL != saved.ProxyURL {
			appArgos.mu.Lock()
			appArgos.closeLocked()
			appArgos.mu.Unlock()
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
		"settings":  s,
		"challenge": ch,
	})
}

func handleLocalIPs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ips": listLocalIPv4()})
}

func writeRSSBody(w http.ResponseWriter, statusCode int, contentType string, body []byte, host string) {
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	if isCorsBlockServerStatus(statusCode) {
		if appSettings.addCorsBlockServerError(host) {
			appLogs.Emit("warn", "proxy", "temp block server_error "+strconv.Itoa(statusCode)+": "+host)
		}
	}
	appLogs.Emit("info", "proxy", "RSS "+strconv.Itoa(statusCode)+" · "+strconv.Itoa(len(body))+" bytes · "+host)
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
		appLogs.Emit("warn", "proxy", "invalid RSS url: "+rawURL)
		http.Error(w, "invalid url", http.StatusBadRequest)
		return
	}

	host := parsed.Hostname()
	s := appSettings.get()
	if !s.corsHostAllowed(host) {
		mode := "blacklist"
		if s.CorsWhitelistEnabled {
			mode = "whitelist"
		}
		appLogs.Emit("warn", "proxy", "RSS blocked by "+mode+": "+host)
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "host_filtered",
			"message": "URL host blocked by CORS " + mode,
			"host":    host,
		})
		return
	}

	fetchInChrome := s.ChromeFetchAfterChallenge
	// Cached Chrome feed bypasses temp blocks and Go HTTP.
	if fetchInChrome {
		if cached := getCachedFeed(parsed.String()); cached != nil {
			appLogs.Emit("info", "proxy", "RSS cache hit · "+parsed.Host)
			writeRSSBody(w, cached.StatusCode, cached.ContentType, cached.Body, host)
			return
		}
	}

	if blocked, reason := s.corsTempBlocked(host); blocked {
		// Allow another Chrome attempt for hosts that already need CF (block was often from client timeout).
		if !(fetchInChrome && s.HumanInteract && (isChromeHost(host) || reason == "human_fail")) {
			appLogs.Emit("warn", "proxy", "RSS blocked by temp "+reason+": "+host)
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "host_temp_blocked",
				"message": "URL host temporarily blocked (" + reason + ")",
				"host":    host,
				"reason":  reason,
			})
			return
		}
		appLogs.Emit("info", "proxy", "RSS temp "+reason+" bypassed for Chrome CF path: "+host)
	}

	appLogs.Emit("info", "proxy", "RSS GET "+parsed.String())

	// Known CF hosts: skip Go HTTP (always challenged) and go straight to Chrome.
	if fetchInChrome && s.HumanInteract && isChromeHost(host) {
		chromeBody, err := resolveCloudflareChallenge(parsed.String(), appJar, &appChallenge, true)
		if err != nil {
			appLogs.Emit("error", "proxy", "Cloudflare verification failed: "+err.Error())
			if !isClientCancel(err) && appSettings.addCorsBlockHumanFail(host) {
				appLogs.Emit("warn", "proxy", "temp block human_fail: "+host)
			}
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "cloudflare_challenge_failed",
				"message": err.Error(),
				"url":     parsed.String(),
			})
			return
		}
		appSettings.clearCorsTempBlocksForHost(host)
		writeRSSBody(w, chromeBody.StatusCode, chromeBody.ContentType, chromeBody.Body, host)
		return
	}

	client := outboundClient(15*time.Second, appJar)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, parsed.String(), nil)
	if err != nil {
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36")
	req.Header.Set("Accept", rssAcceptHeader)

	resp, err := client.Do(req)
	if err != nil {
		appLogs.Emit("error", "proxy", "RSS fetch failed: "+err.Error())
		http.Error(w, "fetch failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		appLogs.Emit("error", "proxy", "RSS read failed: "+err.Error())
		http.Error(w, "read failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	if isCloudflareBlocked(string(body)) {
		appLogs.Emit("error", "proxy", "Cloudflare hard block (not solvable): "+parsed.String())
		if appSettings.addCorsBlockHumanFail(host) {
			appLogs.Emit("warn", "proxy", "temp block human_fail: "+host)
		}
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "cloudflare_blocked",
			"message": "Cloudflare blocked access (WAF/IP); human verify cannot clear this",
			"url":     parsed.String(),
		})
		return
	}

	if isCloudflareChallenge(resp.StatusCode, resp.Header, body) {
		if !appSettings.get().HumanInteract {
			appLogs.Emit("warn", "proxy", "Cloudflare challenge blocked (humanInteract=false): "+parsed.String())
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "cloudflare_challenge",
				"message": "Cloudflare challenge detected; enable humanInteract to verify in a browser",
				"url":     parsed.String(),
			})
			return
		}

		chromeBody, err := resolveCloudflareChallenge(parsed.String(), appJar, &appChallenge, fetchInChrome)
		if err != nil {
			appLogs.Emit("error", "proxy", "Cloudflare verification failed: "+err.Error())
			if !isClientCancel(err) && appSettings.addCorsBlockHumanFail(host) {
				appLogs.Emit("warn", "proxy", "temp block human_fail: "+host)
			}
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "cloudflare_challenge_failed",
				"message": err.Error(),
				"url":     parsed.String(),
			})
			return
		}

		if fetchInChrome && chromeBody != nil {
			if isCloudflareChallenge(chromeBody.StatusCode, http.Header{}, chromeBody.Body) {
				appLogs.Emit("error", "proxy", "Still blocked after verification: "+parsed.String())
				if appSettings.addCorsBlockHumanFail(host) {
					appLogs.Emit("warn", "proxy", "temp block human_fail: "+host)
				}
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":   "cloudflare_challenge_persisted",
					"message": "Still blocked after verification; try again",
					"url":     parsed.String(),
				})
				return
			}
			appSettings.clearCorsTempBlocksForHost(host)
			writeRSSBody(w, chromeBody.StatusCode, chromeBody.ContentType, chromeBody.Body, host)
			return
		}

		appLogs.Emit("info", "proxy", "Cloudflare verification OK, retrying fetch (Go HTTP)")
		resp2, err := client.Do(req.Clone(r.Context()))
		if err != nil {
			appLogs.Emit("error", "proxy", "RSS retry failed: "+err.Error())
			http.Error(w, "fetch after challenge failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		body, err = io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if err != nil {
			appLogs.Emit("error", "proxy", "RSS retry read failed: "+err.Error())
			http.Error(w, "read after challenge failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		if isCloudflareChallenge(resp2.StatusCode, resp2.Header, body) {
			appLogs.Emit("error", "proxy", "Still blocked after verification: "+parsed.String())
			if appSettings.addCorsBlockHumanFail(host) {
				appLogs.Emit("warn", "proxy", "temp block human_fail: "+host)
			}
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "cloudflare_challenge_persisted",
				"message": "Still blocked after verification; try again",
				"url":     parsed.String(),
			})
			return
		}
		resp = resp2
	}

	writeRSSBody(w, resp.StatusCode, resp.Header.Get("Content-Type"), body, host)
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
	mux.HandleFunc("/api/local-ips", withCORS(withAdminAuth(handleLocalIPs)))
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

	log.Printf("pkrss-local-helper listening on http://%s", addr)
	go func() {
		time.Sleep(300 * time.Millisecond)
		openBrowser("http://127.0.0.1:18080/")
	}()
	if err := http.ListenAndServe(addr, stripAPIPrefix(mux)); err != nil {
		log.Fatal(err)
	}
}
