package main

import (
	"os"
	"path/filepath"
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
	if s.TTSNumThreads != 2 {
		t.Fatalf("TTSNumThreads default = %d, want 2", s.TTSNumThreads)
	}
	n := normalizeSettings(Settings{})
	if n.TranslateMaxCachedModels != 3 || n.TTSMaxCachedModels != 4 || n.TTSNumThreads != 2 {
		t.Fatalf("normalizeSettings defaults = %+v", n)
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
	}
	for _, id := range []string{"zh_CN-huayan-medium", "en_US-lessac-medium", "ja_JP-hi_fi_captain-medium", "kokoro-multi-lang-v1_0"} {
		if !seen[id] {
			t.Errorf("catalog missing %s", id)
		}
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
