package main

import (
	"bufio"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	sherpaModelsRel = "sherpa"
	sherpaVenvRel   = "sherpa-venv"
)

//go:embed sherpa_worker.py
var sherpaWorkerPy []byte

type sherpaVoiceSpec struct {
	ID      string `json:"id"`
	Lang    string `json:"lang"`
	Label   string `json:"label"`
	Dir     string `json:"dir"`
	Archive string `json:"archive,omitempty"`
	PiperHF string `json:"piperHF,omitempty"` // HuggingFace dir when no sherpa archive
	Kind    string `json:"kind,omitempty"`
	Note    string `json:"note,omitempty"`
}

// Curated VITS voices migrated from php-news srv/sherpatts/voices.json.
var curatedSherpaVoices = []sherpaVoiceSpec{
	{ID: "zh_CN-huayan-medium", Lang: "zh-CN", Label: "中文 · huayan (medium)", Dir: "vits-piper-zh_CN-huayan-medium", Archive: "vits-piper-zh_CN-huayan-medium.tar.bz2", Kind: "piper"},
	{ID: "en_US-lessac-medium", Lang: "en-US", Label: "English US · lessac (medium)", Dir: "vits-piper-en_US-lessac-medium", Archive: "vits-piper-en_US-lessac-medium.tar.bz2", Kind: "piper"},
	{ID: "en_GB-alan-medium", Lang: "en-GB", Label: "English GB · alan (medium)", Dir: "vits-piper-en_GB-alan-medium", Archive: "vits-piper-en_GB-alan-medium.tar.bz2", Kind: "piper"},
	{ID: "ja_JP-hi_fi_captain-medium", Lang: "ja-JP", Label: "日本語 · hi_fi_captain (medium)", Dir: "vits-piper-ja_JP-hi_fi_captain-medium", PiperHF: "https://huggingface.co/rhasspy/piper-voices/resolve/main/ja/ja_JP/hi_fi_captain/medium", Kind: "piper", Note: "~76MB"},
	{ID: "ko_KO-kss-low", Lang: "ko-KR", Label: "한국어 · kss (low)", Dir: "vits-mimic3-ko_KO-kss_low", Archive: "vits-mimic3-ko_KO-kss_low.tar.bz2", Kind: "mimic3"},
	{ID: "de_DE-thorsten-medium", Lang: "de-DE", Label: "Deutsch · thorsten (medium)", Dir: "vits-piper-de_DE-thorsten-medium", Archive: "vits-piper-de_DE-thorsten-medium.tar.bz2", Kind: "piper"},
	{ID: "fr_FR-siwis-medium", Lang: "fr-FR", Label: "Français · siwis (medium)", Dir: "vits-piper-fr_FR-siwis-medium", Archive: "vits-piper-fr_FR-siwis-medium.tar.bz2", Kind: "piper"},
	{ID: "es_ES-sharvard-medium", Lang: "es-ES", Label: "Español · sharvard (medium)", Dir: "vits-piper-es_ES-sharvard-medium", Archive: "vits-piper-es_ES-sharvard-medium.tar.bz2", Kind: "piper"},
	{ID: "it_IT-riccardo-x_low", Lang: "it-IT", Label: "Italiano · riccardo (x_low)", Dir: "vits-piper-it_IT-riccardo-x_low", Archive: "vits-piper-it_IT-riccardo-x_low.tar.bz2", Kind: "piper"},
	{ID: "ru_RU-ruslan-medium", Lang: "ru-RU", Label: "Русский · ruslan (medium)", Dir: "vits-piper-ru_RU-ruslan-medium", Archive: "vits-piper-ru_RU-ruslan-medium.tar.bz2", Kind: "piper"},
	{ID: "pt_BR-jeff-medium", Lang: "pt-BR", Label: "Português BR · jeff (medium)", Dir: "vits-piper-pt_BR-jeff-medium", Archive: "vits-piper-pt_BR-jeff-medium.tar.bz2", Kind: "piper"},
	{ID: "nl_NL-ronnie-medium", Lang: "nl-NL", Label: "Nederlands · ronnie (medium)", Dir: "vits-piper-nl_NL-ronnie-medium", Archive: "vits-piper-nl_NL-ronnie-medium.tar.bz2", Kind: "piper"},
	{ID: "pl_PL-jarvis_wg_glos-medium", Lang: "pl-PL", Label: "Polski · jarvis_wg_glos (medium)", Dir: "vits-piper-pl_PL-jarvis_wg_glos-medium", Archive: "vits-piper-pl_PL-jarvis_wg_glos-medium.tar.bz2", Kind: "piper"},
	{ID: "tr_TR-fettah-medium", Lang: "tr-TR", Label: "Türkçe · fettah (medium)", Dir: "vits-piper-tr_TR-fettah-medium", Archive: "vits-piper-tr_TR-fettah-medium.tar.bz2", Kind: "piper"},
	{ID: "vi_VN-vivos-x_low", Lang: "vi-VN", Label: "Tiếng Việt · vivos (x_low)", Dir: "vits-piper-vi_VN-vivos-x_low", Archive: "vits-piper-vi_VN-vivos-x_low.tar.bz2", Kind: "piper"},
	{ID: "uk_UA-ukrainian_tts-medium", Lang: "uk-UA", Label: "Українська · ukrainian_tts (medium)", Dir: "vits-piper-uk_UA-ukrainian_tts-medium", Archive: "vits-piper-uk_UA-ukrainian_tts-medium.tar.bz2", Kind: "piper"},
	{ID: "id_ID-news_tts-medium", Lang: "id-ID", Label: "Bahasa Indonesia · news_tts (medium)", Dir: "vits-piper-id_ID-news_tts-medium", Archive: "vits-piper-id_ID-news_tts-medium.tar.bz2", Kind: "piper"},
	{ID: "hi_IN-rohan-medium", Lang: "hi-IN", Label: "हिन्दी · rohan (medium)", Dir: "vits-piper-hi_IN-rohan-medium", Archive: "vits-piper-hi_IN-rohan-medium.tar.bz2", Kind: "piper"},
	{ID: "ar_JO-kareem-medium", Lang: "ar-JO", Label: "العربية · kareem (medium)", Dir: "vits-piper-ar_JO-kareem-medium", Archive: "vits-piper-ar_JO-kareem-medium.tar.bz2", Kind: "piper"},
	{ID: "sv_SE-nst-medium", Lang: "sv-SE", Label: "Svenska · nst (medium)", Dir: "vits-piper-sv_SE-nst-medium", Archive: "vits-piper-sv_SE-nst-medium.tar.bz2", Kind: "piper"},
	{ID: "cs_CZ-jirka-medium", Lang: "cs-CZ", Label: "Čeština · jirka (medium)", Dir: "vits-piper-cs_CZ-jirka-medium", Archive: "vits-piper-cs_CZ-jirka-medium.tar.bz2", Kind: "piper"},
	{ID: "th_TH-mms", Lang: "th-TH", Label: "ไทย · MMS", Dir: "vits-mms-tha", Archive: "vits-mms-tha.tar.bz2", Kind: "mms"},
	{ID: "af_ZA-google-nwu-low", Lang: "af-ZA", Label: "Afrikaans · google-nwu (low)", Dir: "vits-mimic3-af_ZA-google-nwu_low", Archive: "vits-mimic3-af_ZA-google-nwu_low.tar.bz2", Kind: "mimic3"},
	{ID: "bn-multi-low", Lang: "bn", Label: "বাংলা · multi (low)", Dir: "vits-mimic3-bn-multi_low", Archive: "vits-mimic3-bn-multi_low.tar.bz2", Kind: "mimic3"},
	{ID: "ca_ES-upc_ona-medium", Lang: "ca-ES", Label: "Català · upc_ona (medium)", Dir: "vits-piper-ca_ES-upc_ona-medium", Archive: "vits-piper-ca_ES-upc_ona-medium.tar.bz2", Kind: "piper"},
	{ID: "cy_GB-bu_tts-medium", Lang: "cy-GB", Label: "Cymraeg · bu_tts (medium)", Dir: "vits-piper-cy_GB-bu_tts-medium", Archive: "vits-piper-cy_GB-bu_tts-medium.tar.bz2", Kind: "piper"},
	{ID: "da_DK-talesyntese-medium", Lang: "da-DK", Label: "Dansk · talesyntese (medium)", Dir: "vits-piper-da_DK-talesyntese-medium", Archive: "vits-piper-da_DK-talesyntese-medium.tar.bz2", Kind: "piper"},
	{ID: "el_GR-rapunzelina-low", Lang: "el-GR", Label: "Ελληνικά · rapunzelina (low)", Dir: "vits-piper-el_GR-rapunzelina-low", Archive: "vits-piper-el_GR-rapunzelina-low.tar.bz2", Kind: "piper"},
	{ID: "eu_ES-antton-medium", Lang: "eu-ES", Label: "Euskara · antton (medium)", Dir: "vits-piper-eu_ES-antton-medium", Archive: "vits-piper-eu_ES-antton-medium.tar.bz2", Kind: "piper"},
	{ID: "fa_IR-amir-medium", Lang: "fa-IR", Label: "فارسی · amir (medium)", Dir: "vits-piper-fa_IR-amir-medium", Archive: "vits-piper-fa_IR-amir-medium.tar.bz2", Kind: "piper"},
	{ID: "fi_FI-harri-medium", Lang: "fi-FI", Label: "Suomi · harri (medium)", Dir: "vits-piper-fi_FI-harri-medium", Archive: "vits-piper-fi_FI-harri-medium.tar.bz2", Kind: "piper"},
	{ID: "gu_IN-cmu-indic-low", Lang: "gu-IN", Label: "ગુજરાતી · cmu-indic (low)", Dir: "vits-mimic3-gu_IN-cmu-indic_low", Archive: "vits-mimic3-gu_IN-cmu-indic_low.tar.bz2", Kind: "mimic3"},
	{ID: "hu_HU-anna-medium", Lang: "hu-HU", Label: "Magyar · anna (medium)", Dir: "vits-piper-hu_HU-anna-medium", Archive: "vits-piper-hu_HU-anna-medium.tar.bz2", Kind: "piper"},
	{ID: "is_IS-bui-medium", Lang: "is-IS", Label: "Íslenska · bui (medium)", Dir: "vits-piper-is_IS-bui-medium", Archive: "vits-piper-is_IS-bui-medium.tar.bz2", Kind: "piper"},
	{ID: "ka_GE-natia-medium", Lang: "ka-GE", Label: "ქართული · natia (medium)", Dir: "vits-piper-ka_GE-natia-medium", Archive: "vits-piper-ka_GE-natia-medium.tar.bz2", Kind: "piper"},
	{ID: "lv_LV-aivars-medium", Lang: "lv-LV", Label: "Latviešu · aivars (medium)", Dir: "vits-piper-lv_LV-aivars-medium", Archive: "vits-piper-lv_LV-aivars-medium.tar.bz2", Kind: "piper"},
	{ID: "ne_NP-chitwan-medium", Lang: "ne-NP", Label: "नेपाली · chitwan (medium)", Dir: "vits-piper-ne_NP-chitwan-medium", Archive: "vits-piper-ne_NP-chitwan-medium.tar.bz2", Kind: "piper"},
	{ID: "no_NO-talesyntese-medium", Lang: "no-NO", Label: "Norsk · talesyntese (medium)", Dir: "vits-piper-no_NO-talesyntese-medium", Archive: "vits-piper-no_NO-talesyntese-medium.tar.bz2", Kind: "piper"},
	{ID: "ro_RO-mihai-medium", Lang: "ro-RO", Label: "Română · mihai (medium)", Dir: "vits-piper-ro_RO-mihai-medium", Archive: "vits-piper-ro_RO-mihai-medium.tar.bz2", Kind: "piper"},
	{ID: "sk_SK-lili-medium", Lang: "sk-SK", Label: "Slovenčina · lili (medium)", Dir: "vits-piper-sk_SK-lili-medium", Archive: "vits-piper-sk_SK-lili-medium.tar.bz2", Kind: "piper"},
	{ID: "sl_SI-artur-medium", Lang: "sl-SI", Label: "Slovenščina · artur (medium)", Dir: "vits-piper-sl_SI-artur-medium", Archive: "vits-piper-sl_SI-artur-medium.tar.bz2", Kind: "piper"},
	{ID: "sq_AL-edon-medium", Lang: "sq-AL", Label: "Shqip · edon (medium)", Dir: "vits-piper-sq_AL-edon-medium", Archive: "vits-piper-sq_AL-edon-medium.tar.bz2", Kind: "piper"},
	{ID: "sr_RS-serbski_institut-medium", Lang: "sr-RS", Label: "Српски · serbski_institut (medium)", Dir: "vits-piper-sr_RS-serbski_institut-medium", Archive: "vits-piper-sr_RS-serbski_institut-medium.tar.bz2", Kind: "piper"},
	{ID: "sw_CD-lanfrica-medium", Lang: "sw-CD", Label: "Kiswahili · lanfrica (medium)", Dir: "vits-piper-sw_CD-lanfrica-medium", Archive: "vits-piper-sw_CD-lanfrica-medium.tar.bz2", Kind: "piper"},
	{ID: "ur_PK-fasih-medium", Lang: "ur-PK", Label: "اردو · fasih (medium)", Dir: "vits-piper-ur_PK-fasih-medium", Archive: "vits-piper-ur_PK-fasih-medium.tar.bz2", Kind: "piper"},
	{ID: "kokoro-multi-lang-v1_0", Lang: "zh-CN", Label: "Kokoro multi-lang (zh+en)", Dir: "kokoro-multi-lang-v1_0", Archive: "kokoro-multi-lang-v1_0.tar.bz2", Kind: "kokoro", Note: "Kokoro multi-language voice"},
	{ID: "kokoro-int8-multi-lang-v1_1", Lang: "zh-CN", Label: "Kokoro int8 multi-lang (zh+en)", Dir: "kokoro-int8-multi-lang-v1_1", Archive: "kokoro-int8-multi-lang-v1_1.tar.bz2", Kind: "kokoro", Note: "Kokoro int8 multi-language voice"},
	{ID: "kokoro-en-v0_19", Lang: "en-US", Label: "Kokoro English only", Dir: "kokoro-en-v0_19", Archive: "kokoro-en-v0_19.tar.bz2", Kind: "kokoro", Note: "Kokoro English voice"},
}

var (
	sherpaWorkerMu sync.Mutex
	sherpaWorker   *sherpaWorkerProcess
)

type sherpaWorkerProcess struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner
	python string
}

func sherpaModelsDir() string  { return filepath.Join(dataDir(), sherpaModelsRel) }
func sherpaVenvDir() string    { return filepath.Join(dataDir(), sherpaVenvRel) }
func sherpaWorkerPath() string { return filepath.Join(dataDir(), "sherpa_worker.py") }

func sherpaPythonPath() string {
	for _, cand := range []string{
		filepath.Join(sherpaVenvDir(), "bin", "python"),
		filepath.Join(sherpaVenvDir(), "Scripts", "python.exe"),
	} {
		if fileExists(cand) {
			return cand
		}
	}
	return ""
}

func sherpaDiscoverModels() []sherpaVoiceSpec {
	dst := sherpaModelsDir()
	_ = os.MkdirAll(dst, 0o755)
	seen := map[string]bool{}
	var out []sherpaVoiceSpec
	for _, spec := range curatedSherpaVoices {
		dir := filepath.Join(dst, spec.Dir)
		if !sherpaModelDirReady(dir) {
			dir = filepath.Join(kokoroModelsDir(), spec.Dir)
			if !sherpaModelDirReady(dir) {
				continue
			}
		}
		out = append(out, spec)
		seen[spec.Dir] = true
	}
	// Also scan any manually extracted model folder (e.g. converted Japanese voice).
	if entries, err := os.ReadDir(dst); err == nil {
		for _, e := range entries {
			if !e.IsDir() || seen[e.Name()] || !sherpaModelDirReady(filepath.Join(dst, e.Name())) {
				continue
			}
			id := e.Name()
			out = append(out, sherpaVoiceSpec{ID: id, Lang: sherpaLangFromID(id), Label: id, Dir: id, Kind: "vits"})
		}
	}
	// Legacy Kokoro directory compatibility.
	legacy := kokoroModelsDir()
	if entries, err := os.ReadDir(legacy); err == nil {
		for _, e := range entries {
			if !e.IsDir() || seen[e.Name()] || !sherpaModelDirReady(filepath.Join(legacy, e.Name())) {
				continue
			}
			id := e.Name()
			spec := sherpaVoiceSpec{ID: id, Lang: sherpaLangFromID(id), Label: id, Dir: id, Kind: "kokoro"}
			for _, cur := range curatedSherpaVoices {
				if strings.EqualFold(cur.ID, id) || strings.EqualFold(cur.Dir, id) {
					spec = cur
					break
				}
			}
			out = append(out, spec)
		}
	}
	return out
}

func sherpaModelDirReady(dir string) bool {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return false
	}
	if fileExists(filepath.Join(dir, "model.onnx")) || fileExists(filepath.Join(dir, "model.int8.onnx")) {
		return true
	}
	return findONNX(dir) != ""
}

func sherpaLangFromID(id string) string {
	parts := strings.SplitN(id, "-", 2)
	if len(parts) == 0 {
		return "en-US"
	}
	return strings.ReplaceAll(parts[0], "_", "-")
}

func listInstalledSherpaIDs() []string {
	out := []string{}
	for _, v := range sherpaDiscoverModels() {
		out = append(out, v.ID)
	}
	return out
}

func sherpaVoiceSpecByID(id string) (sherpaVoiceSpec, bool) {
	id = strings.TrimSpace(id)
	for _, spec := range curatedSherpaVoices {
		if strings.EqualFold(spec.ID, id) || strings.EqualFold(spec.Dir, id) {
			return spec, true
		}
	}
	for _, spec := range sherpaDiscoverModels() {
		if strings.EqualFold(spec.ID, id) || strings.EqualFold(spec.Dir, id) {
			return spec, true
		}
	}
	return sherpaVoiceSpec{}, false
}

func sherpaModelPath(spec sherpaVoiceSpec) string {
	dir := filepath.Join(sherpaModelsDir(), spec.Dir)
	if sherpaModelDirReady(dir) {
		return dir
	}
	legacy := filepath.Join(kokoroModelsDir(), spec.Dir)
	if sherpaModelDirReady(legacy) {
		return legacy
	}
	return dir
}

func listSherpaVoices() []ttsVoiceInfo {
	var out []ttsVoiceInfo
	for _, spec := range sherpaDiscoverModels() {
		kind := spec.Kind
		if kind == "" {
			kind = "vits"
		}
		out = append(out, ttsVoiceInfo{ID: spec.ID, Lang: spec.Lang, Label: spec.Label, Engine: "sherpa-kokoro", Path: sherpaModelPath(spec)})
	}
	return out
}

func pickSherpaVoice(lang, want string) (sherpaVoiceSpec, bool) {
	voices := sherpaDiscoverModels()
	if len(voices) == 0 {
		return sherpaVoiceSpec{}, false
	}
	for _, v := range voices {
		if strings.EqualFold(v.ID, want) || strings.EqualFold(v.Dir, want) {
			return v, true
		}
	}
	lang = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-"))
	base := strings.Split(lang, "-")[0]
	best := -1
	bestScore := -1
	for i, v := range voices {
		vl := strings.ToLower(strings.ReplaceAll(v.Lang, "_", "-"))
		score := -1
		if vl == lang {
			score = 100
		} else if strings.HasPrefix(vl, lang+"-") {
			score = 90
		} else if strings.Split(vl, "-")[0] == base {
			score = 80
		}
		// Kokoro multi-language voices also cover English and Chinese.
		if v.Kind == "kokoro" && strings.HasPrefix(v.ID, "kokoro-") && v.ID != "kokoro-en-v0_19" {
			if base == "en" || base == "zh" {
				if score < 70 {
					score = 70
				}
			}
		}
		if strings.HasPrefix(v.ID, "kokoro-en") && base == "en" && score < 60 {
			score = 60
		}
		if score > bestScore {
			bestScore = score
			best = i
		}
	}
	if bestScore >= 0 {
		return voices[best], true
	}
	return voices[0], true
}

func sherpaInstallHints() []string {
	venv := sherpaVenvDir()
	if runtime.GOOS == "windows" {
		return []string{
			"python -m venv " + venv,
			filepath.Join(venv, "Scripts", "pip.exe") + " install -U sherpa-onnx piper_phonemize pyopenjtalk-plus -f https://k2-fsa.github.io/icefall/piper_phonemize.html",
			"# Or use the control panel Install Sherpa-onnx button",
		}
	}
	return []string{
		"python3 -m venv " + venv,
		filepath.Join(venv, "bin", "pip") + " install -U sherpa-onnx numpy piper_phonemize pyopenjtalk-plus -f https://k2-fsa.github.io/icefall/piper_phonemize.html",
		"# Or use the control panel Install Sherpa-onnx button",
	}
}

func installSherpaEngine() error {
	if sherpaExternalPython() != "" && sherpaPythonPath() == "" {
		appLogs.Emit("info", "tts", "System Python with Sherpa detected; managed venv still available")
	}
	sysPy := systemPython()
	if sysPy == "" {
		return fmt.Errorf("python not found on PATH")
	}
	venv := sherpaVenvDir()
	if err := os.MkdirAll(filepath.Dir(venv), 0o755); err != nil {
		return err
	}
	if sherpaPythonPath() == "" {
		appLogs.Emit("info", "tts", "Creating Sherpa venv at "+venv)
		if err := runLoggedCmd(exec.Command(sysPy, "-m", "venv", venv), "tts"); err != nil {
			return fmt.Errorf("venv: %w", err)
		}
	}
	py := sherpaPythonPath()
	if err := writeSherpaWorkerFile(); err != nil {
		return err
	}
	// Keep a simple executable check; pip installs wheels for this Python.
	appLogs.Emit("info", "tts", "Installing Sherpa Python packages (may take several minutes)…")
	cmd := exec.Command(py, "-m", "pip", "install", "-U", "sherpa-onnx", "numpy", "piper_phonemize", "pyopenjtalk-plus", "-f", "https://k2-fsa.github.io/icefall/piper_phonemize.html")
	cmd.Env = append(os.Environ(), "PIP_DISABLE_PIP_VERSION_CHECK=1", "PYTHONUNBUFFERED=1")
	cmd.Env = append(cmd.Env, appSettings.get().proxyEnvVars()...)
	if err := runLoggedCmd(cmd, "tts"); err != nil {
		return fmt.Errorf("pip: %w", err)
	}
	appLogs.Emit("info", "tts", "Sherpa Python engine installed at "+venv)
	invalidateSherpaPythonCache()
	return nil
}

func removeSherpaEngine() error {
	venv := sherpaVenvDir()
	if !pathUnderDataDir(venv) {
		return fmt.Errorf("Sherpa venv is outside helper data dir; refuse uninstall")
	}
	if st, err := os.Stat(venv); err != nil || !st.IsDir() {
		return fmt.Errorf("no managed Sherpa install to delete")
	}
	appLogs.Emit("info", "tts", "Removing managed Sherpa venv at "+venv)
	_ = os.RemoveAll(venv)
	// Compatibility cleanup for the old CLI runtime directory.
	_ = os.RemoveAll(filepath.Join(dataDir(), "sherpa-runtime"))
	appLogs.Emit("info", "tts", "Managed Sherpa install removed")
	invalidateSherpaPythonCache()
	return nil
}

func listInstalledKokoroIDs() []string {
	ids := listInstalledSherpaIDs()
	out := []string{}
	for _, id := range ids {
		if strings.HasPrefix(id, "kokoro-") {
			out = append(out, id)
		}
	}
	return out
}

func installSherpaModels(ids []string) error {
	dst := sherpaModelsDir()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	installed := map[string]bool{}
	for _, spec := range sherpaDiscoverModels() {
		installed[spec.ID] = true
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		spec, ok := sherpaVoiceSpecByID(id)
		if !ok {
			return fmt.Errorf("unknown Sherpa model %s", id)
		}
		if strings.HasPrefix(strings.ToLower(spec.Lang), "ja") {
			if err := ensureSherpaJapaneseDeps(); err != nil {
				return err
			}
		}
		if installed[id] {
			continue
		}
		if strings.TrimSpace(spec.Archive) == "" {
			if err := installSherpaPiperVoice(spec, dst); err != nil {
				return err
			}
			continue
		}
		name := spec.Archive
		tmp := filepath.Join(dataDir(), "tmp-"+name)
		appLogs.Emit("info", "tts", "Downloading Sherpa model "+spec.ID)
		if err := downloadFile("https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/"+name, tmp); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		appLogs.Emit("info", "tts", "Extracting Sherpa model "+spec.ID)
		if err := extractArchive(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		_ = os.Remove(tmp)
		if !sherpaModelDirReady(filepath.Join(dst, spec.Dir)) {
			return fmt.Errorf("Sherpa model folder missing after extract: %s", spec.ID)
		}
		appLogs.Emit("info", "tts", "Sherpa model ready: "+spec.ID)
	}
	return nil
}

func installSherpaPiperVoice(spec sherpaVoiceSpec, dst string) error {
	base := strings.TrimRight(strings.TrimSpace(spec.PiperHF), "/")
	if base == "" {
		return fmt.Errorf("Sherpa model %s has no download archive", spec.ID)
	}
	dir := filepath.Join(dst, spec.Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	onnxName := spec.ID + ".onnx"
	onnxPath := filepath.Join(dir, onnxName)
	jsonPath := onnxPath + ".json"
	appLogs.Emit("info", "tts", "Downloading Piper voice "+spec.ID)
	if err := downloadFile(base+"/"+onnxName, onnxPath); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	if err := downloadFile(base+"/"+onnxName+".json", jsonPath); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	appLogs.Emit("info", "tts", "Converting Piper voice "+spec.ID+" for Sherpa")
	if err := convertPiperVoiceForSherpa(onnxPath, jsonPath, filepath.Join(dir, "tokens.txt")); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	if !sherpaModelDirReady(dir) {
		return fmt.Errorf("Sherpa model folder missing after convert: %s", spec.ID)
	}
	appLogs.Emit("info", "tts", "Sherpa model ready: "+spec.ID)
	return nil
}

func convertPiperVoiceForSherpa(onnxPath, jsonPath, tokensPath string) error {
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		return err
	}
	var cfg struct {
		PhonemeIDMap map[string][]int `json:"phoneme_id_map"`
		PhonemeType  string           `json:"phoneme_type"`
		NumSpeakers  int              `json:"num_speakers"`
		Language     struct {
			NameEnglish string `json:"name_english"`
		} `json:"language"`
		Espeak struct {
			Voice string `json:"voice"`
		} `json:"espeak"`
		Audio struct {
			SampleRate int `json:"sample_rate"`
		} `json:"audio"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	if err := writePiperTokens(tokensPath, cfg.PhonemeIDMap); err != nil {
		return err
	}
	hasEspeak := "1"
	if strings.EqualFold(cfg.PhonemeType, "japanese") {
		hasEspeak = "0"
	}
	nSpeakers := cfg.NumSpeakers
	if nSpeakers <= 0 {
		nSpeakers = 1
	}
	sampleRate := cfg.Audio.SampleRate
	if sampleRate <= 0 {
		sampleRate = 22050
	}
	return appendONNXMetadata(onnxPath, map[string]string{
		"model_type":  "vits",
		"comment":     "piper",
		"language":    cfg.Language.NameEnglish,
		"voice":       cfg.Espeak.Voice,
		"has_espeak":  hasEspeak,
		"n_speakers":  fmt.Sprintf("%d", nSpeakers),
		"sample_rate": fmt.Sprintf("%d", sampleRate),
	})
}

func writePiperTokens(path string, idMap map[string][]int) error {
	keys := make([]string, 0, len(idMap))
	for k := range idMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, tok := range keys {
		if tok == "" || utf8.RuneCountInString(tok) != 1 {
			continue
		}
		ids := idMap[tok]
		if len(ids) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s %d\n", tok, ids[0])
	}
	if b.Len() == 0 {
		return fmt.Errorf("empty Piper tokens")
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func appendONNXMetadata(path string, meta map[string]string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		entry := appendProtoString(nil, 1, k)
		entry = appendProtoString(entry, 2, meta[k])
		var hdr [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(hdr[:], uint64(14<<3|2))
		if _, err := f.Write(hdr[:n]); err != nil {
			return err
		}
		n = binary.PutUvarint(hdr[:], uint64(len(entry)))
		if _, err := f.Write(hdr[:n]); err != nil {
			return err
		}
		if _, err := f.Write(entry); err != nil {
			return err
		}
	}
	return nil
}

func appendProtoString(buf []byte, field int, s string) []byte {
	var hdr [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(hdr[:], uint64(field<<3|2))
	buf = append(buf, hdr[:n]...)
	n = binary.PutUvarint(hdr[:], uint64(len(s)))
	buf = append(buf, hdr[:n]...)
	return append(buf, s...)
}

func ensureSherpaJapaneseDeps() error {
	py := sherpaPythonPath()
	if py == "" {
		py = sherpaResolvePython()
	}
	if py == "" {
		py = systemPython()
	}
	if py == "" {
		return fmt.Errorf("python not found on PATH")
	}
	if exec.Command(py, "-c", "import pyopenjtalk").Run() == nil {
		return nil
	}
	appLogs.Emit("info", "tts", "Installing Japanese phonemizer (pyopenjtalk-plus)…")
	cmd := exec.Command(py, "-m", "pip", "install", "-U", "pyopenjtalk-plus")
	cmd.Env = append(os.Environ(), "PIP_DISABLE_PIP_VERSION_CHECK=1", "PYTHONUNBUFFERED=1")
	cmd.Env = append(cmd.Env, appSettings.get().proxyEnvVars()...)
	return runLoggedCmd(cmd, "tts")
}

func removeSherpaModels(ids []string) error {
	dst := sherpaModelsDir()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		spec, ok := sherpaVoiceSpecByID(id)
		if !ok {
			continue
		}
		for _, dir := range []string{filepath.Join(dst, spec.Dir), filepath.Join(kokoroModelsDir(), spec.Dir)} {
			if !pathUnderDataDir(dir) {
				continue
			}
			_ = os.RemoveAll(dir)
		}
		appLogs.Emit("info", "tts", "Removed Sherpa model "+spec.ID)
	}
	return nil
}

func writeSherpaWorkerFile() error {
	path := sherpaWorkerPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, sherpaWorkerPy, 0o644)
}

var (
	sherpaPyCacheMu sync.Mutex
	sherpaPyCache   = map[string]bool{}
)

func pythonHasSherpa(py string) bool {
	if py == "" {
		return false
	}
	sherpaPyCacheMu.Lock()
	if v, ok := sherpaPyCache[py]; ok {
		sherpaPyCacheMu.Unlock()
		return v
	}
	sherpaPyCacheMu.Unlock()
	ok := exec.Command(py, "-c", "import sherpa_onnx, numpy").Run() == nil
	sherpaPyCacheMu.Lock()
	sherpaPyCache[py] = ok
	sherpaPyCacheMu.Unlock()
	return ok
}

func invalidateSherpaPythonCache() {
	sherpaPyCacheMu.Lock()
	sherpaPyCache = map[string]bool{}
	sherpaPyCacheMu.Unlock()
}

func sherpaExternalPython() string {
	managed := sherpaPythonPath()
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
	if pythonHasSherpa(sysPy) {
		return sysPy
	}
	return ""
}

func sherpaResolvePython() string {
	if py := sherpaPythonPath(); py != "" && pythonHasSherpa(py) {
		return py
	}
	if py := sherpaExternalPython(); py != "" {
		return py
	}
	return ""
}

func sherpaMaxCachedModels() int {
	return clampWorkerValue(appSettings.get().TTSMaxCachedModels, defaultTTSMaxCachedModels, maxWorkerCacheModels)
}

func autoTTSThreads() int {
	n := runtime.NumCPU()
	if n < 1 {
		n = 1
	}
	t := n / 2
	if t < 1 {
		t = 1
	}
	if n >= 2 && t < 2 {
		t = 2
	}
	if t > 8 {
		t = 8
	}
	return t
}

func sherpaNumThreads() int {
	n := clampTTSThreads(appSettings.get().TTSNumThreads)
	if n <= 0 {
		return autoTTSThreads()
	}
	return n
}

func (w *sherpaWorkerProcess) closeLocked() {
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

func (w *sherpaWorkerProcess) ensureLocked() error {
	if w.cmd != nil && w.stdin != nil && w.stdout != nil {
		return nil
	}
	w.closeLocked()
	py := sherpaResolvePython()
	if py == "" {
		return fmt.Errorf("Sherpa Python engine not installed")
	}
	if err := writeSherpaWorkerFile(); err != nil {
		return err
	}
	cmd := exec.Command(py, "-u", sherpaWorkerPath())
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	if os.Getenv("SHERPATTS_MAX_CACHED") == "" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("SHERPATTS_MAX_CACHED=%d", sherpaMaxCachedModels()))
	}
	if os.Getenv("SHERPATTS_NUM_THREADS") == "" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("SHERPATTS_NUM_THREADS=%d", sherpaNumThreads()))
	}
	cmd.Env = append(cmd.Env, appSettings.get().proxyEnvVars()...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	w.cmd = cmd
	w.stdin = stdin
	w.stdout = sc
	w.python = py
	return nil
}

func (w *sherpaWorkerProcess) call(req map[string]any) (map[string]any, error) {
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
			msg = "sherpa worker error"
		}
		return out, fmt.Errorf("%s", msg)
	}
	return out, nil
}

// sherpaCatalogForUI returns the curated Sherpa catalog for the control panel.
func sherpaCatalogForUI() []map[string]any {
	out := make([]map[string]any, 0, len(curatedSherpaVoices))
	for _, spec := range curatedSherpaVoices {
		item := map[string]any{
			"id":    spec.ID,
			"lang":  spec.Lang,
			"label": spec.Label,
			"kind":  spec.Kind,
		}
		if spec.Note != "" {
			item["sizeHint"] = spec.Note
		} else if spec.Kind == "kokoro" {
			item["sizeHint"] = "Kokoro"
		} else if strings.HasPrefix(spec.ID, "zh_") {
			item["sizeHint"] = "~65MB"
		} else {
			item["sizeHint"] = "~65MB"
		}
		out = append(out, item)
	}
	return out
}

func synthesizeSherpaWAV(text, lang, voice string, rate float64, sid int, outPath string) (usedVoice string, err error) {
	spec, ok := pickSherpaVoice(lang, voice)
	if !ok {
		return "", fmt.Errorf("no Sherpa voice model installed")
	}
	kind := spec.Kind
	if kind == "" {
		kind = "vits"
	}
	lang = strings.ReplaceAll(lang, "_", "-")
	if lang == "" {
		lang = spec.Lang
	}
	req := map[string]any{
		"op":       "tts",
		"text":     text,
		"modelDir": sherpaModelPath(spec),
		"kind":     kind,
		"lang":     lang,
		"speed":    rate,
		"sid":      sid,
		"output":   outPath,
	}
	sherpaWorkerMu.Lock()
	defer sherpaWorkerMu.Unlock()
	if sherpaWorker == nil {
		sherpaWorker = &sherpaWorkerProcess{}
	}
	_, err = sherpaWorker.call(req)
	if err != nil {
		return spec.ID, err
	}
	return spec.ID, nil
}

func warmupSherpaTTS() {
	if !appSettings.get().TTSEnabled {
		return
	}
	if sherpaResolvePython() == "" || len(sherpaDiscoverModels()) == 0 {
		return
	}
	dir, err := os.MkdirTemp("", "pkrss-tts-warm-*")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "w.wav")
	for _, lang := range []string{"en-US", "zh-CN"} {
		if !sherpaReadyForRequest("", lang) {
			continue
		}
		_, _ = synthesizeSherpaWAV("OK", lang, "", 1, 0, out)
	}
}

// sherpaLangMatchScore prefers an exact regional match, then language base.
func sherpaLangMatchScore(voiceLang, want string) int {
	vl := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(voiceLang), "_", "-"))
	wl := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(want), "_", "-"))
	if vl == "" || wl == "" {
		return 0
	}
	if vl == wl {
		return 3
	}
	vb, wb := strings.Split(vl, "-")[0], strings.Split(wl, "-")[0]
	if vb == wb {
		return 2
	}
	return 0
}

// sherpaReadyForRequest reports whether Sherpa has an installed voice suitable
// for this request. An explicit voice id selects its engine directly.
func sherpaReadyForRequest(voice, lang string) bool {
	if sherpaResolvePython() == "" {
		return false
	}
	voices := sherpaDiscoverModels()
	if len(voices) == 0 {
		return false
	}
	if strings.TrimSpace(voice) != "" {
		for _, v := range voices {
			if strings.EqualFold(v.ID, voice) || strings.EqualFold(v.Dir, voice) {
				return true
			}
		}
	}
	base := strings.ToLower(strings.Split(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-"), "-")[0])
	for _, v := range voices {
		if sherpaLangMatchScore(v.Lang, lang) > 0 {
			return true
		}
		if v.Kind == "kokoro" && (base == "en" || base == "zh") {
			return true
		}
	}
	return false
}
