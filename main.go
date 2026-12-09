package main

import (
	"embed"
	"encoding/json"
	"fmt"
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

type SpeakRequest struct {
	Text string  `json:"text"`
	Lang string  `json:"lang"`
	Rate float64 `json:"rate"`
}

var (
	appSettings = newSettingsStore()
	appJar      = newCookieJar()
	appChallenge challengeState
)

func withCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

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
		writeJSON(w, http.StatusOK, appSettings.set(s))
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

func handleRSS(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		http.Error(w, "missing query param: url", http.StatusBadRequest)
		return
	}

	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		http.Error(w, "invalid url", http.StatusBadRequest)
		return
	}

	client := &http.Client{Timeout: 15 * time.Second, Jar: appJar}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, parsed.String(), nil)
	if err != nil {
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml, */*")

	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "fetch failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		http.Error(w, "read failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	if isCloudflareChallenge(resp.StatusCode, resp.Header, body) {
		if !appSettings.get().HumanInteract {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "cloudflare_challenge",
				"message": "Cloudflare challenge detected; enable humanInteract to verify in a browser",
				"url":     parsed.String(),
			})
			return
		}

		log.Printf("Cloudflare challenge for %s — opening browser for human verification", parsed.String())
		if err := waitCloudflareInBrowser(r.Context(), parsed.String(), appJar, &appChallenge); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "cloudflare_challenge_failed",
				"message": err.Error(),
				"url":     parsed.String(),
			})
			return
		}

		resp2, err := client.Do(req.Clone(r.Context()))
		if err != nil {
			http.Error(w, "fetch after challenge failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		body, err = io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if err != nil {
			http.Error(w, "read after challenge failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		if isCloudflareChallenge(resp2.StatusCode, resp2.Header, body) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "cloudflare_challenge_persisted",
				"message": "Still blocked after verification; try again",
				"url":     parsed.String(),
			})
			return
		}
		resp = resp2
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func speakSystemTTS(text string, rate float64) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("empty text")
	}
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")

	switch runtime.GOOS {
	case "darwin":
		args := []string{}
		if rate > 0 {
			wpm := int(180 * rate)
			args = append(args, "-r", strconv.Itoa(wpm))
		}
		args = append(args, text)
		return exec.Command("say", args...).Run()

	case "windows":
		escaped := strings.ReplaceAll(text, "'", "''")
		psRate := 0
		if rate > 0 {
			psRate = int((rate - 1.0) * 5)
			if psRate < -10 {
				psRate = -10
			} else if psRate > 10 {
				psRate = 10
			}
		}
		script := fmt.Sprintf(
			"Add-Type -AssemblyName System.Speech; $s = New-Object System.Speech.Synthesis.SpeechSynthesizer; $s.Rate = %d; $s.Speak('%s')",
			psRate, escaped,
		)
		return exec.Command("powershell", "-NoProfile", "-Command", script).Run()

	default:
		if _, err := exec.LookPath("spd-say"); err == nil {
			return exec.Command("spd-say", text).Run()
		}
		return exec.Command("espeak", text).Run()
	}
}

func handleSpeak(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req SpeakRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}

	go func() {
		if err := speakSystemTTS(req.Text, req.Rate); err != nil {
			log.Printf("TTS error: %v", err)
		}
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{"status": "queued"})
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
	addr := "127.0.0.1:18080"
	mux := http.NewServeMux()
	mux.HandleFunc("/health", withCORS(handleHealth))
	mux.HandleFunc("/api/settings", withCORS(handleSettings))
	mux.HandleFunc("/api/status", withCORS(handleStatus))
	mux.HandleFunc("/rss", withCORS(handleRSS))
	mux.HandleFunc("/tts/speak", withCORS(handleSpeak))
	static, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	mux.Handle("/", http.FileServer(http.FS(static)))

	log.Printf("pkrss-local-helper listening on http://%s", addr)
	go func() {
		time.Sleep(300 * time.Millisecond)
		openBrowser("http://" + addr + "/")
	}()
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
