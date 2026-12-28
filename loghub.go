package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const logHubBufSize = 500

type LogEntry struct {
	Time     string `json:"time"`
	IP       string `json:"ip,omitempty"`
	Level    string `json:"level"`
	Category string `json:"category"`
	Message  string `json:"message"`
}

// wsClient serializes writes; gorilla/websocket allows only one concurrent writer.
type wsClient struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (c *wsClient) write(payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return c.conn.WriteMessage(websocket.TextMessage, payload)
}

type logHub struct {
	mu       sync.RWMutex
	buf      []LogEntry
	clients  map[*wsClient]struct{}
	upgrader websocket.Upgrader
}

func newLogHub() *logHub {
	return &logHub{
		buf:     make([]LogEntry, 0, logHubBufSize),
		clients: make(map[*wsClient]struct{}),
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return corsOriginAllowed(r, appSettings.get()) },
		},
	}
}

func (h *logHub) Emit(level, category, message string) {
	h.emit(level, category, "", message)
}

func (h *logHub) EmitIP(level, category, ip, message string) {
	h.emit(level, category, strings.TrimSpace(ip), message)
}

func (h *logHub) emit(level, category, ip, message string) {
	level = strings.TrimSpace(level)
	if level == "" {
		level = "info"
	}
	category = strings.TrimSpace(category)
	if category == "" {
		category = "system"
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	entry := LogEntry{
		Time:     time.Now().Format("01-02 15:04:05.000"),
		IP:       ip,
		Level:    level,
		Category: category,
		Message:  message,
	}

	h.mu.Lock()
	h.buf = append(h.buf, entry)
	if len(h.buf) > logHubBufSize {
		h.buf = h.buf[len(h.buf)-logHubBufSize:]
	}
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	payload, err := json.Marshal(entry)
	if err != nil {
		return
	}
	for _, c := range clients {
		if err := c.write(payload); err != nil {
			h.drop(c)
		}
	}
}

func (h *logHub) drop(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		_ = c.conn.Close()
	}
}

func (h *logHub) ServeWS(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	client := &wsClient{conn: conn}

	h.mu.Lock()
	h.clients[client] = struct{}{}
	history := make([]LogEntry, len(h.buf))
	copy(history, h.buf)
	h.mu.Unlock()

	for _, e := range history {
		payload, err := json.Marshal(e)
		if err != nil {
			continue
		}
		if err := client.write(payload); err != nil {
			h.drop(client)
			return
		}
	}

	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			h.drop(client)
			return
		}
	}
}

type stdLogWriter struct {
	hub *logHub
	dst io.Writer
}

func (w stdLogWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	msg := strings.TrimSpace(string(p))
	if msg != "" {
		// Strip "2006/01/02 15:04:05 " prefix from the standard log package.
		if len(msg) > 20 && msg[4] == '/' && msg[10] == '/' {
			if i := strings.IndexByte(msg, ' '); i > 0 {
				rest := msg[i+1:]
				if j := strings.IndexByte(rest, ' '); j >= 0 {
					msg = strings.TrimSpace(rest[j+1:])
				}
			}
		}
		level := "info"
		upper := strings.ToUpper(msg)
		if strings.HasPrefix(upper, "ERROR:") || strings.HasPrefix(upper, "FATAL:") {
			level = "error"
		} else if strings.HasPrefix(upper, "WARN:") || strings.HasPrefix(upper, "WARNING:") {
			level = "warn"
		}
		w.hub.Emit(level, "system", msg)
	}
	return n, err
}

func (h *logHub) hookStdLog() {
	log.SetOutput(stdLogWriter{hub: h, dst: os.Stderr})
}
