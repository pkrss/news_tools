package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type lyricsWindow struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	closed chan struct{}
}

func newLyricsWindow() *lyricsWindow {
	return &lyricsWindow{}
}

func lyricsProfileDir() string {
	dir := filepath.Join(dataDir(), "lyrics-chrome-profile")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func findChromeBin() string {
	var names []string
	switch runtime.GOOS {
	case "windows":
		names = []string{"chrome.exe", "msedge.exe"}
	case "darwin":
		names = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"google-chrome", "chromium",
		}
	default:
		names = []string{
			"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome",
		}
	}
	for _, n := range names {
		if strings.Contains(n, string(filepath.Separator)) {
			if st, err := os.Stat(n); err == nil && !st.IsDir() {
				return n
			}
			continue
		}
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	if runtime.GOOS == "windows" {
		for _, p := range []string{
			os.Getenv("ProgramFiles") + `\Google\Chrome\Application\chrome.exe`,
			os.Getenv("ProgramFiles(x86)") + `\Google\Chrome\Application\chrome.exe`,
			os.Getenv("LocalAppData") + `\Google\Chrome\Application\chrome.exe`,
		} {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

func (w *lyricsWindow) ensureOpen() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd != nil && w.cmd.Process != nil {
		return
	}
	bin := findChromeBin()
	if bin == "" {
		appLogs.Emit("warn", "notify", "lyrics window: Chrome/Chromium not found")
		return
	}
	url := "http://127.0.0.1:18080/lyrics-overlay.html"
	args := []string{
		"--user-data-dir=" + lyricsProfileDir(),
		"--app=" + url,
		"--window-size=1100,240",
		"--window-position=120,720",
		"--disable-extensions",
		"--disable-sync",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-translate",
		"--disable-features=Translate,TranslateUI",
		"--class=PKRSSLyrics",
	}
	// Wayland Chrome is invisible to wmctrl/xprop; force X11 so ABOVE works.
	if runtime.GOOS == "linux" && appSettings.get().NotifyAlwaysOnTop {
		args = append(args, "--ozone-platform=x11")
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		appLogs.Emit("error", "notify", "lyrics window start failed: "+err.Error())
		return
	}
	w.cmd = cmd
	w.closed = make(chan struct{})
	appLogs.Emit("info", "notify", "lyrics window opened")
	go func() {
		_ = cmd.Wait()
		w.mu.Lock()
		if w.cmd == cmd {
			w.cmd = nil
		}
		ch := w.closed
		w.mu.Unlock()
		if ch != nil {
			close(ch)
		}
		appLogs.Emit("info", "notify", "lyrics window closed")
	}()
	if appSettings.get().NotifyAlwaysOnTop {
		go w.promoteAlwaysOnTop()
	}
}

func (w *lyricsWindow) applyAlwaysOnTop(on bool) {
	w.mu.Lock()
	alive := w.cmd != nil
	w.mu.Unlock()
	if !alive {
		return
	}
	if on {
		// Relaunch under X11 on Linux (native Wayland windows can't be raised).
		if runtime.GOOS == "linux" {
			w.close()
			w.ensureOpen()
			return
		}
		go w.promoteAlwaysOnTop()
		return
	}
	_ = tryLyricsClearAlwaysOnTop()
}

func (w *lyricsWindow) close() {
	w.mu.Lock()
	cmd := w.cmd
	w.cmd = nil
	w.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func (w *lyricsWindow) promoteAlwaysOnTop() {
	// Give Chrome time to map the window, then best-effort always-on-top.
	for i := 0; i < 12; i++ {
		time.Sleep(400 * time.Millisecond)
		w.mu.Lock()
		alive := w.cmd != nil
		w.mu.Unlock()
		if !alive {
			return
		}
		if tryLyricsAlwaysOnTop() {
			return
		}
	}
}

func tryLyricsAlwaysOnTop() bool {
	return setLyricsAbove(true)
}

func tryLyricsClearAlwaysOnTop() bool {
	return setLyricsAbove(false)
}

func setLyricsAbove(above bool) bool {
	switch runtime.GOOS {
	case "linux":
		return lyricsAlwaysOnTopLinux(above)
	case "darwin":
		if !above {
			return false
		}
		return lyricsAlwaysOnTopDarwin()
	case "windows":
		return lyricsAlwaysOnTopWindows(above)
	default:
		return false
	}
}

func lyricsAlwaysOnTopLinux(above bool) bool {
	action := "add,above"
	if !above {
		action = "remove,above"
	}
	// Prefer wmctrl when present; else xprop _NET_CLIENT_LIST walk.
	if _, err := exec.LookPath("wmctrl"); err == nil {
		out, err := exec.Command("wmctrl", "-l").Output()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				if !strings.Contains(line, "PKRSS Lyrics") {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) == 0 {
					continue
				}
				id := fields[0]
				if exec.Command("wmctrl", "-i", "-r", id, "-b", action).Run() == nil {
					return true
				}
			}
		}
	}
	if !above {
		return false
	}
	if _, err := exec.LookPath("xprop"); err != nil {
		return false
	}
	rootOut, err := exec.Command("xprop", "-root", "_NET_CLIENT_LIST").Output()
	if err != nil {
		return false
	}
	// _NET_CLIENT_LIST(WINDOW): window id # 0x1, 0x2, ...
	ids := parseXPropWindowIDs(string(rootOut))
	for _, id := range ids {
		nameOut, err := exec.Command("xprop", "-id", id, "WM_NAME", "WM_CLASS").Output()
		if err != nil {
			continue
		}
		s := string(nameOut)
		if !strings.Contains(s, "PKRSS Lyrics") && !strings.Contains(s, "PKRSSLyrics") {
			continue
		}
		// Append ABOVE to existing _NET_WM_STATE when possible.
		_ = exec.Command("xprop", "-id", id, "-f", "_NET_WM_STATE", "32a",
			"-set", "_NET_WM_STATE", "_NET_WM_STATE_ABOVE").Run()
		return true
	}
	return false
}

func parseXPropWindowIDs(raw string) []string {
	idx := strings.Index(raw, "#")
	if idx < 0 {
		return nil
	}
	parts := strings.Split(raw[idx+1:], ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

func lyricsAlwaysOnTopDarwin() bool {
	script := `tell application "System Events"
  set procs to every process whose name contains "Chrome" or name contains "Chromium"
  repeat with p in procs
    repeat with w in windows of p
      try
        if name of w contains "PKRSS Lyrics" then
          set value of attribute "AXMain" of w to true
        end if
      end try
    end repeat
  end repeat
end tell`
	return exec.Command("osascript", "-e", script).Run() == nil
}

func lyricsAlwaysOnTopWindows(above bool) bool {
	insertAfter := "-1" // HWND_TOPMOST
	if !above {
		insertAfter = "-2" // HWND_NOTOPMOST
	}
	ps := `
Add-Type @"
using System;
using System.Runtime.InteropServices;
public class LyricsWin {
  [DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr hWnd, IntPtr hWndInsertAfter, int X, int Y, int cx, int cy, uint uFlags);
  public const uint SWP_NOMOVE = 0x0002;
  public const uint SWP_NOSIZE = 0x0001;
  public const uint SWP_SHOWWINDOW = 0x0040;
}
"@
$p = Get-Process -Name chrome,msedge -ErrorAction SilentlyContinue | Where-Object { $_.MainWindowTitle -like '*PKRSS Lyrics*' } | Select-Object -First 1
if ($null -eq $p) { exit 1 }
[LyricsWin]::SetWindowPos($p.MainWindowHandle, [IntPtr]` + insertAfter + `, 0, 0, 0, 0, [LyricsWin]::SWP_NOMOVE -bor [LyricsWin]::SWP_NOSIZE -bor [LyricsWin]::SWP_SHOWWINDOW) | Out-Null
`
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps)
	return cmd.Run() == nil
}
