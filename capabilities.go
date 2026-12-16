package main

import (
	"os"
	"runtime"
	"strings"
)

// featureCap describes whether a control-panel feature can work on this host.
type featureCap struct {
	Supported bool     `json:"supported"`
	Missing   []string `json:"missing,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Path      string   `json:"path,omitempty"`
}

type systemCapabilities struct {
	OS             string     `json:"os"`
	Arch           string     `json:"arch"`
	Chrome         featureCap `json:"chrome"`
	Display        featureCap `json:"display"`
	Python         featureCap `json:"python"`
	Docker         featureCap `json:"docker"`
	HumanChallenge featureCap `json:"humanChallenge"`
	LyricsOverlay  featureCap `json:"lyricsOverlay"`
	ArgosInstall   featureCap `json:"argosInstall"`
	OpenBBInstall  featureCap `json:"openbbInstall"`
	RSSHubManaged  featureCap `json:"rsshubManaged"`
}

func hasGUIDisplay() bool {
	switch runtime.GOOS {
	case "windows", "darwin":
		// Desktop OSes; headless Server Core is rare for this helper.
		return true
	default:
		return strings.TrimSpace(os.Getenv("DISPLAY")) != "" ||
			strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != ""
	}
}

func capOK(path string) featureCap {
	return featureCap{Supported: true, Path: path}
}

func capMissing(items ...string) featureCap {
	reason := "Missing: " + strings.Join(items, ", ")
	return featureCap{Supported: false, Missing: items, Reason: reason}
}

func mergeMissing(parts ...featureCap) featureCap {
	var miss []string
	seen := map[string]struct{}{}
	for _, p := range parts {
		if p.Supported {
			continue
		}
		for _, m := range p.Missing {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			miss = append(miss, m)
		}
	}
	if len(miss) == 0 {
		return featureCap{Supported: true}
	}
	return capMissing(miss...)
}

func probeSystemCapabilities() systemCapabilities {
	chromePath := findChromeBin()
	chrome := capOK(chromePath)
	if chromePath == "" {
		chrome = capMissing("Chrome/Chromium")
	}

	display := featureCap{Supported: true}
	if !hasGUIDisplay() {
		display = capMissing("graphical display (DISPLAY or WAYLAND_DISPLAY)")
	}

	pyPath := systemPython()
	python := capOK(pyPath)
	if pyPath == "" {
		python = capMissing("python3")
	}

	dockPath := dockerBin()
	docker := capOK(dockPath)
	if dockPath == "" {
		docker = capMissing("docker")
	}

	return systemCapabilities{
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		Chrome:         chrome,
		Display:        display,
		Python:         python,
		Docker:         docker,
		HumanChallenge: mergeMissing(chrome, display),
		LyricsOverlay:  mergeMissing(chrome, display),
		ArgosInstall:   python,
		OpenBBInstall:  python,
		RSSHubManaged:  docker,
	}
}
