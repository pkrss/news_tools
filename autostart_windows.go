//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const autostartShortcutName = "pkrss-helper.lnk"

func probeAutostart() autostartStatus {
	st := baseAutostartStatus()
	st.Supported = true
	st.Method = "startup"
	link, ok := windowsStartupShortcutPath()
	if !ok {
		st.Supported = false
		st.Reason = "no APPDATA / home directory"
		return st
	}
	st.Path = link
	st.Enabled = fileExists(link)
	return st
}

func setAutostart(enabled bool) (autostartStatus, error) {
	st := baseAutostartStatus()
	exe := st.Executable
	if exe == "" {
		return st, fmt.Errorf("cannot resolve executable")
	}
	if _, err := resolveHelperExecutable(); err != nil {
		st.Reason = err.Error()
		return st, err
	}
	link, ok := windowsStartupShortcutPath()
	if !ok {
		st.Supported = false
		st.Reason = "no APPDATA / home directory"
		return st, fmt.Errorf("%s", st.Reason)
	}

	if enabled {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			return probeAutostart(), err
		}
		workDir := filepath.Dir(exe)
		script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$ws = New-Object -ComObject WScript.Shell
$s = $ws.CreateShortcut(%s)
$s.TargetPath = %s
$s.Arguments = %s
$s.WorkingDirectory = %s
$s.WindowStyle = 7
$s.Description = 'pkrss local helper'
$s.Save()
`, psQuote(link), psQuote(exe), psQuote(autostartFlag), psQuote(workDir))
		cmd := powershellEncoded(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			return probeAutostart(), fmt.Errorf("create shortcut: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return probeAutostart(), nil
	}

	if fileExists(link) {
		if err := os.Remove(link); err != nil {
			return probeAutostart(), err
		}
	}
	return probeAutostart(), nil
}

func windowsStartupShortcutPath() (string, bool) {
	if appdata := strings.TrimSpace(os.Getenv("APPDATA")); appdata != "" {
		return filepath.Join(appdata, "Microsoft", "Windows", "Start Menu", "Programs", "Startup", autostartShortcutName), true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, "AppData", "Roaming", "Microsoft", "Windows", "Start Menu", "Programs", "Startup", autostartShortcutName), true
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
