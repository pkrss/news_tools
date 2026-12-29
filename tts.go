package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
)

const (
	maxTTSChars     = 4500
	defaultTTSRate  = 1.0
	piperModelsRel  = "piper"
	piperBinName    = "piper"
	kokoroModelsRel = "kokoro"
	sherpaTTSBin    = "sherpa-onnx-offline-tts"
)

type ttsRequest struct {
	Text  string  `json:"text"`
	Sid   int     `json:"sid"`
	Lang  string  `json:"lang"`
	Voice string  `json:"voice"`
	Rate  float64 `json:"rate"`
	Loop  bool    `json:"loop"`
	Q     string  `json:"q"` // alias for text (URL templates)
}

type ttsEngineInfo struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	Installed     bool     `json:"installed"`
	Managed       bool     `json:"managed,omitempty"`       // helper-owned under dataDir
	External      bool     `json:"external,omitempty"`      // found outside helper dataDir
	CanAudio      bool     `json:"canAudio"`                // can produce WAV for /tts
	CanSpeak      bool     `json:"canSpeak"`                // can play locally
	SpeakControls []string `json:"speakControls,omitempty"` // e.g. rate
	Recommended   bool     `json:"recommended"`
	Install       []string `json:"install,omitempty"`
	Hint          string   `json:"hint,omitempty"`
	Path          string   `json:"path,omitempty"`
}

var (
	speakMu      sync.Mutex
	speakCmd     *exec.Cmd
	speakBusy    bool
	speakLooping bool
	speakGen     uint64

	winVoicesMu    sync.Mutex
	winVoicesCache []ttsVoiceInfo
	winVoicesAt    time.Time
)

type ttsVoiceInfo struct {
	ID     string `json:"id"`
	Lang   string `json:"lang"`
	Label  string `json:"label"`
	Engine string `json:"engine"`
	Path   string `json:"path,omitempty"`
}

type piperModelSpec struct {
	ID       string `json:"id"`
	Lang     string `json:"lang"`
	Label    string `json:"label"`
	URL      string `json:"url"`
	SizeHint string `json:"sizeHint"`
}

var curatedPiperModels = []piperModelSpec{
	{
		ID: "en_US-lessac-medium", Lang: "en-US", Label: "English US · lessac (medium)",
		URL:      "https://huggingface.co/rhasspy/piper-voices/resolve/main/en/en_US/lessac/medium/en_US-lessac-medium.onnx",
		SizeHint: "~63MB",
	},
	{
		ID: "zh_CN-huayan-medium", Lang: "zh-CN", Label: "中文 · huayan (medium)",
		URL:      "https://huggingface.co/rhasspy/piper-voices/resolve/main/zh/zh_CN/huayan/medium/zh_CN-huayan-medium.onnx",
		SizeHint: "~63MB",
	},
	{
		ID: "en_GB-alan-medium", Lang: "en-GB", Label: "English GB · alan (medium)",
		URL:      "https://huggingface.co/rhasspy/piper-voices/resolve/main/en/en_GB/alan/medium/en_GB-alan-medium.onnx",
		SizeHint: "~63MB",
	},
	{
		ID: "ja_JP-hi_fi_captain-medium", Lang: "ja-JP", Label: "日本語 · hi_fi_captain (medium)",
		URL:      "https://huggingface.co/rhasspy/piper-voices/resolve/main/ja/ja_JP/hi_fi_captain/medium/ja_JP-hi_fi_captain-medium.onnx",
		SizeHint: "~76MB",
	},
}

var (
	ttsDataOnce sync.Once
	ttsDataDir  string
)

func dataDir() string {
	ttsDataOnce.Do(func() {
		if runtime.GOOS == "windows" {
			if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
				ttsDataDir = filepath.Join(local, "pkrss-helper")
			} else if home, err := os.UserHomeDir(); err == nil && home != "" {
				ttsDataDir = filepath.Join(home, "AppData", "Local", "pkrss-helper")
			} else {
				ttsDataDir = filepath.Join(os.TempDir(), "pkrss-helper")
			}
			// One-time copy of settings from legacy ~/.local/share path.
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				legacy := filepath.Join(home, ".local", "share", "pkrss-helper", "settings.json")
				dest := filepath.Join(ttsDataDir, "settings.json")
				if !fileExists(dest) && fileExists(legacy) {
					_ = os.MkdirAll(ttsDataDir, 0o755)
					if b, err := os.ReadFile(legacy); err == nil {
						_ = os.WriteFile(dest, b, 0o644)
					}
				}
			}
		} else {
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				ttsDataDir = filepath.Join(os.TempDir(), "pkrss-helper")
			} else {
				ttsDataDir = filepath.Join(home, ".local", "share", "pkrss-helper")
			}
		}
		_ = os.MkdirAll(filepath.Join(ttsDataDir, piperModelsRel), 0o755)
		_ = os.MkdirAll(filepath.Join(ttsDataDir, sherpaModelsRel), 0o755)
	})
	return ttsDataDir
}

// powershellEncoded runs a PowerShell script via -EncodedCommand (UTF-16LE).
func powershellEncoded(script string) *exec.Cmd {
	u16 := utf16.Encode([]rune(script))
	buf := make([]byte, len(u16)*2)
	for i, r := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], r)
	}
	enc := base64.StdEncoding.EncodeToString(buf)
	return exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", enc)
}

func sapiRate(rate float64) int {
	psRate := int((rate - 1.0) * 5)
	if psRate < -10 {
		return -10
	}
	if psRate > 10 {
		return 10
	}
	return psRate
}

func winrtSpeakingRate(rate float64) float64 {
	// Windows.Media.SpeechSynthesis Options.SpeakingRate: typically 0.5–6.0.
	if rate < 0.5 {
		return 0.5
	}
	if rate > 6 {
		return 6
	}
	return rate
}

func psSingleQuoted(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func trimJSONPayload(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "["); i >= 0 {
		return raw[i:]
	}
	if i := strings.Index(raw, "{"); i >= 0 {
		return raw[i:]
	}
	return raw
}

func resolveWindowsVoice(lang, want string) ttsVoiceInfo {
	voices := listWindowsVoices()
	want = strings.TrimSpace(want)
	if want != "" && !strings.EqualFold(want, "default") {
		for _, v := range voices {
			if strings.EqualFold(v.ID, want) {
				return v
			}
		}
	}
	v := pickVoice(voices, lang, "")
	if v.ID != "" {
		return v
	}
	return ttsVoiceInfo{ID: "default", Lang: lang, Engine: "winrt", Label: "System default"}
}

func invalidateWindowsVoicesCache() {
	winVoicesMu.Lock()
	winVoicesCache = nil
	winVoicesAt = time.Time{}
	winVoicesMu.Unlock()
}

// listWindowsVoices prefers WinRT voices (Settings → Speech), then classic SAPI Desktop voices.
func listWindowsVoices() []ttsVoiceInfo {
	if runtime.GOOS != "windows" {
		return nil
	}
	winVoicesMu.Lock()
	defer winVoicesMu.Unlock()
	if time.Since(winVoicesAt) < 5*time.Minute && winVoicesCache != nil {
		return winVoicesCache
	}
	script := `
$ProgressPreference='SilentlyContinue'
$rows = @()
try {
  $null = [Windows.Media.SpeechSynthesis.SpeechSynthesizer,Windows.Media.SpeechSynthesis,ContentType=WindowsRuntime]
  foreach ($v in [Windows.Media.SpeechSynthesis.SpeechSynthesizer]::AllVoices) {
    $rows += [PSCustomObject]@{ Name = [string]$v.DisplayName; Culture = [string]$v.Language; Api = 'winrt' }
  }
} catch {}
try {
  Add-Type -AssemblyName System.Speech
  $s = New-Object System.Speech.Synthesis.SpeechSynthesizer
  foreach ($iv in $s.GetInstalledVoices()) {
    $v = $iv.VoiceInfo
    $rows += [PSCustomObject]@{ Name = [string]$v.Name; Culture = [string]$v.Culture.Name; Api = 'sapi' }
  }
} catch {}
$rows | ConvertTo-Json -Compress
`
	out, err := powershellEncoded(script).Output()
	fallback := []ttsVoiceInfo{{ID: "default", Lang: "en-US", Label: "System default", Engine: "sapi"}}
	if err != nil {
		winVoicesCache = fallback
		winVoicesAt = time.Now().Add(-4 * time.Minute)
		return winVoicesCache
	}
	raw := trimJSONPayload(string(out))
	type row struct {
		Name    string `json:"Name"`
		Culture string `json:"Culture"`
		Api     string `json:"Api"`
	}
	var rows []row
	if strings.HasPrefix(raw, "{") {
		var one row
		if json.Unmarshal([]byte(raw), &one) == nil && one.Name != "" {
			rows = []row{one}
		}
	} else if raw != "" {
		_ = json.Unmarshal([]byte(raw), &rows)
	}
	seen := map[string]bool{}
	var voices []ttsVoiceInfo
	for _, r := range rows {
		name := strings.TrimSpace(r.Name)
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		lang := strings.TrimSpace(r.Culture)
		if lang == "" {
			lang = "en-US"
		}
		api := strings.ToLower(strings.TrimSpace(r.Api))
		if api != "winrt" {
			api = "sapi"
		}
		label := name + " (" + lang + ")"
		if api == "sapi" {
			label += " · SAPI"
		}
		voices = append(voices, ttsVoiceInfo{
			ID: name, Lang: lang, Label: label, Engine: api,
		})
	}
	if len(voices) == 0 {
		winVoicesCache = fallback
		winVoicesAt = time.Now().Add(-4 * time.Minute)
		return winVoicesCache
	}
	winVoicesCache = voices
	winVoicesAt = time.Now()
	return winVoicesCache
}

func winrtPSHelpers() string {
	// Go raw strings cannot contain backticks; PowerShell needs IAsyncOperation`1.
	return "$ProgressPreference='SilentlyContinue'\n" +
		"Add-Type -AssemblyName System.Runtime.WindowsRuntime | Out-Null\n" +
		"$asTask = [System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {\n" +
		"  $_.Name -eq 'AsTask' -and $_.IsGenericMethod -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation`1'\n" +
		"} | Select-Object -First 1\n" +
		"function Await-WinRT($op, [type]$t) {\n" +
		"  $m = $asTask.MakeGenericMethod($t)\n" +
		"  $task = $m.Invoke($null, @($op))\n" +
		"  $null = $task.Wait()\n" +
		"  $task.Result\n" +
		"}\n" +
		"$null = [Windows.Media.SpeechSynthesis.SpeechSynthesizer,Windows.Media.SpeechSynthesis,ContentType=WindowsRuntime]\n"
}

func buildWinRTWavScript(text, voice, outPath string, rate float64) string {
	sel := ""
	if voice != "" && !strings.EqualFold(voice, "default") {
		sel = fmt.Sprintf(`$v = [Windows.Media.SpeechSynthesis.SpeechSynthesizer]::AllVoices | Where-Object { $_.DisplayName -eq '%s' } | Select-Object -First 1; if ($v) { $synth.Voice = $v }`, psSingleQuoted(voice))
	}
	return winrtPSHelpers() + fmt.Sprintf(`
$synth = [Windows.Media.SpeechSynthesis.SpeechSynthesizer]::new()
%s
$synth.Options.SpeakingRate = %s
$stream = Await-WinRT ($synth.SynthesizeTextToStreamAsync('%s')) ([Windows.Media.SpeechSynthesis.SpeechSynthesisStream])
$net = [System.IO.WindowsRuntimeStreamExtensions]::AsStreamForRead($stream)
$fs = [IO.File]::Create('%s')
try { $net.CopyTo($fs) } finally { $fs.Dispose(); $net.Dispose(); $synth.Dispose() }
`, sel, strconv.FormatFloat(winrtSpeakingRate(rate), 'f', 3, 64), psSingleQuoted(text), psSingleQuoted(outPath))
}

func buildWinRTSpeakScript(text, voice string, rate float64) string {
	sel := ""
	if voice != "" && !strings.EqualFold(voice, "default") {
		sel = fmt.Sprintf(`$v = [Windows.Media.SpeechSynthesis.SpeechSynthesizer]::AllVoices | Where-Object { $_.DisplayName -eq '%s' } | Select-Object -First 1; if ($v) { $synth.Voice = $v }`, psSingleQuoted(voice))
	}
	return winrtPSHelpers() + fmt.Sprintf(`
$synth = [Windows.Media.SpeechSynthesis.SpeechSynthesizer]::new()
%s
$synth.Options.SpeakingRate = %s
$stream = Await-WinRT ($synth.SynthesizeTextToStreamAsync('%s')) ([Windows.Media.SpeechSynthesis.SpeechSynthesisStream])
$tmp = [IO.Path]::Combine([IO.Path]::GetTempPath(), ('pkrss-winrt-' + [guid]::NewGuid().ToString('n') + '.wav'))
$net = [System.IO.WindowsRuntimeStreamExtensions]::AsStreamForRead($stream)
$fs = [IO.File]::Create($tmp)
try { $net.CopyTo($fs) } finally { $fs.Dispose(); $net.Dispose(); $synth.Dispose() }
$player = New-Object System.Media.SoundPlayer $tmp
try { $player.PlaySync() } finally { $player.Dispose(); Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
`, sel, strconv.FormatFloat(winrtSpeakingRate(rate), 'f', 3, 64), psSingleQuoted(text))
}

func buildSAPIWavScript(text, voice, outPath string, rate float64) string {
	voiceLine := ""
	if voice != "" && !strings.EqualFold(voice, "default") {
		voiceLine = fmt.Sprintf("$s.SelectVoice('%s'); ", psSingleQuoted(voice))
	}
	return fmt.Sprintf(
		"$ProgressPreference='SilentlyContinue'; Add-Type -AssemblyName System.Speech; $s = New-Object System.Speech.Synthesis.SpeechSynthesizer; $s.Rate = %d; %s$s.SetOutputToWaveFile('%s'); $s.Speak('%s'); $s.Dispose()",
		sapiRate(rate), voiceLine, psSingleQuoted(outPath), psSingleQuoted(text),
	)
}

func buildSAPISpeakScript(text, voice string, rate float64) string {
	voiceLine := ""
	if voice != "" && !strings.EqualFold(voice, "default") {
		voiceLine = fmt.Sprintf("$s.SelectVoice('%s'); ", psSingleQuoted(voice))
	}
	return fmt.Sprintf(
		"$ProgressPreference='SilentlyContinue'; Add-Type -AssemblyName System.Speech; $s = New-Object System.Speech.Synthesis.SpeechSynthesizer; $s.Rate = %d; %s$s.Speak('%s'); $s.Dispose()",
		sapiRate(rate), voiceLine, psSingleQuoted(text),
	)
}

func piperModelsDir() string {
	return filepath.Join(dataDir(), piperModelsRel)
}

func normalizeTTSText(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if len([]rune(s)) > maxTTSChars {
		s = string([]rune(s)[:maxTTSChars])
	}
	return s
}

func parseTTSRate(v float64) float64 {
	if v <= 0 {
		return defaultTTSRate
	}
	if v < 0.5 {
		return 0.5
	}
	if v > 2 {
		return 2
	}
	return v
}

// detectLang returns BCP-47-ish tag from script heuristics; empty if unclear.
func detectLang(text string) string {
	var cjk, kana, hangul, latin, cyrillic, arabic int
	for _, r := range text {
		switch {
		case unicode.In(r, unicode.Han):
			cjk++
		case unicode.In(r, unicode.Hiragana, unicode.Katakana):
			kana++
		case unicode.In(r, unicode.Hangul):
			hangul++
		case unicode.In(r, unicode.Cyrillic):
			cyrillic++
		case unicode.In(r, unicode.Arabic):
			arabic++
		case unicode.In(r, unicode.Latin):
			latin++
		}
	}
	switch {
	case kana > 0:
		return "ja-JP"
	case hangul > 0:
		return "ko-KR"
	case cjk > 0:
		return "zh-CN"
	case cyrillic > latin && cyrillic > 0:
		return "ru-RU"
	case arabic > latin && arabic > 0:
		return "ar"
	case latin > 0:
		return "en-US"
	default:
		return "en-US"
	}
}

func resolveLang(lang, text string) string {
	l := strings.TrimSpace(lang)
	if l == "" || strings.EqualFold(l, "auto") {
		return detectLang(text)
	}
	return strings.ReplaceAll(l, "_", "-")
}

func lookPath(names ...string) string {
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

func aptInstallCmd(pkgs ...string) []string {
	return []string{"sudo apt-get update && sudo apt-get install -y " + strings.Join(pkgs, " ")}
}

func listEngines() []ttsEngineInfo {
	espeak := lookPath("espeak-ng", "espeak")
	spd := lookPath("spd-say")
	piper, piperManaged := resolvePiperBin()
	piperExternal := !piperManaged && piper != ""

	var out []ttsEngineInfo
	switch runtime.GOOS {
	case "darwin":
		out = append(out, ttsEngineInfo{
			ID: "say", Label: "macOS say", Installed: lookPath("say") != "",
			CanAudio: true, CanSpeak: true, SpeakControls: []string{"rate"}, Recommended: true,
			Hint: "Built into macOS.",
		})
	case "windows":
		out = append(out, ttsEngineInfo{
			ID: "sapi", Label: "Windows Speech", Installed: true,
			CanAudio: true, CanSpeak: true, SpeakControls: []string{"rate"}, Recommended: true,
			Hint: "Uses Windows.Media.SpeechSynthesis (Settings → Speech voices) with classic SAPI fallback.",
		})
	default:
		espeakInstall := aptInstallCmd("espeak-ng")
		out = append(out, ttsEngineInfo{
			ID: "espeak-ng", Label: "eSpeak NG", Installed: espeak != "",
			CanAudio: true, CanSpeak: true, SpeakControls: []string{"rate"}, Recommended: true,
			Install: espeakInstall,
			Hint:    "Lightweight offline TTS; best default for network audio.",
		})
		out = append(out, ttsEngineInfo{
			ID: "spd-say", Label: "Speech Dispatcher", Installed: spd != "",
			CanAudio: false, CanSpeak: true, Recommended: false,
			Install: aptInstallCmd("speech-dispatcher"),
			Hint:    "Local playback only (no WAV export).",
		})
	}

	piperHint := "Neural TTS. Use Install to fetch the binary into the helper data dir, then manage voice models below."
	if piperManaged {
		piperHint = "Managed Piper binary under helper data dir. Delete only removes the helper install."
	} else if piperExternal {
		piperHint = "System Piper detected at " + piper + ". Managed Install still available; Delete only removes helper-owned installs."
	}
	piperInstall := []string{
		"# Or use the control panel Install Piper engine button",
		"# Manual: download from https://github.com/rhasspy/piper/releases into " + piperRuntimeDir(),
	}
	out = append(out, ttsEngineInfo{
		ID: "piper", Label: "Piper (small neural)", Installed: piper != "",
		Managed: piperManaged, External: piperExternal, Path: piper,
		CanAudio: true, CanSpeak: false, Recommended: true,
		Install: piperInstall, Hint: piperHint,
	})

	sherpaPy := sherpaPythonPath()
	sherpaExt := sherpaExternalPython()
	sherpaReady := len(sherpaDiscoverModels()) > 0
	sherpaManaged := sherpaPy != ""
	sherpaRuntime := sherpaResolvePython() != ""
	sherpaInstalled := sherpaManaged || sherpaExt != "" || sherpaReady
	sherpaPath := sherpaPy
	if sherpaPath == "" {
		sherpaPath = sherpaExt
	}
	sherpaHint := "Higher-quality neural TTS (Piper/Mimic3/MMS + Kokoro). Install Sherpa-onnx Python, then select voice models below."
	if sherpaInstalled && !sherpaReady {
		sherpaHint = "Sherpa-onnx Python is installed; download at least one voice model below."
	} else if sherpaManaged && sherpaReady {
		sherpaHint = "Managed Sherpa-onnx Python + voices ready. Delete only removes the helper venv (models kept unless removed below)."
	} else if sherpaExt != "" {
		sherpaHint = "System Python with Sherpa-onnx detected at " + sherpaExt + ". Managed Install still available; Delete only removes helper-owned installs."
	}
	out = append(out, ttsEngineInfo{
		ID: "sherpa-kokoro", Label: "Sherpa-onnx voices",
		Installed: sherpaInstalled, Managed: sherpaManaged, External: sherpaExt != "", Path: sherpaPath,
		CanAudio: sherpaRuntime && sherpaReady, CanSpeak: false, Recommended: false,
		Install: sherpaInstallHints(), Hint: sherpaHint,
	})
	return out
}

func kokoroModelsDir() string {
	return filepath.Join(dataDir(), kokoroModelsRel)
}

func preferredAudioEngine() string {
	if len(sherpaDiscoverModels()) > 0 && sherpaResolvePython() != "" {
		return "sherpa-kokoro"
	}
	for _, e := range listEngines() {
		if e.Installed && e.CanAudio {
			if e.ID == "piper" {
				if len(listPiperVoices()) > 0 {
					return e.ID
				}
				continue
			}
			return e.ID
		}
	}
	if bin, _ := resolvePiperBin(); bin != "" && len(listPiperVoices()) > 0 {
		return "piper"
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func listPiperVoices() []ttsVoiceInfo {
	dir := piperModelsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []ttsVoiceInfo
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			onnx := findONNX(filepath.Join(dir, name))
			if onnx == "" {
				continue
			}
			lang := langFromPiperID(name)
			out = append(out, ttsVoiceInfo{
				ID: name, Lang: lang, Label: name, Engine: "piper", Path: onnx,
			})
			continue
		}
		if !strings.HasSuffix(name, ".onnx") {
			continue
		}
		id := strings.TrimSuffix(name, ".onnx")
		out = append(out, ttsVoiceInfo{
			ID: id, Lang: langFromPiperID(id), Label: id, Engine: "piper",
			Path: filepath.Join(dir, name),
		})
	}
	return out
}

func findONNX(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".onnx") {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

func langFromPiperID(id string) string {
	// en_US-lessac-medium → en-US
	parts := strings.SplitN(id, "-", 2)
	if len(parts) == 0 {
		return "en-US"
	}
	return strings.ReplaceAll(parts[0], "_", "-")
}

func listEspeakVoices() []ttsVoiceInfo {
	bin := lookPath("espeak-ng", "espeak")
	if bin == "" {
		return nil
	}
	cmd := exec.Command(bin, "--voices")
	out, err := cmd.Output()
	if err != nil {
		return defaultEspeakVoices()
	}
	var voices []ttsVoiceInfo
	for i, line := range strings.Split(string(out), "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		// Pty Language Age/Gender VoiceName File ...
		// -v needs Language/File id (cmn), not VoiceName (Chinese_...).
		lang := fields[1]
		name := fields[3]
		id := lang
		if len(fields) >= 5 {
			file := fields[4]
			if i := strings.LastIndex(file, "/"); i >= 0 {
				id = file[i+1:]
			} else if file != "" {
				id = file
			}
		}
		voices = append(voices, ttsVoiceInfo{
			ID: id, Lang: normalizeEspeakLang(lang), Label: name + " (" + lang + ")", Engine: "espeak-ng",
		})
	}
	if len(voices) == 0 {
		return defaultEspeakVoices()
	}
	return voices
}

func defaultEspeakVoices() []ttsVoiceInfo {
	return []ttsVoiceInfo{
		{ID: "en", Lang: "en", Label: "English", Engine: "espeak-ng"},
		{ID: "en-us", Lang: "en-US", Label: "English (US)", Engine: "espeak-ng"},
		{ID: "zh", Lang: "zh", Label: "Chinese", Engine: "espeak-ng"},
		{ID: "ja", Lang: "ja", Label: "Japanese", Engine: "espeak-ng"},
		{ID: "ko", Lang: "ko", Label: "Korean", Engine: "espeak-ng"},
		{ID: "de", Lang: "de", Label: "German", Engine: "espeak-ng"},
		{ID: "fr", Lang: "fr", Label: "French", Engine: "espeak-ng"},
		{ID: "es", Lang: "es", Label: "Spanish", Engine: "espeak-ng"},
		{ID: "ru", Lang: "ru", Label: "Russian", Engine: "espeak-ng"},
	}
}

func normalizeEspeakLang(lang string) string {
	lang = strings.ReplaceAll(lang, "_", "-")
	parts := strings.Split(lang, "-")
	if len(parts) >= 2 {
		return parts[0] + "-" + strings.ToUpper(parts[1])
	}
	return lang
}

func listSayVoices() []ttsVoiceInfo {
	if runtime.GOOS != "darwin" {
		return nil
	}
	out, err := exec.Command("say", "-v", "?").Output()
	if err != nil {
		return nil
	}
	var voices []ttsVoiceInfo
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		lang := fields[1]
		voices = append(voices, ttsVoiceInfo{
			ID: name, Lang: lang, Label: name + " (" + lang + ")", Engine: "say",
		})
	}
	return voices
}

func listAllVoices() []ttsVoiceInfo {
	var out []ttsVoiceInfo
	out = append(out, listSherpaVoices()...)
	out = append(out, listPiperVoices()...)
	out = append(out, listEspeakVoices()...)
	out = append(out, listSayVoices()...)
	out = append(out, listWindowsVoices()...)
	return out
}

func pickVoice(voices []ttsVoiceInfo, lang, want string) ttsVoiceInfo {
	want = strings.TrimSpace(want)
	if want != "" {
		for _, v := range voices {
			if strings.EqualFold(v.ID, want) {
				return v
			}
		}
	}
	lang = strings.ToLower(strings.ReplaceAll(lang, "_", "-"))
	base := strings.Split(lang, "-")[0]
	var baseHit *ttsVoiceInfo
	for i := range voices {
		v := &voices[i]
		vl := strings.ToLower(strings.ReplaceAll(v.Lang, "_", "-"))
		if vl == lang || strings.HasPrefix(vl, lang) {
			return *v
		}
		if baseHit == nil && (vl == base || strings.HasPrefix(vl, base+"-") || strings.HasPrefix(vl, base+"_")) {
			baseHit = v
		}
	}
	if baseHit != nil {
		return *baseHit
	}
	if len(voices) > 0 {
		return voices[0]
	}
	return ttsVoiceInfo{}
}

func resolveEspeakVoice(voice, lang string) string {
	voice = strings.TrimSpace(voice)
	if voice == "" {
		return espeakVoiceForLang(lang)
	}
	voices := listEspeakVoices()
	for _, v := range voices {
		if strings.EqualFold(v.ID, voice) {
			return v.ID
		}
	}
	// Legacy UI used VoiceName as id (e.g. Chinese_(Mandarin,_latin_as_English)).
	want := strings.ToLower(voice)
	for _, v := range voices {
		label := strings.ToLower(v.Label)
		if label == want || strings.HasPrefix(label, want+" ") || strings.HasPrefix(label, want+"(") {
			return v.ID
		}
	}
	return voice
}

func espeakVoiceForLang(lang string) string {
	lang = strings.ToLower(strings.ReplaceAll(lang, "_", "-"))
	base := strings.Split(lang, "-")[0]
	switch base {
	case "zh", "cmn":
		return "zh"
	case "ja":
		return "ja"
	case "ko":
		return "ko"
	case "en":
		if strings.Contains(lang, "gb") || strings.Contains(lang, "uk") {
			return "en-gb"
		}
		return "en-us"
	default:
		if base != "" {
			return base
		}
		return "en"
	}
}

func synthesizeWAV(text, lang, voice string, rate float64) (wav []byte, usedVoice string, engine string, err error) {
	return synthesizeWAVWithSid(text, lang, voice, rate, 0)
}

func synthesizeWAVWithSid(text, lang, voice string, rate float64, sid int) (wav []byte, usedVoice string, engine string, err error) {
	text = normalizeTTSText(text)
	if text == "" {
		return nil, "", "", fmt.Errorf("empty text")
	}
	lang = resolveLang(lang, text)
	rate = parseTTSRate(rate)

	eng := preferredAudioEngine()
	if eng == "" {
		return nil, "", "", fmt.Errorf("no TTS engine that can export audio; install espeak-ng or piper (see /tts/engines)")
	}

	tmpDir, err := os.MkdirTemp("", "pkrss-tts-*")
	if err != nil {
		return nil, "", "", err
	}
	defer os.RemoveAll(tmpDir)
	outPath := filepath.Join(tmpDir, "out.wav")

	if sherpaReadyForRequest(voice, lang) {
		eng = "sherpa-kokoro"
	} else if eng == "sherpa-kokoro" {
		if bin, _ := resolvePiperBin(); bin != "" && len(listPiperVoices()) > 0 {
			eng = "piper"
		} else if b := lookPath("espeak-ng", "espeak"); b != "" {
			eng = "espeak-ng"
		} else if runtime.GOOS == "darwin" && lookPath("say") != "" {
			eng = "say"
		} else if runtime.GOOS == "windows" {
			eng = "sapi"
		}
	}

	switch eng {
	case "sherpa-kokoro":
		used, runErr := synthesizeSherpaWAV(text, lang, voice, rate, sid, outPath)
		if runErr != nil {
			return nil, used, "sherpa-kokoro", runErr
		}
		b, readErr := os.ReadFile(outPath)
		return b, used, "sherpa-kokoro", readErr

	case "piper":
		voices := listPiperVoices()
		v := pickVoice(voices, lang, voice)
		if v.Path == "" {
			return nil, "", "piper", fmt.Errorf("no piper model installed; download one from the control panel")
		}
		bin, _ := resolvePiperBin()
		if bin == "" {
			return nil, "", "piper", fmt.Errorf("piper binary not found")
		}
		cmd := exec.Command(bin, "--model", v.Path, "--output_file", outPath)
		cmd.Stdin = strings.NewReader(text)
		if rate != 1 {
			// piper --length_scale: lower = faster; inverse of rate
			cmd.Args = append(cmd.Args, "--length_scale", strconv.FormatFloat(1/rate, 'f', 3, 64))
		}
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			return nil, v.ID, "piper", fmt.Errorf("piper: %v (%s)", runErr, strings.TrimSpace(string(out)))
		}
		b, readErr := os.ReadFile(outPath)
		return b, v.ID, "piper", readErr

	case "espeak-ng":
		bin := lookPath("espeak-ng", "espeak")
		vName := resolveEspeakVoice(voice, lang)
		wpm := int(175 * rate)
		if wpm < 80 {
			wpm = 80
		}
		if wpm > 450 {
			wpm = 450
		}
		cmd := exec.Command(bin, "-v", vName, "-s", strconv.Itoa(wpm), "-w", outPath, text)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			return nil, vName, "espeak-ng", fmt.Errorf("espeak: %v (%s)", runErr, strings.TrimSpace(string(out)))
		}
		b, readErr := os.ReadFile(outPath)
		return b, vName, "espeak-ng", readErr

	case "say":
		vName := voice
		if vName == "" {
			voices := listSayVoices()
			v := pickVoice(voices, lang, "")
			vName = v.ID
		}
		args := []string{}
		if vName != "" {
			args = append(args, "-v", vName)
		}
		if rate > 0 {
			args = append(args, "-r", strconv.Itoa(int(180*rate)))
		}
		// CAF/AIFF; request WAV when supported
		args = append(args, "-o", outPath, "--data-format=LEI16@22050", text)
		cmd := exec.Command("say", args...)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			// fallback without data-format
			args2 := []string{}
			if vName != "" {
				args2 = append(args2, "-v", vName)
			}
			aiff := filepath.Join(tmpDir, "out.aiff")
			args2 = append(args2, "-o", aiff, text)
			if out2, err2 := exec.Command("say", args2...).CombinedOutput(); err2 != nil {
				return nil, vName, "say", fmt.Errorf("say: %v (%s / %s)", err2, strings.TrimSpace(string(out)), strings.TrimSpace(string(out2)))
			}
			// try afconvert to wav
			if err3 := exec.Command("afconvert", "-f", "WAVE", "-d", "LEI16", aiff, outPath).Run(); err3 != nil {
				b, _ := os.ReadFile(aiff)
				return b, vName, "say", nil // aiff bytes; still playable in some browsers poorly
			}
		}
		b, readErr := os.ReadFile(outPath)
		return b, vName, "say", readErr

	case "sapi":
		v := resolveWindowsVoice(lang, voice)
		vName := v.ID
		api := v.Engine
		if api != "sapi" {
			api = "winrt"
		}
		var script string
		if api == "sapi" {
			script = buildSAPIWavScript(text, vName, outPath, rate)
		} else {
			script = buildWinRTWavScript(text, vName, outPath, rate)
		}
		if out, runErr := powershellEncoded(script).CombinedOutput(); runErr != nil {
			// WinRT voice missing / failed → try classic SAPI once.
			if api == "winrt" {
				fb := buildSAPIWavScript(text, "", outPath, rate)
				if _, err2 := powershellEncoded(fb).CombinedOutput(); err2 == nil {
					b, readErr := os.ReadFile(outPath)
					return b, vName, "sapi", readErr
				}
				return nil, vName, "winrt", fmt.Errorf("winrt: %v (%s)", runErr, strings.TrimSpace(string(out)))
			}
			return nil, vName, "sapi", fmt.Errorf("sapi: %v (%s)", runErr, strings.TrimSpace(string(out)))
		}
		b, readErr := os.ReadFile(outPath)
		return b, vName, api, readErr
	}
	return nil, "", eng, fmt.Errorf("unsupported engine %s", eng)
}

func buildSpeakCmd(text, lang, voice string, rate float64) (*exec.Cmd, error) {
	text = normalizeTTSText(text)
	if text == "" {
		return nil, fmt.Errorf("empty text")
	}
	lang = resolveLang(lang, text)
	rate = parseTTSRate(rate)

	switch runtime.GOOS {
	case "darwin":
		args := []string{}
		if voice != "" {
			args = append(args, "-v", voice)
		} else {
			voices := listSayVoices()
			v := pickVoice(voices, lang, "")
			if v.ID != "" {
				args = append(args, "-v", v.ID)
			}
		}
		if rate > 0 {
			args = append(args, "-r", strconv.Itoa(int(180*rate)))
		}
		args = append(args, text)
		return exec.Command("say", args...), nil

	case "windows":
		v := resolveWindowsVoice(lang, voice)
		if v.Engine == "sapi" {
			return powershellEncoded(buildSAPISpeakScript(text, v.ID, rate)), nil
		}
		return powershellEncoded(buildWinRTSpeakScript(text, v.ID, rate)), nil

	default:
		if bin := lookPath("espeak-ng", "espeak"); bin != "" {
			vName := resolveEspeakVoice(voice, lang)
			wpm := int(175 * rate)
			return exec.Command(bin, "-v", vName, "-s", strconv.Itoa(wpm), text), nil
		}
		if _, err := exec.LookPath("spd-say"); err == nil {
			return exec.Command("spd-say", text), nil
		}
		return nil, fmt.Errorf("no local TTS engine; install espeak-ng")
	}
}

func stopSpeakLocked() {
	speakLooping = false
	speakBusy = false
	if speakCmd != nil && speakCmd.Process != nil {
		_ = speakCmd.Process.Kill()
	}
	speakCmd = nil
}

func stopSpeak() {
	speakMu.Lock()
	defer speakMu.Unlock()
	speakGen++
	stopSpeakLocked()
}

func runSpeakOnce(text, lang, voice string, rate float64, gen uint64) error {
	cmd, err := buildSpeakCmd(text, lang, voice, rate)
	if err != nil {
		return err
	}
	speakMu.Lock()
	if gen != speakGen {
		speakMu.Unlock()
		return fmt.Errorf("stopped")
	}
	speakCmd = cmd
	speakMu.Unlock()

	err = cmd.Run()

	speakMu.Lock()
	if speakCmd == cmd {
		speakCmd = nil
	}
	stopped := gen != speakGen
	speakMu.Unlock()
	if stopped {
		return fmt.Errorf("stopped")
	}
	return err
}

func preferredSpeakControls() []string {
	for _, e := range listEngines() {
		if e.Installed && e.CanSpeak {
			return e.SpeakControls
		}
	}
	return nil
}

func parseTTSFromRequest(r *http.Request) (ttsRequest, error) {
	var req ttsRequest
	if r.Method == http.MethodPost && strings.Contains(r.Header.Get("Content-Type"), "json") {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return req, fmt.Errorf("invalid json body")
		}
	} else {
		_ = r.ParseForm()
		req.Text = firstNonEmpty(r.FormValue("text"), r.FormValue("q"))
		req.Lang = r.FormValue("lang")
		req.Voice = firstNonEmpty(r.FormValue("voice"), r.FormValue("v"))
		if s := r.FormValue("sid"); s != "" {
			if n, err := strconv.Atoi(s); err == nil {
				req.Sid = n
			}
		}
		if s := r.FormValue("rate"); s != "" {
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				req.Rate = f
			}
		}
		if s := r.FormValue("speed"); s != "" && req.Rate == 0 {
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				req.Rate = f
			}
		}
		req.Loop = r.FormValue("loop") == "1" || strings.EqualFold(r.FormValue("loop"), "true")
	}
	if req.Text == "" {
		req.Text = req.Q
	}
	return req, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func ttsPreview(text string) string {
	t := strings.TrimSpace(text)
	if len(t) > 60 {
		return t[:60] + "…"
	}
	return t
}

func handleTTSAudio(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	req, err := parseTTSFromRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	logClient(r, "info", "tts", "audio "+r.Method+" lang="+firstNonEmpty(req.Lang, "auto")+" · "+ttsPreview(req.Text))
	wav, usedVoice, engine, err := synthesizeWAVWithSid(req.Text, req.Lang, req.Voice, req.Rate, req.Sid)
	if err != nil {
		logClient(r, "error", "tts", "audio failed: "+err.Error())
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":   "tts_unavailable",
			"message": err.Error(),
		})
		return
	}
	logClient(r, "info", "tts", "audio OK · "+engine+" · "+usedVoice+" · "+strconv.Itoa(len(wav))+" bytes")
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("X-TTS-Engine", engine)
	w.Header().Set("X-TTS-Voice", usedVoice)
	w.Header().Set("X-TTS-Lang", resolveLang(req.Lang, req.Text))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(wav)
}

func handleSpeak(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	req, err := parseTTSFromRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	speakMu.Lock()
	speakGen++
	gen := speakGen
	stopSpeakLocked()
	speakLooping = req.Loop
	speakBusy = true
	speakMu.Unlock()

	msg := "speak queued"
	if req.Loop {
		msg = "speak loop queued"
	}
	ip := clientLogIP(r)
	logClient(r, "info", "tts", msg+" · "+ttsPreview(req.Text))
	go func() {
		defer func() {
			speakMu.Lock()
			if gen == speakGen {
				speakBusy = false
			}
			speakMu.Unlock()
		}()
		for {
			if err := runSpeakOnce(req.Text, req.Lang, req.Voice, req.Rate, gen); err != nil {
				if err.Error() != "stopped" {
					appLogs.EmitIP("error", "tts", ip, "speak failed: "+err.Error())
					log.Printf("TTS speak error: %v", err)
				}
				return
			}
			speakMu.Lock()
			cont := speakLooping && gen == speakGen
			speakMu.Unlock()
			if !cont {
				return
			}
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "queued", "loop": req.Loop})
}

func handleSpeakStatus(w http.ResponseWriter, r *http.Request) {
	speakMu.Lock()
	playing := speakBusy
	speakMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"playing": playing})
}

func handleSpeakStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	stopSpeak()
	logClient(r, "info", "tts", "speak stopped")
	writeJSON(w, http.StatusOK, map[string]any{"status": "stopped"})
}

func handleTTSVoices(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"voices": listAllVoices(),
		"engine": preferredAudioEngine(),
	})
}

func handleTTSEngines(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"os":               runtime.GOOS,
		"engines":          listEngines(),
		"audioEngine":      preferredAudioEngine(),
		"speakControls":    preferredSpeakControls(),
		"piperModelsDir":   piperModelsDir(),
		"sherpaModelsDir":  sherpaModelsDir(),
		"kokoroModelsDir":  sherpaModelsDir(),
		"piperRuntimeDir":  piperRuntimeDir(),
		"sherpaRuntimeDir": sherpaVenvDir(),
		"models":           curatedPiperModels,
		"sherpaModels":     sherpaCatalogForUI(),
		"kokoroModels":     curatedKokoroModels,
		"installedPiper":   listPiperVoices(),
		"installedSherpa":  listInstalledSherpaIDs(),
		"installedKokoro":  listInstalledKokoroIDs(),
		"newsUrl":          newsEndpointURL("/tts", "text={text}&lang={lang}"),
	})
}

func handleTTSModelDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		http.Error(w, "invalid json: need {id}", http.StatusBadRequest)
		return
	}
	if err := beginTTSInstall(); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	defer endTTSInstall()
	if err := installPiperModels([]string{body.ID}); err != nil {
		appLogs.Emit("error", "tts", "model download failed: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	dest := filepath.Join(piperModelsDir(), body.ID+".onnx")
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"id":     body.ID,
		"path":   dest,
	})
}

func handleTTSInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Action string   `json:"action"` // engine | delete | packages
		Engine string   `json:"engine"` // piper | sherpa-kokoro
		IDs    []string `json:"ids"`
		Remove []string `json:"remove"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	action := strings.TrimSpace(body.Action)
	engine := strings.TrimSpace(body.Engine)
	if action == "" {
		action = "engine"
	}
	if err := beginTTSInstall(); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	defer endTTSInstall()

	var err error
	switch action {
	case "engine":
		switch engine {
		case "piper":
			err = installPiperEngine()
		case "sherpa-kokoro":
			err = installSherpaEngine()
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "engine must be piper or sherpa-kokoro"})
			return
		}
	case "delete":
		switch engine {
		case "piper":
			err = removePiperEngine()
		case "sherpa-kokoro":
			err = removeSherpaEngine()
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "engine must be piper or sherpa-kokoro"})
			return
		}
	case "packages":
		switch engine {
		case "piper":
			if len(body.Remove) > 0 {
				err = removePiperModels(body.Remove)
			}
			if err == nil && len(body.IDs) > 0 {
				err = installPiperModels(body.IDs)
			}
		case "sherpa-kokoro":
			if len(body.Remove) > 0 {
				err = removeSherpaModels(body.Remove)
			}
			if err == nil && len(body.IDs) > 0 {
				err = installSherpaModels(body.IDs)
			}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "engine must be piper or sherpa-kokoro"})
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
		return
	}
	if err != nil {
		appLogs.Emit("error", "tts", action+" "+engine+" failed: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"engines":         listEngines(),
		"installedPiper":  listPiperVoices(),
		"installedSherpa": listInstalledSherpaIDs(),
		"installedKokoro": listInstalledKokoroIDs(),
	})
}

func downloadFile(url, dest string) error {
	_ = os.MkdirAll(filepath.Dir(dest), 0o755)
	tmp := dest + ".partial"
	client := outboundClient(10*time.Minute, nil)
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d for %s", resp.StatusCode, url)
	}
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	return os.Rename(tmp, dest)
}
