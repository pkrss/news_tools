package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	openbbVenvRel     = "openbb"
	rsshubContainer   = "rsshub"
	rsshubImage       = "diygod/rsshub"
	rsshubContainerPort = 1200
)

type managedProc struct {
	mu  sync.Mutex
	cmd *exec.Cmd
}

var (
	appOpenBBProc = &managedProc{}
	bridgeBusyMu  sync.Mutex
	bridgeBusy    string // "openbb" | "rsshub" | ""
)

func beginBridgeBusy(who string) error {
	bridgeBusyMu.Lock()
	defer bridgeBusyMu.Unlock()
	if bridgeBusy != "" {
		return fmt.Errorf("%s operation in progress", bridgeBusy)
	}
	bridgeBusy = who
	return nil
}

func endBridgeBusy() {
	bridgeBusyMu.Lock()
	bridgeBusy = ""
	bridgeBusyMu.Unlock()
}

func bridgeBusyWho() string {
	bridgeBusyMu.Lock()
	defer bridgeBusyMu.Unlock()
	return bridgeBusy
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func apiURLHostPort(raw, defHost string, defPort int) (host string, port int) {
	host, port = defHost, defPort
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return
	}
	if h := u.Hostname(); h != "" {
		host = h
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			port = n
		}
	}
	return
}

func openbbVenvDir() string {
	return filepath.Join(dataDir(), openbbVenvRel)
}

func openbbPythonPath() string {
	venv := openbbVenvDir()
	cands := []string{filepath.Join(venv, "bin", "python")}
	if runtime.GOOS == "windows" {
		cands = []string{
			filepath.Join(venv, "Scripts", "python.exe"),
			filepath.Join(venv, "Scripts", "python"),
			filepath.Join(venv, "bin", "python.exe"),
		}
	}
	for _, c := range cands {
		if fileExists(c) {
			return c
		}
	}
	return ""
}

func openbbAPIBin() string {
	venv := openbbVenvDir()
	cands := []string{filepath.Join(venv, "bin", "openbb-api")}
	if runtime.GOOS == "windows" {
		cands = []string{
			filepath.Join(venv, "Scripts", "openbb-api.exe"),
			filepath.Join(venv, "Scripts", "openbb-api"),
			filepath.Join(venv, "bin", "openbb-api.exe"),
		}
	}
	for _, c := range cands {
		if fileExists(c) {
			return c
		}
	}
	return ""
}

func openbbInstalled() bool {
	return openbbAPIBin() != ""
}

func (p *managedProc) running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd != nil && p.cmd.Process != nil
}

func (p *managedProc) stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == nil || p.cmd.Process == nil {
		p.cmd = nil
		return nil
	}
	_ = p.cmd.Process.Kill()
	_, _ = p.cmd.Process.Wait()
	p.cmd = nil
	return nil
}

func (p *managedProc) start(bin string, args []string, env []string, category string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		return fmt.Errorf("already running")
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go streamLinesToLogs(stdout, "info", category)
	go streamLinesToLogs(stderr, "info", category)
	p.cmd = cmd
	go func() {
		_ = cmd.Wait()
		p.mu.Lock()
		if p.cmd == cmd {
			p.cmd = nil
		}
		p.mu.Unlock()
		appLogs.Emit("info", category, "process exited")
	}()
	return nil
}

func openbbInstall() error {
	sysPy := systemPython()
	if sysPy == "" {
		return fmt.Errorf("python not found on PATH")
	}
	venv := openbbVenvDir()
	if err := os.MkdirAll(filepath.Dir(venv), 0o755); err != nil {
		return err
	}
	if openbbPythonPath() == "" {
		appLogs.Emit("info", "openbb", "Creating venv at "+venv)
		if err := runLoggedCmd(exec.Command(sysPy, "-m", "venv", venv), "openbb"); err != nil {
			return fmt.Errorf("venv: %w", err)
		}
	}
	py := openbbPythonPath()
	if py == "" {
		return fmt.Errorf("venv python missing")
	}
	// Drop 1.x-only providers that conflict with openbb-core 2 (fmp/tiingo/yfinance/benzinga).
	_ = runLoggedCmd(exec.Command(py, "-m", "pip", "uninstall", "-y",
		"openbb-fmp", "openbb-tiingo", "openbb-yfinance", "openbb-benzinga"), "openbb")
	appLogs.Emit("info", "openbb", "pip install openbb-platform-api openbb-news openbb-nasdaq openbb-tmx (2.x)…")
	cmd := exec.Command(py, "-m", "pip", "install", "-U", "pip",
		"openbb-platform-api>=2.0,<3", "openbb-news>=2.0,<3",
		"openbb-nasdaq>=2.0,<3", "openbb-tmx>=2.0,<3")
	cmd.Env = append(os.Environ(), "PIP_DISABLE_PIP_VERSION_CHECK=1", "PYTHONUNBUFFERED=1")
	cmd.Env = append(cmd.Env, appSettings.get().proxyEnvVars()...)
	if err := runLoggedCmd(cmd, "openbb"); err != nil {
		return fmt.Errorf("pip: %w", err)
	}
	if openbbAPIBin() == "" {
		return fmt.Errorf("openbb-api not found after install")
	}
	appLogs.Emit("info", "openbb", "Install finished at "+venv)
	return nil
}

func openbbUninstall() error {
	_ = appOpenBBProc.stop()
	venv := openbbVenvDir()
	if !dirExists(venv) {
		return nil
	}
	if !pathUnderDataDir(venv) {
		return fmt.Errorf("openbb path outside helper data dir; refuse uninstall")
	}
	appLogs.Emit("info", "openbb", "Removing venv at "+venv)
	if err := os.RemoveAll(venv); err != nil {
		return err
	}
	appLogs.Emit("info", "openbb", "Uninstalled")
	return nil
}

func openbbStart() error {
	bin := openbbAPIBin()
	if bin == "" {
		return fmt.Errorf("OpenBB not installed; run Install first")
	}
	if appOpenBBProc.running() {
		return nil
	}
	host, port := apiURLHostPort(appSettings.get().OpenBBAPIURL, "127.0.0.1", 6900)
	args := []string{"--host", host, "--port", strconv.Itoa(port)}
	appLogs.Emit("info", "openbb", fmt.Sprintf("Starting %s %s", bin, strings.Join(args, " ")))
	env := append([]string{"PYTHONUNBUFFERED=1"}, appSettings.get().proxyEnvVars()...)
	if err := appOpenBBProc.start(bin, args, env, "openbb"); err != nil {
		return err
	}
	return nil
}

func openbbStop() error {
	if !appOpenBBProc.running() {
		return nil
	}
	appLogs.Emit("info", "openbb", "Stopping")
	return appOpenBBProc.stop()
}

// openbbForceStop stops the managed process and any leftover openbb-api from this venv.
func openbbForceStop() error {
	_ = openbbStop()
	if runtime.GOOS != "windows" {
		if bin := openbbAPIBin(); bin != "" {
			_ = exec.Command("pkill", "-f", bin).Run()
			time.Sleep(500 * time.Millisecond)
		}
	}
	return nil
}

func openbbRestart() error {
	_ = openbbForceStop()
	if !openbbInstalled() {
		return fmt.Errorf("OpenBB not installed; key saved, run Install/Start later")
	}
	return openbbStart()
}

func openbbUpdate() error {
	if !openbbInstalled() {
		return fmt.Errorf("OpenBB not installed; run Install first")
	}
	wasRunning := appOpenBBProc.running()
	if wasRunning {
		_ = openbbForceStop()
	}
	appLogs.Emit("info", "openbb", "Checking for package updates…")
	if err := openbbInstall(); err != nil {
		return err
	}
	appLogs.Emit("info", "openbb", "Update finished")
	if wasRunning {
		return openbbStart()
	}
	return nil
}

func openbbSetFMPKeyAndRestart(key string) error {
	if err := setOpenBBFMPKey(key); err != nil {
		return err
	}
	appLogs.Emit("info", "openbb", "FMP API key saved to "+openbbUserSettingsPath())
	if err := openbbRestart(); err != nil {
		return fmt.Errorf("key saved, restart failed: %w", err)
	}
	return nil
}

func openbbManageStatus() map[string]any {
	s := appSettings.get()
	fmpOK, fmpMasked := openbbFMPKeyStatus()
	return map[string]any{
		"installed":       openbbInstalled(),
		"running":         appOpenBBProc.running(),
		"autostart":       s.OpenBBAutostart,
		"autostop":        s.OpenBBAutostop,
		"venv":            openbbVenvDir(),
		"bin":             openbbAPIBin(),
		"busy":            bridgeBusyWho() == "openbb",
		"fmpConfigured":   fmpOK,
		"fmpApiKeyMasked": fmpMasked,
		"userSettings":    openbbUserSettingsPath(),
	}
}

func dockerBin() string {
	return lookPath("docker")
}

func dockerCmd(args ...string) *exec.Cmd {
	cmd := exec.Command(dockerBin(), args...)
	cmd.Env = append(os.Environ(), appSettings.get().proxyEnvVars()...)
	return cmd
}

func dockerOutput(args ...string) (string, error) {
	if dockerBin() == "" {
		return "", fmt.Errorf("docker not found on PATH")
	}
	cmd := dockerCmd(args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := strings.TrimSpace(stdout.String())
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, fmt.Errorf("%s", msg)
	}
	return out, nil
}

func rsshubContainerState() (exists, running bool, err error) {
	if dockerBin() == "" {
		return false, false, fmt.Errorf("docker not found on PATH")
	}
	out, err := dockerOutput("inspect", "-f", "{{.State.Running}}", rsshubContainer)
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "no such object") || strings.Contains(low, "no such container") {
			return false, false, nil
		}
		return false, false, err
	}
	return true, strings.EqualFold(strings.TrimSpace(out), "true"), nil
}

func rsshubInstalled() bool {
	exists, _, err := rsshubContainerState()
	return err == nil && exists
}

func rsshubRunning() bool {
	_, running, err := rsshubContainerState()
	return err == nil && running
}

func rsshubPublishPort() int {
	_, port := apiURLHostPort(appSettings.get().RSSHubAPIURL, "127.0.0.1", rsshubContainerPort)
	return port
}

func rsshubInstall() error {
	if dockerBin() == "" {
		return fmt.Errorf("docker not found on PATH")
	}
	exists, _, err := rsshubContainerState()
	if err != nil {
		return err
	}
	if exists {
		appLogs.Emit("info", "rsshub", "Container already present")
		return nil
	}
	appLogs.Emit("info", "rsshub", "docker pull "+rsshubImage)
	if err := runLoggedCmd(dockerCmd("pull", rsshubImage), "rsshub"); err != nil {
		return fmt.Errorf("docker pull: %w", err)
	}
	port := rsshubPublishPort()
	publish := fmt.Sprintf("%d:%d", port, rsshubContainerPort)
	appLogs.Emit("info", "rsshub", "docker create --name "+rsshubContainer+" -p "+publish+" "+rsshubImage)
	if err := runLoggedCmd(dockerCmd("create", "--name", rsshubContainer, "-p", publish, rsshubImage), "rsshub"); err != nil {
		return fmt.Errorf("docker create: %w", err)
	}
	appLogs.Emit("info", "rsshub", "Install finished")
	return nil
}

func rsshubUninstall() error {
	if dockerBin() == "" {
		return fmt.Errorf("docker not found on PATH")
	}
	exists, _, err := rsshubContainerState()
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	appLogs.Emit("info", "rsshub", "docker rm -f "+rsshubContainer)
	if err := runLoggedCmd(dockerCmd("rm", "-f", rsshubContainer), "rsshub"); err != nil {
		return fmt.Errorf("docker rm: %w", err)
	}
	appLogs.Emit("info", "rsshub", "Uninstalled")
	return nil
}

func rsshubStart() error {
	if dockerBin() == "" {
		return fmt.Errorf("docker not found on PATH")
	}
	exists, running, err := rsshubContainerState()
	if err != nil {
		return err
	}
	if !exists {
		if err := rsshubInstall(); err != nil {
			return err
		}
	}
	if running {
		return nil
	}
	appLogs.Emit("info", "rsshub", "docker start "+rsshubContainer)
	if err := runLoggedCmd(dockerCmd("start", rsshubContainer), "rsshub"); err != nil {
		return fmt.Errorf("docker start: %w", err)
	}
	return nil
}

func rsshubStop() error {
	if dockerBin() == "" {
		return fmt.Errorf("docker not found on PATH")
	}
	exists, running, err := rsshubContainerState()
	if err != nil {
		return err
	}
	if !exists || !running {
		return nil
	}
	appLogs.Emit("info", "rsshub", "docker stop "+rsshubContainer)
	if err := runLoggedCmd(dockerCmd("stop", rsshubContainer), "rsshub"); err != nil {
		return fmt.Errorf("docker stop: %w", err)
	}
	return nil
}

func dockerImageIDsEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func rsshubRecreateContainer(wasRunning bool) error {
	appLogs.Emit("info", "rsshub", "Recreating container with new image")
	if err := runLoggedCmd(dockerCmd("rm", "-f", rsshubContainer), "rsshub"); err != nil {
		return fmt.Errorf("docker rm: %w", err)
	}
	port := rsshubPublishPort()
	publish := fmt.Sprintf("%d:%d", port, rsshubContainerPort)
	if err := runLoggedCmd(dockerCmd("create", "--name", rsshubContainer, "-p", publish, rsshubImage), "rsshub"); err != nil {
		return fmt.Errorf("docker create: %w", err)
	}
	if wasRunning {
		if err := runLoggedCmd(dockerCmd("start", rsshubContainer), "rsshub"); err != nil {
			return fmt.Errorf("docker start: %w", err)
		}
	}
	return nil
}

func rsshubUpdate() (updated bool, err error) {
	if dockerBin() == "" {
		return false, fmt.Errorf("docker not found on PATH")
	}
	exists, wasRunning, err := rsshubContainerState()
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("RSSHub not installed; run Install first")
	}
	oldID, _ := dockerOutput("inspect", "-f", "{{.Image}}", rsshubContainer)
	appLogs.Emit("info", "rsshub", "Checking for image updates (docker pull "+rsshubImage+")…")
	if err := runLoggedCmd(dockerCmd("pull", rsshubImage), "rsshub"); err != nil {
		return false, fmt.Errorf("docker pull: %w", err)
	}
	newID, err := dockerOutput("inspect", "-f", "{{.Id}}", rsshubImage)
	if err != nil {
		return false, err
	}
	if dockerImageIDsEqual(oldID, newID) {
		appLogs.Emit("info", "rsshub", "Already up to date")
		appSettings.markRSSHubUpdated()
		return false, nil
	}
	if err := rsshubRecreateContainer(wasRunning); err != nil {
		return false, err
	}
	appLogs.Emit("info", "rsshub", "Update finished")
	appSettings.markRSSHubUpdated()
	return true, nil
}

func rsshubManageStatus() map[string]any {
	s := appSettings.get()
	exists, running, err := rsshubContainerState()
	out := map[string]any{
		"installed":      exists,
		"running":        running,
		"autostart":      s.RSSHubAutostart,
		"autostop":       s.RSSHubAutostop,
		"autoUpdate":     s.RSSHubAutoUpdate,
		"autoUpdateDays": s.RSSHubAutoUpdateDays,
		"lastUpdateAt":   s.RSSHubLastUpdateAt,
		"container":      rsshubContainer,
		"image":          rsshubImage,
		"docker":         dockerBin() != "",
		"busy":           bridgeBusyWho() == "rsshub",
	}
	if err != nil {
		out["error"] = err.Error()
	}
	return out
}

func handleBridgeManage(w http.ResponseWriter, r *http.Request, kind string) {
	switch r.Method {
	case http.MethodGet:
		if kind == "openbb" {
			writeJSON(w, http.StatusOK, openbbManageStatus())
		} else {
			writeJSON(w, http.StatusOK, rsshubManageStatus())
		}
		return
	case http.MethodPost:
		var body struct {
			Action    string `json:"action"`
			FmpApiKey string `json:"fmpApiKey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		action := strings.ToLower(strings.TrimSpace(body.Action))
		if action == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "action required"})
			return
		}
		if err := beginBridgeBusy(kind); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		defer endBridgeBusy()

		var runErr error
		switch kind {
		case "openbb":
			switch action {
			case "install":
				runErr = openbbInstall()
			case "uninstall":
				runErr = openbbUninstall()
			case "start":
				runErr = openbbStart()
			case "stop":
				runErr = openbbStop()
			case "update":
				runErr = openbbUpdate()
			case "set_fmp_key":
				runErr = openbbSetFMPKeyAndRestart(body.FmpApiKey)
			default:
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
				return
			}
		case "rsshub":
			switch action {
			case "install":
				runErr = rsshubInstall()
			case "uninstall":
				runErr = rsshubUninstall()
			case "start":
				runErr = rsshubStart()
			case "stop":
				runErr = rsshubStop()
			case "update":
				var updated bool
				updated, runErr = rsshubUpdate()
				if runErr == nil {
					st := map[string]any{"ok": true, "updated": updated}
					for k, v := range rsshubManageStatus() {
						st[k] = v
					}
					writeJSON(w, http.StatusOK, st)
					return
				}
			default:
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
				return
			}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown bridge"})
			return
		}
		if runErr != nil {
			appLogs.Emit("error", kind, action+" failed: "+runErr.Error())
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": runErr.Error()})
			return
		}
		st := map[string]any{"ok": true}
		if kind == "openbb" {
			for k, v := range openbbManageStatus() {
				st[k] = v
			}
		} else {
			for k, v := range rsshubManageStatus() {
				st[k] = v
			}
		}
		writeJSON(w, http.StatusOK, st)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func startBridgeAutostart() {
	time.Sleep(400 * time.Millisecond)
	s := appSettings.get()
	if s.OpenBBAutostart {
		appLogs.Emit("info", "openbb", "Autostart enabled")
		if err := openbbStart(); err != nil {
			appLogs.Emit("warn", "openbb", "autostart failed: "+err.Error())
		}
	}
	if s.RSSHubAutostart {
		appLogs.Emit("info", "rsshub", "Autostart enabled")
		if err := rsshubStart(); err != nil {
			appLogs.Emit("warn", "rsshub", "autostart failed: "+err.Error())
		}
	}
}

var (
	rsshubAutoUpdateWake = make(chan struct{}, 1)
)

func nudgeRSSHubAutoUpdate() {
	select {
	case rsshubAutoUpdateWake <- struct{}{}:
	default:
	}
}

func startRSSHubAutoUpdate() {
	go func() {
		time.Sleep(90 * time.Second)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		checkRSSHubAutoUpdate()
		for {
			select {
			case <-ticker.C:
				checkRSSHubAutoUpdate()
			case <-rsshubAutoUpdateWake:
				checkRSSHubAutoUpdate()
			}
		}
	}()
}

func checkRSSHubAutoUpdate() {
	s := appSettings.get()
	if !s.RSSHubAutoUpdate {
		return
	}
	if !rsshubInstalled() {
		return
	}
	days := s.RSSHubAutoUpdateDays
	if days <= 0 {
		days = 1
	}
	interval := time.Duration(days) * 24 * time.Hour
	if s.RSSHubLastUpdateAt > 0 {
		last := time.Unix(s.RSSHubLastUpdateAt, 0)
		if time.Since(last) < interval {
			return
		}
	}
	if err := beginBridgeBusy("rsshub"); err != nil {
		return
	}
	defer endBridgeBusy()
	appLogs.Emit("info", "rsshub", "Scheduled update starting")
	updated, err := rsshubUpdate()
	if err != nil {
		appLogs.Emit("warn", "rsshub", "scheduled update failed: "+err.Error())
		return
	}
	if updated {
		appLogs.Emit("info", "rsshub", "Scheduled update applied new image")
	} else {
		appLogs.Emit("info", "rsshub", "Scheduled update: already up to date")
	}
}

func stopBridgeAutostop() {
	s := appSettings.get()
	if s.OpenBBAutostart && s.OpenBBAutostop {
		appLogs.Emit("info", "openbb", "Autostop enabled")
		if err := openbbForceStop(); err != nil {
			appLogs.Emit("warn", "openbb", "autostop failed: "+err.Error())
		}
	}
	if s.RSSHubAutostart && s.RSSHubAutostop {
		appLogs.Emit("info", "rsshub", "Autostop enabled")
		if err := rsshubStop(); err != nil {
			appLogs.Emit("warn", "rsshub", "autostop failed: "+err.Error())
		}
	}
}
