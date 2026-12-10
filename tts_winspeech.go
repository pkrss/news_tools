package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

type winSpeechLangSpec struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Curated language packs that typically include Windows Text-to-Speech voices.
var curatedWinSpeechLangs = []winSpeechLangSpec{
	{ID: "zh-CN", Label: "中文（简体）"},
	{ID: "zh-TW", Label: "中文（繁體）"},
	{ID: "en-US", Label: "English (US)"},
	{ID: "en-GB", Label: "English (UK)"},
	{ID: "ja-JP", Label: "日本語"},
	{ID: "ko-KR", Label: "한국어"},
	{ID: "de-DE", Label: "Deutsch"},
	{ID: "fr-FR", Label: "Français"},
	{ID: "es-ES", Label: "Español (España)"},
	{ID: "es-MX", Label: "Español (México)"},
	{ID: "it-IT", Label: "Italiano"},
	{ID: "pt-BR", Label: "Português (Brasil)"},
	{ID: "ru-RU", Label: "Русский"},
	{ID: "hi-IN", Label: "हिन्दी"},
	{ID: "th-TH", Label: "ไทย"},
	{ID: "vi-VN", Label: "Tiếng Việt"},
}

type winInstalledLang struct {
	ID            string   `json:"id"`
	Features      []string `json:"features"`
	TextToSpeech  bool     `json:"textToSpeech"`
	Speech        bool     `json:"speech"`
	VoiceCount    int      `json:"voiceCount"`
	Voices        []string `json:"voices,omitempty"`
}

var (
	winSpeechJobMu sync.Mutex
	winSpeechBusy  bool
	winSpeechJob   string
)

func winSpeechBusyStatus() (bool, string) {
	winSpeechJobMu.Lock()
	defer winSpeechJobMu.Unlock()
	return winSpeechBusy, winSpeechJob
}

func setWinSpeechBusy(busy bool, job string) {
	winSpeechJobMu.Lock()
	winSpeechBusy = busy
	winSpeechJob = job
	winSpeechJobMu.Unlock()
}

func normalizeWinLangID(code string) string {
	c := strings.TrimSpace(strings.ReplaceAll(code, "_", "-"))
	if c == "" {
		return ""
	}
	parts := strings.Split(c, "-")
	if len(parts) == 1 {
		return strings.ToLower(parts[0])
	}
	parts[0] = strings.ToLower(parts[0])
	for i := 1; i < len(parts); i++ {
		if len(parts[i]) <= 3 {
			parts[i] = strings.ToUpper(parts[i])
		}
	}
	return strings.Join(parts, "-")
}

func openWindowsSettingsURI(uri string) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("windows only")
	}
	uri = strings.TrimSpace(uri)
	if uri == "" {
		uri = "ms-settings:speech"
	}
	if !strings.HasPrefix(strings.ToLower(uri), "ms-settings:") {
		return fmt.Errorf("invalid settings uri")
	}
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", uri).Start()
}

func listInstalledWinLanguages() ([]winInstalledLang, error) {
	if runtime.GOOS != "windows" {
		return nil, fmt.Errorf("windows only")
	}
	// One language per line: id<TAB>comma-separated features.
	// Note: @(Get-InstalledLanguage) wraps the List as one element — use .Item(i).
	script := `
$ProgressPreference='SilentlyContinue'
Import-Module LanguagePackManagement -ErrorAction SilentlyContinue | Out-Null
$langs = Get-InstalledLanguage -ErrorAction Stop
for ($i = 0; $i -lt $langs.Count; $i++) {
  $lang = $langs.Item($i)
  Write-Output ($lang.LanguageId.ToString() + [char]9 + $lang.LanguageFeatures.ToString())
}
`
	out, err := powershellEncoded(script).Output()
	if err != nil {
		return nil, fmt.Errorf("Get-InstalledLanguage: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	voices := listWindowsVoices()
	byLang := map[string][]string{}
	for _, v := range voices {
		if v.Engine != "winrt" {
			continue
		}
		key := strings.ToLower(strings.ReplaceAll(v.Lang, "_", "-"))
		byLang[key] = append(byLang[key], v.ID)
		base := strings.Split(key, "-")[0]
		if base != key {
			byLang[base] = append(byLang[base], v.ID)
		}
	}
	var langs []winInstalledLang
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		idPart, featPart, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		id := normalizeWinLangID(idPart)
		if id == "" || strings.EqualFold(id, "und-Hans") {
			continue
		}
		var features []string
		for _, p := range strings.Split(featPart, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				features = append(features, p)
			}
		}
		hasTTS, hasSpeech := false, false
		for _, f := range features {
			if strings.EqualFold(f, "TextToSpeech") {
				hasTTS = true
			}
			if strings.EqualFold(f, "Speech") {
				hasSpeech = true
			}
		}
		key := strings.ToLower(id)
		base := strings.Split(key, "-")[0]
		vs := byLang[key]
		if len(vs) == 0 {
			vs = byLang[base]
		}
		seen := map[string]bool{}
		var uniq []string
		for _, n := range vs {
			if seen[n] {
				continue
			}
			seen[n] = true
			uniq = append(uniq, n)
		}
		langs = append(langs, winInstalledLang{
			ID:           id,
			Features:     features,
			TextToSpeech: hasTTS,
			Speech:       hasSpeech,
			VoiceCount:   len(uniq),
			Voices:       uniq,
		})
	}
	return langs, nil
}

func runElevatedLanguageCommand(action, language string) error {
	language = normalizeWinLangID(language)
	if language == "" {
		return fmt.Errorf("language required")
	}
	var inner string
	switch action {
	case "install":
		inner = fmt.Sprintf("Install-Language -Language '%s' -CopyToSettings", psSingleQuoted(language))
	case "uninstall":
		inner = fmt.Sprintf("Uninstall-Language -Language '%s'", psSingleQuoted(language))
	default:
		return fmt.Errorf("unknown action")
	}
	// UAC elevation; waits until the elevated PowerShell exits.
	script := fmt.Sprintf(`
$ProgressPreference='SilentlyContinue'
$cmd = '%s'
$p = Start-Process -FilePath powershell.exe -Verb RunAs -Wait -PassThru -ArgumentList @('-NoProfile','-ExecutionPolicy','Bypass','-Command', $cmd)
if ($null -eq $p) { throw 'UAC cancelled or elevation failed' }
if ($p.ExitCode -ne 0) { throw ("elevated process exit " + $p.ExitCode) }
`, psSingleQuoted(inner))
	out, err := powershellEncoded(script).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

func windowsSpeechStatus() map[string]any {
	busy, job := winSpeechBusyStatus()
	installed, err := listInstalledWinLanguages()
	if err != nil {
		appLogs.Emit("warn", "tts", "list installed languages: "+err.Error())
		installed = nil
	}
	invalidateWindowsVoicesCache()
	voices := listWindowsVoices()
	var winrt []ttsVoiceInfo
	for _, v := range voices {
		if v.Engine == "winrt" {
			winrt = append(winrt, v)
		}
	}
	type packRow struct {
		ID           string `json:"id"`
		Label        string `json:"label"`
		Installed    bool   `json:"installed"`
		TextToSpeech bool   `json:"textToSpeech"`
		VoiceCount   int    `json:"voiceCount"`
	}
	var packs []packRow
	for _, spec := range curatedWinSpeechLangs {
		row := packRow{ID: spec.ID, Label: spec.Label}
		for _, l := range installed {
			if strings.EqualFold(l.ID, spec.ID) {
				row.Installed = true
				row.TextToSpeech = l.TextToSpeech
				row.VoiceCount = l.VoiceCount
				break
			}
		}
		packs = append(packs, row)
	}
	return map[string]any{
		"supported":  runtime.GOOS == "windows",
		"busy":       busy,
		"job":        job,
		"installed":  installed,
		"voices":     winrt,
		"packs":      packs,
		"settings": map[string]string{
			"speech":   "ms-settings:speech",
			"language": "ms-settings:regionlanguage",
		},
		"hint":      "Install-Language adds Windows Text-to-Speech voices (same as Settings → Time & language). UAC approval required.",
		"checkedAt": time.Now().Format(time.RFC3339),
	}
}

func handleWindowsSpeech(w http.ResponseWriter, r *http.Request) {
	if runtime.GOOS != "windows" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "windows_only"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, windowsSpeechStatus())
	case http.MethodPost:
		var body struct {
			Action   string `json:"action"` // install | uninstall | openSettings | refresh
			Language string `json:"language"`
			Page     string `json:"page"` // speech | language
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		action := strings.ToLower(strings.TrimSpace(body.Action))
		switch action {
		case "refresh":
			invalidateWindowsVoicesCache()
			writeJSON(w, http.StatusOK, windowsSpeechStatus())
		case "opensettings", "open_settings":
			uri := "ms-settings:speech"
			page := strings.ToLower(strings.TrimSpace(body.Page))
			if page == "language" || page == "regionlanguage" {
				uri = "ms-settings:regionlanguage"
			}
			if err := openWindowsSettingsURI(uri); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
			appLogs.Emit("info", "tts", "opened "+uri)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uri": uri})
		case "install", "uninstall":
			lang := normalizeWinLangID(body.Language)
			if lang == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "language required"})
				return
			}
			busy, job := winSpeechBusyStatus()
			if busy {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "busy", "job": job})
				return
			}
			setWinSpeechBusy(true, action+" "+lang)
			appLogs.Emit("info", "tts", action+" language "+lang+" (UAC may prompt)…")
			go func() {
				defer setWinSpeechBusy(false, "")
				if err := runElevatedLanguageCommand(action, lang); err != nil {
					appLogs.Emit("error", "tts", action+" "+lang+" failed: "+err.Error())
					return
				}
				invalidateWindowsVoicesCache()
				appLogs.Emit("info", "tts", action+" "+lang+" finished; refresh voices in the panel")
			}()
			writeJSON(w, http.StatusAccepted, map[string]any{
				"status":   "started",
				"action":   action,
				"language": lang,
				"message":  "Elevated PowerShell started; approve UAC if prompted. Watch Logs for progress.",
			})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
