package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const autostartFlag = "--autostart"

type autostartStatus struct {
	Supported  bool   `json:"supported"`
	Enabled    bool   `json:"enabled"`
	Method     string `json:"method,omitempty"`
	Path       string `json:"path,omitempty"`
	Executable string `json:"executable,omitempty"`
	Reason     string `json:"reason,omitempty"`
	OS         string `json:"os"`
}

func handleAutostart(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		st := probeAutostart()
		writeJSON(w, http.StatusOK, st)
	case http.MethodPost:
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Enabled == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "enabled required"})
			return
		}
		st, err := setAutostart(*req.Enabled)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "status": st})
			return
		}
		appLogs.Emit("info", "autostart", fmt.Sprintf("enabled=%v method=%s", st.Enabled, st.Method))
		writeJSON(w, http.StatusOK, st)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func hasAutostartFlag(args []string) bool {
	for _, a := range args {
		if a == autostartFlag {
			return true
		}
	}
	return false
}

func resolveHelperExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return "", err
	}
	lower := strings.ToLower(exe)
	sep := string(filepath.Separator)
	if strings.Contains(lower, sep+"go-build") || strings.Contains(lower, sep+"go-run") {
		return exe, fmt.Errorf("refusing go run temp binary; build with 'go build -o pkrss-helper .' then enable again")
	}
	if fi, err := os.Stat(exe); err != nil || fi.IsDir() {
		return exe, fmt.Errorf("executable not found: %s", exe)
	}
	return exe, nil
}

func baseAutostartStatus() autostartStatus {
	st := autostartStatus{OS: runtime.GOOS}
	exe, err := resolveHelperExecutable()
	if exe != "" {
		st.Executable = exe
	}
	if err != nil {
		st.Reason = err.Error()
	}
	return st
}
