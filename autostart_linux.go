//go:build linux

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	autostartCrontabMarker = "# pkrss-helper-autostart"
	autostartServiceFile   = "pkrss-helper.service"
)

func probeAutostart() autostartStatus {
	st := baseAutostartStatus()
	st.Supported = true

	if unitPath, ok := systemdUserUnitPath(); ok {
		if systemdUnitEnabled(unitPath) {
			st.Enabled = true
			st.Method = "systemd"
			st.Path = unitPath
			return st
		}
		if fileExists(unitPath) {
			// Unit present but not enabled — still report path.
			st.Method = "systemd"
			st.Path = unitPath
		}
	}

	if crontabHasAutostart() {
		st.Enabled = true
		st.Method = "crontab"
		return st
	}

	if st.Method == "" {
		if _, err := exec.LookPath("systemctl"); err == nil {
			st.Method = "systemd"
			if p, ok := systemdUserUnitPath(); ok {
				st.Path = p
			}
		} else if _, err := exec.LookPath("crontab"); err == nil {
			st.Method = "crontab"
		} else {
			st.Supported = false
			st.Reason = "Missing: systemctl or crontab"
		}
	}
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

	useSystemd := false
	if _, err := exec.LookPath("systemctl"); err == nil {
		if _, ok := systemdUserUnitPath(); ok {
			useSystemd = true
		}
	}

	if enabled {
		if useSystemd {
			if err := removeCrontabAutostart(); err != nil {
				return probeAutostart(), err
			}
			if err := enableSystemdAutostart(exe); err != nil {
				return probeAutostart(), err
			}
			return probeAutostart(), nil
		}
		if _, err := exec.LookPath("crontab"); err != nil {
			st.Supported = false
			st.Reason = "Missing: systemctl or crontab"
			return st, fmt.Errorf("%s", st.Reason)
		}
		if err := enableCrontabAutostart(exe); err != nil {
			return probeAutostart(), err
		}
		return probeAutostart(), nil
	}

	// Disable both so leftover entries do not double-start.
	var errs []string
	if useSystemd {
		if err := disableSystemdAutostart(); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if err := removeCrontabAutostart(); err != nil {
		errs = append(errs, err.Error())
	}
	out := probeAutostart()
	if out.Enabled && len(errs) > 0 {
		return out, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return out, nil
}

func systemdUserUnitPath() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, ".config", "systemd", "user", autostartServiceFile), true
}

func systemdUnitEnabled(unitPath string) bool {
	if !fileExists(unitPath) {
		return false
	}
	cmd := exec.Command("systemctl", "--user", "is-enabled", autostartServiceFile)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	s := strings.TrimSpace(string(out))
	return s == "enabled" || s == "static" || s == "indirect"
}

func enableSystemdAutostart(exe string) error {
	unitPath, ok := systemdUserUnitPath()
	if !ok {
		return fmt.Errorf("no home directory")
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return err
	}
	body := fmt.Sprintf(`[Unit]
Description=pkrss local helper
After=default.target

[Service]
Type=simple
ExecStart=%s %s
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
`, systemdExecStart(exe), autostartFlag)
	if err := os.WriteFile(unitPath, []byte(body), 0o644); err != nil {
		return err
	}
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	cmd := exec.Command("systemctl", "--user", "enable", autostartServiceFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func disableSystemdAutostart() error {
	unitPath, ok := systemdUserUnitPath()
	if !ok {
		return nil
	}
	_ = exec.Command("systemctl", "--user", "disable", "--now", autostartServiceFile).Run()
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	if fileExists(unitPath) {
		if err := os.Remove(unitPath); err != nil {
			return err
		}
	}
	return nil
}

func crontabHasAutostart() bool {
	cmd := exec.Command("crontab", "-l")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return bytes.Contains(out, []byte(autostartCrontabMarker))
}

func enableCrontabAutostart(exe string) error {
	lines, err := readCrontabLines()
	if err != nil {
		return err
	}
	filtered := filterCrontabLines(lines)
	entry := fmt.Sprintf("@reboot %s %s %s", shellQuote(exe), autostartFlag, autostartCrontabMarker)
	filtered = append(filtered, entry)
	return writeCrontabLines(filtered)
}

func removeCrontabAutostart() error {
	if _, err := exec.LookPath("crontab"); err != nil {
		return nil
	}
	lines, err := readCrontabLines()
	if err != nil {
		// No crontab for user is fine.
		if strings.Contains(err.Error(), "no crontab") {
			return nil
		}
		return err
	}
	filtered := filterCrontabLines(lines)
	if len(filtered) == len(lines) {
		return nil
	}
	return writeCrontabLines(filtered)
}

func readCrontabLines() ([]string, error) {
	cmd := exec.Command("crontab", "-l")
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.ToLower(string(out) + err.Error())
		if strings.Contains(msg, "no crontab") {
			return nil, nil
		}
		return nil, fmt.Errorf("crontab -l: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	raw := strings.ReplaceAll(string(out), "\r\n", "\n")
	raw = strings.TrimSuffix(raw, "\n")
	if raw == "" {
		return nil, nil
	}
	return strings.Split(raw, "\n"), nil
}

func filterCrontabLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, autostartCrontabMarker) || strings.Contains(line, "pkrss-helper-autostart") {
			continue
		}
		out = append(out, line)
	}
	return out
}

func writeCrontabLines(lines []string) error {
	body := ""
	if len(lines) > 0 {
		body = strings.Join(lines, "\n") + "\n"
	}
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = strings.NewReader(body)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("crontab: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// systemdExecStart quotes a path for ExecStart= (not shell syntax).
func systemdExecStart(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\"'\\") {
		return s
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`)
	return `"` + r.Replace(s) + `"`
}
