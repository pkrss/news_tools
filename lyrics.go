package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// LyricsState is the live desktop-lyrics payload broadcast to the overlay.
type LyricsState struct {
	Visible   bool   `json:"visible"`
	ArticleID string `json:"articleId,omitempty"`
	Title     string `json:"title,omitempty"`
	Line      string `json:"line,omitempty"`
	LineTr    string `json:"lineTr,omitempty"`
	Text      string `json:"text,omitempty"`
	CharIndex int    `json:"charIndex"`
	CharLen   int    `json:"charLen"`
	UpdatedAt int64  `json:"updatedAt"`
}

type lyricsClient struct {
	ch chan LyricsState
}

type lyricsHub struct {
	mu      sync.Mutex
	state   LyricsState
	clients map[*lyricsClient]struct{}
	window  *lyricsWindow
}

var appLyrics = newLyricsHub()

func newLyricsHub() *lyricsHub {
	return &lyricsHub{
		clients: make(map[*lyricsClient]struct{}),
		window:  newLyricsWindow(),
	}
}

func (h *lyricsHub) snapshot() LyricsState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state
}

func (h *lyricsHub) broadcastLocked() {
	st := h.state
	for c := range h.clients {
		select {
		case c.ch <- st:
		default:
		}
	}
}

func (h *lyricsHub) setState(st LyricsState) {
	h.mu.Lock()
	prev := h.state
	st.UpdatedAt = time.Now().UnixMilli()
	h.state = st
	h.broadcastLocked()
	visible := st.Visible
	// Raise on show / line change only (not karaoke charIndex ticks).
	needRaise := visible && (!prev.Visible || st.Line != prev.Line || st.Title != prev.Title)
	h.mu.Unlock()

	s := appSettings.get()
	if s.NotifyEnabled && s.NotifyLyrics && visible {
		h.window.ensureOpen()
		if s.NotifyAlwaysOnTop && needRaise {
			go h.window.raiseFront()
		}
	}
}

func (h *lyricsHub) hide() {
	st := h.snapshot()
	st.Visible = false
	st.Line = ""
	st.LineTr = ""
	st.CharIndex = 0
	st.CharLen = 0
	h.setState(st)
}

func (h *lyricsHub) syncFromSettings(s Settings) {
	if !s.NotifyEnabled || !s.NotifyLyrics {
		h.hide()
		h.window.close()
		return
	}
	h.window.applyAlwaysOnTop(s.NotifyAlwaysOnTop)
}

func (h *lyricsHub) subscribe() *lyricsClient {
	c := &lyricsClient{ch: make(chan LyricsState, 8)}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	st := h.state
	h.mu.Unlock()
	select {
	case c.ch <- st:
	default:
	}
	return c
}

func (h *lyricsHub) unsubscribe(c *lyricsClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
	close(c.ch)
}

type lyricsPostBody struct {
	Action    string `json:"action"`
	ArticleID string `json:"articleId"`
	Title     string `json:"title"`
	Line      string `json:"line"`
	LineTr    string `json:"lineTr"`
	Text      string `json:"text"`
	CharIndex int    `json:"charIndex"`
	CharLen   int    `json:"charLen"`
}

func lyricsAPIEndpoint() string {
	s := appSettings.get()
	base := "http://127.0.0.1:18080"
	if p := normalizeAPIPrefix(s.APIPrefix); p != "" {
		return base + "/" + p + "/lyrics"
	}
	return base + "/lyrics"
}

func handleLyricsConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s := appSettings.get()
	ep := lyricsAPIEndpoint()
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":     s.NotifyEnabled,
		"lyrics":      s.NotifyLyrics,
		"alwaysOnTop": s.NotifyAlwaysOnTop,
		"translation": s.NotifyShowTranslation,
		"endpoint":    ep,
		"overlay":     "http://127.0.0.1:18080/lyrics-overlay.html",
	})
}

func handleLyrics(w http.ResponseWriter, r *http.Request) {
	s := appSettings.get()
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, appLyrics.snapshot())
	case http.MethodPost:
		var body lyricsPostBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		action := strings.ToLower(strings.TrimSpace(body.Action))
		if action == "" {
			action = "update"
		}
		switch action {
		case "hide", "stop", "close":
			appLyrics.hide()
			appLogs.Emit("info", "notify", "lyrics hide")
			writeJSON(w, http.StatusOK, appLyrics.snapshot())
			return
		case "show", "update":
			if !s.NotifyEnabled {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error":   "notify_disabled",
					"message": "Notify is disabled in the helper",
				})
				return
			}
			st := appLyrics.snapshot()
			if body.ArticleID != "" {
				st.ArticleID = body.ArticleID
			}
			if body.Title != "" {
				st.Title = strings.TrimSpace(body.Title)
			}
			if body.Text != "" {
				st.Text = body.Text
			}
			st.Line = strings.TrimSpace(body.Line)
			if s.NotifyShowTranslation {
				st.LineTr = strings.TrimSpace(body.LineTr)
			} else {
				st.LineTr = ""
			}
			st.CharIndex = body.CharIndex
			if st.CharIndex < 0 {
				st.CharIndex = 0
			}
			st.CharLen = body.CharLen
			if st.CharLen < 0 {
				st.CharLen = 0
			}
			st.Visible = s.NotifyLyrics
			appLyrics.setState(st)
			if action == "show" {
				appLogs.Emit("info", "notify", "lyrics show · "+st.Title)
			}
			writeJSON(w, http.StatusOK, st)
		default:
			http.Error(w, "unknown action", http.StatusBadRequest)
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

var lyricsWSUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func handleLyricsWS(w http.ResponseWriter, r *http.Request) {
	conn, err := lyricsWSUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	client := appLyrics.subscribe()
	defer appLyrics.unsubscribe(client)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-done:
			return
		case st, ok := <-client.ch:
			if !ok {
				return
			}
			if err := conn.WriteJSON(st); err != nil {
				return
			}
		}
	}
}

func handleLyricsPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s := appSettings.get()
	if !s.NotifyEnabled {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "notify_disabled"})
		return
	}
	lineTr := ""
	if s.NotifyShowTranslation {
		lineTr = "This is a bilingual desktop lyrics preview."
	}
	appLyrics.setState(LyricsState{
		Visible:   s.NotifyLyrics,
		Title:     "Preview",
		Line:      "这是桌面透明歌词预览。",
		LineTr:    lineTr,
		Text:      "这是桌面透明歌词预览。",
		CharIndex: 4,
		CharLen:   2,
		UpdatedAt: time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, appLyrics.snapshot())
}
