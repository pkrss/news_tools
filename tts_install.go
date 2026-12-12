package main

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	piperRuntimeRel  = "piper-runtime"
	sherpaRuntimeRel = "sherpa-runtime"
	piperReleaseTag  = "2023.11.14-2"
	sherpaReleaseTag = "v2.0.4"
)

type kokoroModelSpec struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	URL      string `json:"url"`
	SizeHint string `json:"sizeHint"`
}

var curatedKokoroModels = []kokoroModelSpec{
	{
		ID: "kokoro-multi-lang-v1_0", Label: "Kokoro multi-lang (zh+en)",
		URL:      "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/kokoro-multi-lang-v1_0.tar.bz2",
		SizeHint: "~340MB",
	},
	{
		ID: "kokoro-int8-multi-lang-v1_1", Label: "Kokoro int8 multi-lang (zh+en)",
		URL:      "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/kokoro-int8-multi-lang-v1_1.tar.bz2",
		SizeHint: "~170MB",
	},
	{
		ID: "kokoro-en-v0_19", Label: "Kokoro English only",
		URL:      "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/kokoro-en-v0_19.tar.bz2",
		SizeHint: "~75MB",
	},
}

var (
	ttsInstallMu   sync.Mutex
	ttsInstallBusy bool
)

func helperBinDir() string {
	return filepath.Join(dataDir(), "bin")
}

func piperRuntimeDir() string {
	return filepath.Join(dataDir(), piperRuntimeRel)
}

func sherpaRuntimeDir() string {
	return filepath.Join(dataDir(), sherpaRuntimeRel)
}

func pathUnderDataDir(p string) bool {
	p = filepath.Clean(p)
	root := filepath.Clean(dataDir())
	if p == root {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(p, root+sep)
}

func managedPiperBin() string {
	// Prefer extracted runtime (includes espeak-ng-data next to binary).
	cands := []string{
		filepath.Join(piperRuntimeDir(), "piper", piperBinName),
		filepath.Join(piperRuntimeDir(), piperBinName),
	}
	if runtime.GOOS == "windows" {
		cands = []string{
			filepath.Join(piperRuntimeDir(), "piper", piperBinName+".exe"),
			filepath.Join(piperRuntimeDir(), piperBinName+".exe"),
			filepath.Join(piperRuntimeDir(), piperBinName),
		}
	}
	for _, c := range cands {
		if fileExists(c) {
			return c
		}
	}
	legacy := filepath.Join(helperBinDir(), piperBinName)
	if runtime.GOOS == "windows" {
		if fileExists(legacy + ".exe") {
			return legacy + ".exe"
		}
	}
	if fileExists(legacy) {
		return legacy
	}
	return ""
}

func managedSherpaBin() string {
	cands := []string{
		filepath.Join(sherpaRuntimeDir(), "bin", sherpaTTSBin),
		filepath.Join(sherpaRuntimeDir(), sherpaTTSBin),
		filepath.Join(helperBinDir(), sherpaTTSBin),
	}
	if runtime.GOOS == "windows" {
		cands = append([]string{
			filepath.Join(sherpaRuntimeDir(), "bin", sherpaTTSBin+".exe"),
			filepath.Join(sherpaRuntimeDir(), sherpaTTSBin+".exe"),
			filepath.Join(helperBinDir(), sherpaTTSBin+".exe"),
		}, cands...)
	}
	for _, c := range cands {
		if fileExists(c) {
			return c
		}
	}
	return ""
}

func resolvePiperBin() (path string, managed bool) {
	if m := managedPiperBin(); m != "" {
		return m, true
	}
	if p := lookPath(piperBinName); p != "" {
		return p, pathUnderDataDir(p)
	}
	return "", false
}

func resolveSherpaBin() (path string, managed bool) {
	if m := managedSherpaBin(); m != "" {
		return m, true
	}
	if p := lookPath(sherpaTTSBin); p != "" {
		return p, pathUnderDataDir(p)
	}
	return "", false
}

func piperArchiveURL() (url, filename string, err error) {
	base := "https://github.com/rhasspy/piper/releases/download/" + piperReleaseTag + "/"
	switch runtime.GOOS {
	case "linux":
		switch runtime.GOARCH {
		case "amd64":
			filename = "piper_linux_x86_64.tar.gz"
		case "arm64":
			filename = "piper_linux_aarch64.tar.gz"
		case "arm":
			filename = "piper_linux_armv7l.tar.gz"
		default:
			return "", "", fmt.Errorf("unsupported linux arch %s for Piper", runtime.GOARCH)
		}
	case "darwin":
		switch runtime.GOARCH {
		case "arm64":
			filename = "piper_macos_aarch64.tar.gz"
		case "amd64":
			filename = "piper_macos_x64.tar.gz"
		default:
			return "", "", fmt.Errorf("unsupported darwin arch %s for Piper", runtime.GOARCH)
		}
	case "windows":
		if runtime.GOARCH != "amd64" {
			return "", "", fmt.Errorf("unsupported windows arch %s for Piper", runtime.GOARCH)
		}
		filename = "piper_windows_amd64.zip"
	default:
		return "", "", fmt.Errorf("unsupported OS %s for Piper", runtime.GOOS)
	}
	return base + filename, filename, nil
}

func sherpaArchiveURL() (url, filename string, err error) {
	base := "https://github.com/k2-fsa/sherpa-onnx/releases/download/" + sherpaReleaseTag + "/"
	ver := sherpaReleaseTag // assets use tag with leading "v"
	switch runtime.GOOS {
	case "linux":
		switch runtime.GOARCH {
		case "amd64":
			filename = fmt.Sprintf("sherpa-onnx-%s-linux-x64-shared.tar.bz2", ver)
		case "arm64":
			filename = fmt.Sprintf("sherpa-onnx-%s-linux-aarch64-shared-cpu.tar.bz2", ver)
		default:
			return "", "", fmt.Errorf("unsupported linux arch %s for Sherpa", runtime.GOARCH)
		}
	case "darwin":
		switch runtime.GOARCH {
		case "arm64":
			filename = fmt.Sprintf("sherpa-onnx-%s-osx-arm64-shared.tar.bz2", ver)
		case "amd64":
			filename = fmt.Sprintf("sherpa-onnx-%s-osx-x64-shared.tar.bz2", ver)
		default:
			return "", "", fmt.Errorf("unsupported darwin arch %s for Sherpa", runtime.GOARCH)
		}
	case "windows":
		switch runtime.GOARCH {
		case "amd64":
			filename = fmt.Sprintf("sherpa-onnx-%s-win-x64-shared-MD-Release.tar.bz2", ver)
		case "arm64":
			filename = fmt.Sprintf("sherpa-onnx-%s-win-arm64-shared-MD-Release.tar.bz2", ver)
		default:
			return "", "", fmt.Errorf("unsupported windows arch %s for Sherpa", runtime.GOARCH)
		}
	default:
		return "", "", fmt.Errorf("unsupported OS %s for Sherpa", runtime.GOOS)
	}
	return base + filename, filename, nil
}

func beginTTSInstall() error {
	ttsInstallMu.Lock()
	defer ttsInstallMu.Unlock()
	if ttsInstallBusy {
		return fmt.Errorf("another TTS install is in progress")
	}
	ttsInstallBusy = true
	return nil
}

func endTTSInstall() {
	ttsInstallMu.Lock()
	ttsInstallBusy = false
	ttsInstallMu.Unlock()
}

func installPiperEngine() error {
	url, name, err := piperArchiveURL()
	if err != nil {
		return err
	}
	dest := piperRuntimeDir()
	_ = os.RemoveAll(dest)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dataDir(), "tmp-"+name)
	defer os.Remove(tmp)
	appLogs.Emit("info", "tts", "Downloading Piper binary "+name)
	if err := downloadFile(url, tmp); err != nil {
		return err
	}
	appLogs.Emit("info", "tts", "Extracting Piper into "+dest)
	if err := extractArchive(tmp, dest); err != nil {
		_ = os.RemoveAll(dest)
		return err
	}
	if managedPiperBin() == "" {
		_ = os.RemoveAll(dest)
		return fmt.Errorf("piper binary missing after extract")
	}
	appLogs.Emit("info", "tts", "Piper engine installed at "+managedPiperBin())
	return nil
}

func removePiperEngine() error {
	bin := managedPiperBin()
	if bin == "" {
		return fmt.Errorf("no managed Piper install to delete")
	}
	if !pathUnderDataDir(bin) {
		return fmt.Errorf("Piper binary is outside helper data dir; refuse uninstall")
	}
	appLogs.Emit("info", "tts", "Removing managed Piper at "+piperRuntimeDir())
	_ = os.RemoveAll(piperRuntimeDir())
	legacy := filepath.Join(helperBinDir(), piperBinName)
	_ = os.Remove(legacy)
	_ = os.Remove(legacy + ".exe")
	appLogs.Emit("info", "tts", "Managed Piper removed")
	return nil
}

func installSherpaEngine() error {
	url, name, err := sherpaArchiveURL()
	if err != nil {
		return err
	}
	dest := sherpaRuntimeDir()
	_ = os.RemoveAll(dest)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dataDir(), "tmp-"+name)
	defer os.Remove(tmp)
	appLogs.Emit("info", "tts", "Downloading Sherpa-onnx "+name)
	if err := downloadFile(url, tmp); err != nil {
		return err
	}
	appLogs.Emit("info", "tts", "Extracting Sherpa-onnx into "+dest)
	if err := extractArchive(tmp, dest); err != nil {
		_ = os.RemoveAll(dest)
		return err
	}
	// Flatten one top-level folder if present (sherpa-onnx-v…/bin/…).
	if managedSherpaBin() == "" {
		entries, _ := os.ReadDir(dest)
		if len(entries) == 1 && entries[0].IsDir() {
			inner := filepath.Join(dest, entries[0].Name())
			tmpMove := dest + ".flat"
			_ = os.RemoveAll(tmpMove)
			if err := os.Rename(inner, tmpMove); err == nil {
				_ = os.RemoveAll(dest)
				_ = os.Rename(tmpMove, dest)
			}
		}
	}
	if managedSherpaBin() == "" {
		_ = os.RemoveAll(dest)
		return fmt.Errorf("sherpa-onnx-offline-tts missing after extract")
	}
	appLogs.Emit("info", "tts", "Sherpa-onnx installed at "+managedSherpaBin())
	return nil
}

func removeSherpaEngine() error {
	bin := managedSherpaBin()
	if bin == "" {
		return fmt.Errorf("no managed Sherpa-onnx install to delete")
	}
	if !pathUnderDataDir(bin) {
		return fmt.Errorf("Sherpa binary is outside helper data dir; refuse uninstall")
	}
	appLogs.Emit("info", "tts", "Removing managed Sherpa-onnx at "+sherpaRuntimeDir())
	_ = os.RemoveAll(sherpaRuntimeDir())
	legacy := filepath.Join(helperBinDir(), sherpaTTSBin)
	_ = os.Remove(legacy)
	_ = os.Remove(legacy + ".exe")
	appLogs.Emit("info", "tts", "Managed Sherpa-onnx removed")
	return nil
}

func installPiperModels(ids []string) error {
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		var spec *piperModelSpec
		for i := range curatedPiperModels {
			if curatedPiperModels[i].ID == id {
				spec = &curatedPiperModels[i]
				break
			}
		}
		if spec == nil {
			return fmt.Errorf("unknown Piper model %s", id)
		}
		dest := filepath.Join(piperModelsDir(), spec.ID+".onnx")
		jsonURL := strings.TrimSuffix(spec.URL, ".onnx") + ".onnx.json"
		jsonDest := dest + ".json"
		if fileExists(dest) {
			continue
		}
		appLogs.Emit("info", "tts", "Downloading Piper model "+spec.ID)
		if err := downloadFile(spec.URL, dest); err != nil {
			return err
		}
		if err := downloadFile(jsonURL, jsonDest); err != nil {
			appLogs.Emit("warn", "tts", "piper model json: "+err.Error())
		}
		appLogs.Emit("info", "tts", "Model saved: "+dest)
	}
	return nil
}

func removePiperModels(ids []string) error {
	dir := piperModelsDir()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		onnx := filepath.Join(dir, id+".onnx")
		if !pathUnderDataDir(onnx) {
			continue
		}
		_ = os.Remove(onnx)
		_ = os.Remove(onnx + ".json")
		subdir := filepath.Join(dir, id)
		if st, err := os.Stat(subdir); err == nil && st.IsDir() && pathUnderDataDir(subdir) {
			_ = os.RemoveAll(subdir)
		}
		appLogs.Emit("info", "tts", "Removed Piper model "+id)
	}
	return nil
}

func listInstalledKokoroIDs() []string {
	dir := kokoroModelsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "kokoro-") {
			continue
		}
		model := filepath.Join(dir, e.Name(), "model.onnx")
		int8 := filepath.Join(dir, e.Name(), "model.int8.onnx")
		if fileExists(model) || fileExists(int8) {
			out = append(out, e.Name())
		}
	}
	return out
}

func installKokoroModels(ids []string) error {
	dir := kokoroModelsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	installed := map[string]bool{}
	for _, id := range listInstalledKokoroIDs() {
		installed[id] = true
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || installed[id] {
			continue
		}
		var spec *kokoroModelSpec
		for i := range curatedKokoroModels {
			if curatedKokoroModels[i].ID == id {
				spec = &curatedKokoroModels[i]
				break
			}
		}
		if spec == nil {
			return fmt.Errorf("unknown Kokoro model %s", id)
		}
		name := filepath.Base(spec.URL)
		tmp := filepath.Join(dataDir(), "tmp-"+name)
		appLogs.Emit("info", "tts", "Downloading Kokoro model "+spec.ID)
		if err := downloadFile(spec.URL, tmp); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		appLogs.Emit("info", "tts", "Extracting Kokoro model "+spec.ID)
		if err := extractArchive(tmp, dir); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		_ = os.Remove(tmp)
		if !fileExists(filepath.Join(dir, spec.ID, "model.onnx")) &&
			!fileExists(filepath.Join(dir, spec.ID, "model.int8.onnx")) {
			return fmt.Errorf("kokoro model folder missing after extract: %s", spec.ID)
		}
		appLogs.Emit("info", "tts", "Kokoro model ready: "+spec.ID)
	}
	return nil
}

func removeKokoroModels(ids []string) error {
	dir := kokoroModelsDir()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || !strings.HasPrefix(id, "kokoro-") {
			continue
		}
		path := filepath.Join(dir, id)
		if !pathUnderDataDir(path) {
			continue
		}
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		appLogs.Emit("info", "tts", "Removed Kokoro model "+id)
	}
	return nil
}

func safeExtractPath(destDir, target string) bool {
	dest := filepath.Clean(destDir)
	t := filepath.Clean(target)
	if t == dest {
		return true
	}
	prefix := dest + string(os.PathSeparator)
	return strings.HasPrefix(t, prefix)
}

func extractArchive(archivePath, destDir string) error {
	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return extractZip(archivePath, destDir)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		f, err := os.Open(archivePath)
		if err != nil {
			return err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		return extractTar(gz, destDir)
	case strings.HasSuffix(lower, ".tar.bz2"), strings.HasSuffix(lower, ".tbz2"):
		f, err := os.Open(archivePath)
		if err != nil {
			return err
		}
		defer f.Close()
		return extractTar(bzip2.NewReader(f), destDir)
	default:
		return fmt.Errorf("unsupported archive: %s", filepath.Base(archivePath))
	}
}

func extractTar(r io.Reader, destDir string) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if name == "." || strings.HasPrefix(name, "..") {
			continue
		}
		target := filepath.Join(destDir, name)
		if !safeExtractPath(destDir, target) {
			return fmt.Errorf("refusing unsafe path in archive: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode)
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		}
	}
}

func extractZip(archivePath, destDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		name := filepath.Clean(f.Name)
		if name == "." || strings.HasPrefix(name, "..") {
			continue
		}
		target := filepath.Join(destDir, name)
		if !safeExtractPath(destDir, target) {
			return fmt.Errorf("refusing unsafe path in zip: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode())
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		closeOut := out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeOut != nil {
			return closeOut
		}
	}
	return nil
}
