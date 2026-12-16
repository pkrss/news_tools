//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	autostartLaunchLabel = "com.pkrss.local-helper"
	autostartPlistName   = "com.pkrss.local-helper.plist"
)

func probeAutostart() autostartStatus {
	st := baseAutostartStatus()
	st.Supported = true
	st.Method = "launchd"
	plist, ok := launchAgentPath()
	if !ok {
		st.Supported = false
		st.Reason = "no home directory"
		return st
	}
	st.Path = plist
	st.Enabled = fileExists(plist)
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
	plist, ok := launchAgentPath()
	if !ok {
		st.Supported = false
		st.Reason = "no home directory"
		return st, fmt.Errorf("%s", st.Reason)
	}

	if enabled {
		if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
			return probeAutostart(), err
		}
		body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>%s</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <false/>
</dict>
</plist>
`, autostartLaunchLabel, xmlEscape(exe), autostartFlag)
		if err := os.WriteFile(plist, []byte(body), 0o644); err != nil {
			return probeAutostart(), err
		}
		_ = launchctlUnload(plist)
		if err := launchctlLoad(plist); err != nil {
			return probeAutostart(), err
		}
		return probeAutostart(), nil
	}

	_ = launchctlUnload(plist)
	if fileExists(plist) {
		if err := os.Remove(plist); err != nil {
			return probeAutostart(), err
		}
	}
	return probeAutostart(), nil
}

func launchAgentPath() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, "Library", "LaunchAgents", autostartPlistName), true
}

func launchctlLoad(plist string) error {
	uid := os.Getuid()
	domain := "gui/" + strconv.Itoa(uid)
	cmd := exec.Command("launchctl", "bootstrap", domain, plist)
	if out, err := cmd.CombinedOutput(); err != nil {
		// Fallback for older macOS.
		cmd2 := exec.Command("launchctl", "load", "-w", plist)
		if out2, err2 := cmd2.CombinedOutput(); err2 != nil {
			return fmt.Errorf("launchctl: %w (%s); fallback: %v (%s)", err, strings.TrimSpace(string(out)), err2, strings.TrimSpace(string(out2)))
		}
	}
	return nil
}

func launchctlUnload(plist string) error {
	uid := os.Getuid()
	domain := "gui/" + strconv.Itoa(uid)
	_ = exec.Command("launchctl", "bootout", domain+"/"+autostartLaunchLabel).Run()
	_ = exec.Command("launchctl", "unload", "-w", plist).Run()
	return nil
}

func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}
