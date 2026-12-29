package main

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	maxTranslateChars = 8000
	maxTranslateBatch = 128
	argosVenvRel      = "argos-venv"
	argosWorkerRel    = "argos_worker.py"
)

//go:embed argos_worker.py
var argosWorkerPy []byte

type translateReq struct {
	Q      string          `json:"q"`
	Text   string          `json:"text"`
	Source string          `json:"source"`
	Target string          `json:"target"`
	Split  *bool           `json:"split"`
	Items  []translateItem `json:"items"`
}

type translateItem struct {
	Q      string `json:"q"`
	Source string `json:"source"`
	Target string `json:"target"`
	ID     string `json:"id"`
	Split  *bool  `json:"split"`
}

type translateEngineInfo struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Installed   bool     `json:"installed"`
	Managed     bool     `json:"managed"`  // helper-owned venv under dataDir
	External    bool     `json:"external"` // argostranslate found outside managed venv
	ExternalPy  string   `json:"externalPython,omitempty"`
	Ready       bool     `json:"ready"`
	Recommended bool     `json:"recommended"`
	Install     []string `json:"install,omitempty"`
	Hint        string   `json:"hint,omitempty"`
	Python      string   `json:"python,omitempty"`
	Venv        string   `json:"venv,omitempty"`
	Packages    []string `json:"packages,omitempty"`
}

type argosPackageSpec struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

var curatedArgosPairs = []argosPackageSpec{
	{ID: "en_zh", Label: "English → 简体中文"},
	{ID: "zh_en", Label: "简体中文 → English"},
	{ID: "en_zt", Label: "English → 繁體中文"},
	{ID: "zt_en", Label: "繁體中文 → English"},
	{ID: "en_ja", Label: "English → 日本語"},
	{ID: "ja_en", Label: "日本語 → English"},
	{ID: "en_ko", Label: "English → 한국어"},
	{ID: "ko_en", Label: "한국어 → English"},
	{ID: "en_es", Label: "English → Español"},
	{ID: "es_en", Label: "Español → English"},
	{ID: "en_fr", Label: "English → Français"},
	{ID: "fr_en", Label: "Français → English"},
	{ID: "en_de", Label: "English → Deutsch"},
	{ID: "de_en", Label: "Deutsch → English"},
	{ID: "en_ru", Label: "English → Русский"},
	{ID: "ru_en", Label: "Русский → English"},
}

type argosWorker struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner
	python string
}

var appArgos = &argosWorker{}

func argosVenvDir() string {
	return filepath.Join(dataDir(), argosVenvRel)
}

func argosPythonPath() string {
	venv := argosVenvDir()
	cand := filepath.Join(venv, "bin", "python")
	if fileExists(cand) {
		return cand
	}
	cand = filepath.Join(venv, "Scripts", "python.exe")
	if fileExists(cand) {
		return cand
	}
	return ""
}

func systemPython() string {
	if runtime.GOOS == "windows" {
		return lookPath("py", "python", "python3")
	}
	return lookPath("python3", "python")
}

func argosWorkerPath() string {
	return filepath.Join(dataDir(), argosWorkerRel)
}

func ensureArgosWorkerFile() error {
	path := argosWorkerPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, argosWorkerPy, 0o644)
}

func normalizeTranslateLang(code string) string {
	c := strings.TrimSpace(strings.ToLower(strings.ReplaceAll(code, "_", "-")))
	if c == "" || c == "auto" || c == "und" || c == "unknown" {
		return ""
	}
	if c == "zh-tw" || c == "zh-hk" || c == "zh-mo" || strings.Contains(c, "hant") {
		return "zt"
	}
	if strings.HasPrefix(c, "zh") {
		return "zh"
	}
	if c == "pt-br" || c == "pt-brs" {
		return "pb"
	}
	if c == "no" || strings.HasPrefix(c, "nb-") || strings.HasPrefix(c, "nn-") {
		return "nb"
	}
	return strings.Split(c, "-")[0]
}

func clipTranslateText(s string) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) > maxTranslateChars {
		s = string([]rune(s)[:maxTranslateChars])
	}
	return s
}

func argosMaxCachedModels() int {
	return clampWorkerValue(appSettings.get().TranslateMaxCachedModels, defaultTranslateMaxCachedModels, maxWorkerCacheModels)
}

func argosCmdEnv() []string {
	env := append(os.Environ(), "PYTHONUNBUFFERED=1")
	if os.Getenv("ARGOS_MAX_CACHED") == "" {
		env = append(env, fmt.Sprintf("ARGOS_MAX_CACHED=%d", argosMaxCachedModels()))
	}
	if os.Getenv("ARGOS_INTRA_THREADS") == "" {
		n := runtime.NumCPU()
		if n > 4 {
			n = 4
		}
		if n < 1 {
			n = 1
		}
		env = append(env, fmt.Sprintf("ARGOS_INTRA_THREADS=%d", n))
	}
	if os.Getenv("ARGOS_BATCH_SIZE") == "" {
		env = append(env, "ARGOS_BATCH_SIZE=4096")
	}
	if os.Getenv("ARGOS_BEAM_SIZE") == "" {
		env = append(env, "ARGOS_BEAM_SIZE=2")
	}
	return append(env, appSettings.get().proxyEnvVars()...)
}

var argosOnceMu sync.Mutex

func restartArgosWorker() {
	appArgos.mu.Lock()
	appArgos.closeLocked()
	appArgos.mu.Unlock()
}

func callArgosOnce(req map[string]any) (map[string]any, error) {
	argosOnceMu.Lock()
	defer argosOnceMu.Unlock()

	py := argosPythonPath()
	if py == "" {
		return nil, fmt.Errorf("argos venv not installed")
	}
	if err := ensureArgosWorkerFile(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')

	cmd := exec.Command(py, "-u", argosWorkerPath())
	cmd.Env = argosCmdEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	go streamLinesToLogs(stderr, "info", "translate")
	if _, err := stdin.Write(payload); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return nil, err
	}
	_ = stdin.Close()
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	if !sc.Scan() {
		err := sc.Err()
		_ = cmd.Wait()
		if err == nil {
			err = io.EOF
		}
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(sc.Bytes(), &out); err != nil {
		_ = cmd.Wait()
		return nil, err
	}
	if err := cmd.Wait(); err != nil {
		return out, err
	}
	if ok, _ := out["ok"].(bool); !ok {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = "argos worker error"
		}
		return out, fmt.Errorf("%s", msg)
	}
	return out, nil
}

func (w *argosWorker) closeLocked() {
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
		_, _ = w.cmd.Process.Wait()
	}
	w.cmd = nil
	w.stdout = nil
	w.python = ""
}

func (w *argosWorker) ensureLocked() error {
	if w.cmd != nil && w.stdin != nil && w.stdout != nil {
		return nil
	}
	w.closeLocked()
	py := argosPythonPath()
	if py == "" {
		return fmt.Errorf("argos venv not installed")
	}
	if err := ensureArgosWorkerFile(); err != nil {
		return err
	}
	cmd := exec.Command(py, "-u", argosWorkerPath())
	cmd.Env = argosCmdEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	go streamLinesToLogs(stderr, "info", "translate")
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	w.cmd = cmd
	w.stdin = stdin
	w.stdout = sc
	w.python = py
	return nil
}

func (w *argosWorker) call(req map[string]any) (map[string]any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')

	tryOnce := func() (map[string]any, error) {
		if err := w.ensureLocked(); err != nil {
			return nil, err
		}
		if _, err := w.stdin.Write(payload); err != nil {
			w.closeLocked()
			return nil, err
		}
		if !w.stdout.Scan() {
			err := w.stdout.Err()
			w.closeLocked()
			if err == nil {
				err = io.EOF
			}
			return nil, err
		}
		var out map[string]any
		if err := json.Unmarshal(w.stdout.Bytes(), &out); err != nil {
			w.closeLocked()
			return nil, err
		}
		return out, nil
	}

	out, err := tryOnce()
	if err != nil {
		out, err = tryOnce()
	}
	if err != nil {
		return nil, err
	}
	if ok, _ := out["ok"].(bool); !ok {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = "argos worker error"
		}
		return out, fmt.Errorf("%s", msg)
	}
	return out, nil
}

func pythonHasArgos(py string) bool {
	if py == "" {
		return false
	}
	cmd := exec.Command(py, "-c", "import argostranslate")
	return cmd.Run() == nil
}

func argosInstalled() bool {
	return pythonHasArgos(argosPythonPath())
}

// argosExternalPython returns a non-managed python that can import argostranslate.
func argosExternalPython() string {
	managed := argosPythonPath()
	sysPy := systemPython()
	if sysPy == "" {
		return ""
	}
	if managed != "" {
		if absM, err1 := filepath.EvalSymlinks(managed); err1 == nil {
			if absS, err2 := filepath.EvalSymlinks(sysPy); err2 == nil && absM == absS {
				return ""
			}
		}
		if filepath.Clean(managed) == filepath.Clean(sysPy) {
			return ""
		}
	}
	if pythonHasArgos(sysPy) {
		return sysPy
	}
	return ""
}

func removeArgosVenv() error {
	appArgos.mu.Lock()
	appArgos.closeLocked()
	appArgos.mu.Unlock()
	venv := argosVenvDir()
	if _, err := os.Stat(venv); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	appLogs.Emit("info", "translate", "Removing Argos venv at "+venv)
	if err := os.RemoveAll(venv); err != nil {
		return err
	}
	appLogs.Emit("info", "translate", "Argos venv removed")
	return nil
}

func listArgosPackages() []string {
	out, err := appArgos.call(map[string]any{"op": "status"})
	if err != nil {
		return nil
	}
	raw, _ := out["packages"].([]any)
	var pkgs []string
	for _, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			pkgs = append(pkgs, s)
		}
	}
	return pkgs
}

func listArgosModels() []argosPackageSpec {
	if !argosInstalled() {
		return curatedArgosPairs
	}
	out, err := callArgosOnce(map[string]any{"op": "available_packages"})
	if err != nil {
		return curatedArgosPairs
	}
	raw, _ := out["models"].([]any)
	prefer := map[string]string{}
	for _, p := range curatedArgosPairs {
		prefer[p.ID] = p.Label
	}
	var models []argosPackageSpec
	for _, v := range raw {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		label, _ := m["label"].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if alt, ok := prefer[id]; ok {
			label = alt
		}
		if strings.TrimSpace(label) == "" {
			label = id
		}
		models = append(models, argosPackageSpec{ID: id, Label: label})
	}
	if len(models) == 0 {
		return curatedArgosPairs
	}
	return models
}

func translateInstallHints() []string {
	venv := argosVenvDir()
	sysPy := systemPython()
	if sysPy == "" {
		if runtime.GOOS == "windows" {
			sysPy = "python"
		} else {
			sysPy = "python3"
		}
	}
	var pip, py string
	if runtime.GOOS == "windows" {
		pip = filepath.Join(venv, "Scripts", "pip.exe")
		py = filepath.Join(venv, "Scripts", "python.exe")
	} else {
		pip = filepath.Join(venv, "bin", "pip")
		py = filepath.Join(venv, "bin", "python")
	}
	return []string{
		fmt.Sprintf("%s -m venv %s", sysPy, venv),
		fmt.Sprintf("%s install -U pip argostranslate fasttext-langdetect", pip),
		fmt.Sprintf(`%s -c "import argostranslate.package as p; p.update_package_index(); want={'en_zh','zh_en','en_ja','ja_en','en_ko','ko_en','en_es','es_en','en_fr','fr_en','en_de','de_en','en_ru','ru_en','en_zt','zt_en'}; installed={f'{x.from_code}_{x.to_code}' for x in p.get_installed_packages()};
[p.install_from_path(pkg.download()) for pkg in p.get_available_packages() if f'{pkg.from_code}_{pkg.to_code}' in want and f'{pkg.from_code}_{pkg.to_code}' not in installed]"`, py),
		"# Or use the control panel Install buttons after the venv exists.",
	}
}

func listTranslateEngines() []translateEngineInfo {
	managed := argosInstalled()
	extPy := argosExternalPython()
	external := extPy != ""
	installed := managed || external
	pkgs := []string(nil)
	ready := false
	if managed {
		pkgs = listArgosPackages()
		ready = len(pkgs) > 0
	}
	hint := "Offline Argos Translate (Python). News can call POST /translate on this helper."
	switch {
	case managed && !ready:
		hint = "Argos is installed but no language packs yet. Install at least en↔zh below."
	case !managed && external:
		hint = "System Argos detected at " + extPy + " (outside helper venv). Managed install is disabled."
	}
	return []translateEngineInfo{{
		ID:          "argos",
		Label:       "Argos Translate",
		Installed:   installed,
		Managed:     managed,
		External:    external && !managed,
		ExternalPy:  extPy,
		Ready:       ready,
		Recommended: true,
		Install:     translateInstallHints(),
		Hint:        hint,
		Python:      argosPythonPath(),
		Venv:        argosVenvDir(),
		Packages:    pkgs,
	}}
}

func streamLinesToLogs(r io.Reader, level, category string) {
	br := bufio.NewReader(r)
	var buf strings.Builder
	flush := func() {
		msg := strings.TrimSpace(strings.ReplaceAll(buf.String(), "\x1b", ""))
		buf.Reset()
		if msg == "" {
			return
		}
		if len(msg) > 500 {
			msg = msg[:500] + "…"
		}
		appLogs.Emit(level, category, msg)
	}
	for {
		b, err := br.ReadByte()
		if err != nil {
			flush()
			return
		}
		if b == '\n' || b == '\r' {
			flush()
			continue
		}
		if b == 0x1b { // strip ANSI CSI sequences from pip progress
			for {
				nb, e2 := br.ReadByte()
				if e2 != nil || (nb >= 'A' && nb <= 'Z') || (nb >= 'a' && nb <= 'z') {
					break
				}
			}
			continue
		}
		buf.WriteByte(b)
		if buf.Len() > 2000 {
			flush()
		}
	}
}

func runLoggedCmd(cmd *exec.Cmd, category string) error {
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
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		streamLinesToLogs(stdout, "info", category)
	}()
	go func() {
		defer wg.Done()
		streamLinesToLogs(stderr, "info", category)
	}()
	err = cmd.Wait()
	wg.Wait()
	return err
}

func runArgosVenvSetup() error {
	sysPy := systemPython()
	if sysPy == "" {
		return fmt.Errorf("python not found on PATH")
	}
	venv := argosVenvDir()
	if err := os.MkdirAll(filepath.Dir(venv), 0o755); err != nil {
		return err
	}
	if argosPythonPath() == "" {
		appLogs.Emit("info", "translate", "Creating Argos venv at "+venv)
		cmd := exec.Command(sysPy, "-m", "venv", venv)
		if err := runLoggedCmd(cmd, "translate"); err != nil {
			return fmt.Errorf("venv: %w", err)
		}
		appLogs.Emit("info", "translate", "Venv created")
	}
	py := argosPythonPath()
	if py == "" {
		return fmt.Errorf("venv python missing")
	}
	appLogs.Emit("info", "translate", "pip install -U pip argostranslate fasttext-langdetect (may take several minutes)…")
	cmd := exec.Command(py, "-m", "pip", "install", "-U", "pip", "argostranslate", "fasttext-langdetect")
	cmd.Env = append(os.Environ(), "PIP_DISABLE_PIP_VERSION_CHECK=1", "PYTHONUNBUFFERED=1")
	cmd.Env = append(cmd.Env, appSettings.get().proxyEnvVars()...)
	if err := runLoggedCmd(cmd, "translate"); err != nil {
		return fmt.Errorf("pip: %w", err)
	}
	appLogs.Emit("info", "translate", "Argos engine install finished")
	appArgos.mu.Lock()
	appArgos.closeLocked()
	appArgos.mu.Unlock()
	return nil
}

func installArgosPairs(pairs []string) error {
	if !argosInstalled() {
		if err := runArgosVenvSetup(); err != nil {
			return err
		}
	}
	if len(pairs) == 0 {
		for _, p := range curatedArgosPairs {
			pairs = append(pairs, p.ID)
		}
	}
	out, err := callArgosOnce(map[string]any{
		"op":    "install_packages",
		"pairs": pairs,
	})
	if err != nil {
		return err
	}
	if msg, _ := out["message"].(string); msg != "" {
		appLogs.Emit("info", "translate", msg)
	}
	restartArgosWorker()
	return nil
}

func uninstallArgosPairs(pairs []string) error {
	if len(pairs) == 0 {
		return nil
	}
	if !argosInstalled() {
		return fmt.Errorf("argos engine not installed")
	}
	out, err := callArgosOnce(map[string]any{
		"op":    "uninstall_packages",
		"pairs": pairs,
	})
	if err != nil {
		return err
	}
	if msg, _ := out["message"].(string); msg != "" {
		appLogs.Emit("info", "translate", msg)
	}
	restartArgosWorker()
	return nil
}

func doTranslate(q, source, target string, split bool) (map[string]any, error) {
	q = clipTranslateText(q)
	tgt := normalizeTranslateLang(target)
	if q == "" || tgt == "" {
		return nil, fmt.Errorf("q and target required")
	}
	src := normalizeTranslateLang(source)
	if src == "" {
		src = "auto"
	}
	out, err := appArgos.call(map[string]any{
		"op":     "translate",
		"q":      q,
		"source": src,
		"target": tgt,
		"split":  split,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"translatedText": out["translatedText"],
		"text":           out["translatedText"],
		"detectedSource": out["detectedSource"],
		"segments":       out["segments"],
		"source":         src,
		"target":         tgt,
	}, nil
}

func doTranslateBatch(items []translateItem, source, target string, split bool) (map[string]any, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("items required")
	}
	if len(items) > maxTranslateBatch {
		return nil, fmt.Errorf("too many items (max %d)", maxTranslateBatch)
	}
	tgt := normalizeTranslateLang(target)
	payloadItems := make([]map[string]any, 0, len(items))
	for _, it := range items {
		q := clipTranslateText(it.Q)
		if q == "" {
			continue
		}
		row := map[string]any{"q": q}
		if it.Source != "" {
			row["source"] = normalizeTranslateLang(it.Source)
			if row["source"] == "" {
				row["source"] = "auto"
			}
		}
		if it.Target != "" {
			row["target"] = normalizeTranslateLang(it.Target)
		}
		if it.ID != "" {
			row["id"] = it.ID
		}
		if it.Split != nil {
			row["split"] = *it.Split
		}
		payloadItems = append(payloadItems, row)
	}
	if len(payloadItems) == 0 {
		return nil, fmt.Errorf("items required")
	}
	src := normalizeTranslateLang(source)
	if src == "" {
		src = "auto"
	}
	req := map[string]any{
		"op":     "batch",
		"items":  payloadItems,
		"source": src,
		"split":  split,
	}
	if tgt != "" {
		req["target"] = tgt
	}
	out, err := appArgos.call(req)
	if err != nil {
		return nil, err
	}
	return map[string]any{"translations": out["translations"]}, nil
}

func handleTranslate(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		q := firstNonEmpty(r.URL.Query().Get("q"), r.URL.Query().Get("text"))
		source := firstNonEmpty(r.URL.Query().Get("source"), r.URL.Query().Get("sl"), r.URL.Query().Get("from"))
		if source == "" {
			source = "auto"
		}
		target := firstNonEmpty(r.URL.Query().Get("target"), r.URL.Query().Get("tl"), r.URL.Query().Get("to"))
		split := r.URL.Query().Get("split") != "0" && r.URL.Query().Get("split") != "false"
		out, err := doTranslate(q, source, target, split)
		if err != nil {
			logClient(r, "error", "translate", err.Error())
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		logClient(r, "info", "translate", fmt.Sprintf("%s→%s · %d chars", out["source"], out["target"], len(q)))
		writeJSON(w, http.StatusOK, out)
	case http.MethodPost:
		var body translateReq
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		split := true
		if body.Split != nil {
			split = *body.Split
		}
		if len(body.Items) > 0 {
			out, err := doTranslateBatch(body.Items, body.Source, body.Target, split)
			if err != nil {
				logClient(r, "error", "translate", err.Error())
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			logClient(r, "info", "translate", fmt.Sprintf("batch · %d items", len(body.Items)))
			writeJSON(w, http.StatusOK, out)
			return
		}
		q := body.Q
		if q == "" {
			q = body.Text
		}
		source := body.Source
		if source == "" {
			source = "auto"
		}
		out, err := doTranslate(q, source, body.Target, split)
		if err != nil {
			logClient(r, "error", "translate", err.Error())
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		logClient(r, "info", "translate", fmt.Sprintf("%s→%s · %d chars", out["source"], out["target"], len(q)))
		writeJSON(w, http.StatusOK, out)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleTranslateEngines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	engines := listTranslateEngines()
	ready := false
	for _, e := range engines {
		if e.Ready {
			ready = true
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"engines":   engines,
		"ready":     ready,
		"models":    listArgosModels(),
		"newsUrl":   newsEndpointURL("/translate", "q={text}&tl={target}"),
		"venv":      argosVenvDir(),
		"checkedAt": time.Now().Format(time.RFC3339),
	})
}

func handleTranslateInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Action string   `json:"action"` // engine | packages | delete
		Pairs  []string `json:"pairs"`
		Remove []string `json:"remove"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	action := body.Action
	if action == "" {
		action = "engine"
	}
	switch action {
	case "engine":
		if argosExternalPython() != "" && !argosInstalled() {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "argos already present on system Python; managed install disabled",
			})
			return
		}
		if err := runArgosVenvSetup(); err != nil {
			appLogs.Emit("error", "translate", "install engine failed: "+err.Error())
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "engines": listTranslateEngines()})
	case "packages":
		if len(body.Remove) > 0 {
			if err := uninstallArgosPairs(body.Remove); err != nil {
				appLogs.Emit("error", "translate", "remove packages failed: "+err.Error())
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
		}
		if len(body.Pairs) > 0 || len(body.Remove) == 0 {
			if err := installArgosPairs(body.Pairs); err != nil {
				appLogs.Emit("error", "translate", "install packages failed: "+err.Error())
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"packages": listArgosPackages(),
			"engines":  listTranslateEngines(),
		})
	case "delete":
		if !argosInstalled() {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no managed Argos venv to delete"})
			return
		}
		if err := removeArgosVenv(); err != nil {
			appLogs.Emit("error", "translate", "delete engine failed: "+err.Error())
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "engines": listTranslateEngines()})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
	}
}
