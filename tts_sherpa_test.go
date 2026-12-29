package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultTTSAPIKeyDisabled(t *testing.T) {
	if defaultSettings().TTSAPIKeyEnabled {
		t.Fatal("TTSAPIKeyEnabled default = true, want false")
	}
}

func TestWorkerSettingsDefaultsAndNormalization(t *testing.T) {
	s := defaultSettings()
	if s.TranslateMaxCachedModels != 3 {
		t.Fatalf("TranslateMaxCachedModels default = %d, want 3", s.TranslateMaxCachedModels)
	}
	if s.TTSMaxCachedModels != 4 {
		t.Fatalf("TTSMaxCachedModels default = %d, want 4", s.TTSMaxCachedModels)
	}
	if s.TTSNumThreads != 0 {
		t.Fatalf("TTSNumThreads default = %d, want 0 (auto)", s.TTSNumThreads)
	}
	n := normalizeSettings(Settings{})
	if n.TranslateMaxCachedModels != 3 || n.TTSMaxCachedModels != 4 || n.TTSNumThreads != 0 {
		t.Fatalf("normalizeSettings defaults = %+v", n)
	}
	keep := normalizeSettings(Settings{TTSNumThreads: 2})
	if keep.TTSNumThreads != 2 {
		t.Fatalf("explicit TTSNumThreads = %d, want 2", keep.TTSNumThreads)
	}
	if got := autoTTSThreads(); got < 1 || got > 8 {
		t.Fatalf("autoTTSThreads = %d, want 1..8", got)
	}
	c := normalizeSettings(Settings{TranslateMaxCachedModels: 999, TTSMaxCachedModels: 999, TTSNumThreads: 999})
	if c.TranslateMaxCachedModels != maxWorkerCacheModels || c.TTSMaxCachedModels != maxWorkerCacheModels || c.TTSNumThreads != maxWorkerThreads {
		t.Fatalf("normalizeSettings clamps = %+v", c)
	}
}

func TestSherpaCatalogIncludesOldAndKokoro(t *testing.T) {
	seen := map[string]bool{}
	for _, v := range curatedSherpaVoices {
		seen[v.ID] = true
		if v.Archive == "" && v.PiperHF == "" {
			t.Errorf("%s has neither archive nor PiperHF", v.ID)
		}
	}
	for _, id := range []string{"zh_CN-huayan-medium", "en_US-lessac-medium", "ja_JP-hi_fi_captain-medium", "kokoro-multi-lang-v1_0"} {
		if !seen[id] {
			t.Errorf("catalog missing %s", id)
		}
	}
	spec, ok := sherpaVoiceSpecByID("ja_JP-hi_fi_captain-medium")
	if !ok || spec.PiperHF == "" {
		t.Fatal("Japanese voice should convert from PiperHF")
	}
}

func TestWritePiperTokensSkipsMultiCodepoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tokens.txt")
	if err := writePiperTokens(path, map[string][]int{
		"a":  {14},
		" ":  {3},
		"aɪ": {161},
	}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if !strings.Contains(got, "a 14\n") || !strings.Contains(got, "  3\n") {
		t.Fatalf("tokens = %q", got)
	}
	if strings.Contains(got, "aɪ") {
		t.Fatalf("multi-codepoint token kept: %q", got)
	}
}

func TestAppendONNXMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.onnx")
	if err := os.WriteFile(path, []byte("onnx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := appendONNXMetadata(path, map[string]string{"model_type": "vits", "comment": "piper"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("model_type")) || !bytes.Contains(b, []byte("piper")) {
		t.Fatalf("metadata missing: %q", b)
	}
}

func TestPickSherpaVoicePrefersLanguage(t *testing.T) {
	if sherpaLangMatchScore("zh-CN", "zh-CN") <= sherpaLangMatchScore("en-US", "zh-CN") {
		t.Fatal("exact zh-CN should score above en-US")
	}
	if sherpaLangMatchScore("en-US", "en") != 2 {
		t.Fatalf("base language score = %d, want 2", sherpaLangMatchScore("en-US", "en"))
	}
}

func TestSherpaModelDirReady(t *testing.T) {
	dir := t.TempDir()
	if sherpaModelDirReady(dir) {
		t.Fatal("empty dir should not be ready")
	}
	if err := os.WriteFile(filepath.Join(dir, "model.onnx"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !sherpaModelDirReady(dir) {
		t.Fatal("dir with model.onnx should be ready")
	}
}

func TestSherpaDiscoverFindsInstalledModel(t *testing.T) {
	data := t.TempDir()
	modelDir := filepath.Join(data, sherpaModelsRel, "vits-piper-zh_CN-huayan-medium")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "zh_CN-huayan-medium.onnx"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	origDir, origOnce := ttsDataDir, ttsDataOnce
	ttsDataDir = data
	ttsDataOnce.Do(func() {})
	t.Cleanup(func() { ttsDataDir = origDir; ttsDataOnce = origOnce })

	got := listInstalledSherpaIDs()
	if len(got) != 1 || got[0] != "zh_CN-huayan-medium" {
		t.Fatalf("installed = %#v, want [zh_CN-huayan-medium]", got)
	}
}
