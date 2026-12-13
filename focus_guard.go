package main

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// beginChallengeFocusGuard restores the previously focused window a few times
// after Chrome raises itself. No-op when challengeFrontDisplay is on.
func beginChallengeFocusGuard() (stop func()) {
	if appSettings.get().ChallengeFrontDisplay {
		return func() {}
	}
	prev := captureActiveWindow()
	if prev == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		start := time.Now()
		// Brief pulse only: CDP minimize handles the raise; avoid stealing
		// focus back if the user opens Chrome to solve the challenge.
		for _, d := range []time.Duration{
			50 * time.Millisecond,
			200 * time.Millisecond,
			500 * time.Millisecond,
			1200 * time.Millisecond,
		} {
			wait := d - time.Since(start)
			if wait < 0 {
				wait = 0
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
				restoreActiveWindow(prev)
			}
		}
	}()
	return cancel
}

func captureActiveWindow() string {
	switch runtime.GOOS {
	case "linux":
		return captureActiveWindowLinux()
	case "darwin":
		return captureActiveWindowDarwin()
	case "windows":
		return captureActiveWindowWindows()
	default:
		return ""
	}
}

func restoreActiveWindow(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	switch runtime.GOOS {
	case "linux":
		restoreActiveWindowLinux(id)
	case "darwin":
		restoreActiveWindowDarwin(id)
	case "windows":
		restoreActiveWindowWindows(id)
	}
}

func captureActiveWindowLinux() string {
	if _, err := exec.LookPath("xdotool"); err == nil {
		out, err := exec.Command("xdotool", "getactivewindow").Output()
		if err == nil {
			return strings.TrimSpace(string(out))
		}
	}
	// Fallback: active window via xprop (_NET_ACTIVE_WINDOW).
	if _, err := exec.LookPath("xprop"); err != nil {
		return ""
	}
	out, err := exec.Command("xprop", "-root", "_NET_ACTIVE_WINDOW").Output()
	if err != nil {
		return ""
	}
	// _NET_ACTIVE_WINDOW(WINDOW): window id # 0x123456
	s := string(out)
	if i := strings.LastIndex(s, "#"); i >= 0 {
		return strings.TrimSpace(s[i+1:])
	}
	return ""
}

func restoreActiveWindowLinux(id string) {
	if _, err := exec.LookPath("xdotool"); err == nil {
		if exec.Command("xdotool", "windowactivate", "--sync", id).Run() == nil {
			return
		}
	}
	if _, err := exec.LookPath("wmctrl"); err == nil {
		if exec.Command("wmctrl", "-i", "-a", id).Run() == nil {
			return
		}
	}
	// X11 fallback without xdotool/wmctrl (no-op on pure Wayland clients).
	if _, err := exec.LookPath("xprop"); err == nil {
		_ = exec.Command("xprop", "-root", "-f", "_NET_ACTIVE_WINDOW", "32c",
			"-set", "_NET_ACTIVE_WINDOW", id).Run()
	}
}

func captureActiveWindowDarwin() string {
	out, err := exec.Command("osascript", "-e",
		`tell application "System Events" to get name of first application process whose frontmost is true`).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func restoreActiveWindowDarwin(name string) {
	if name == "" || strings.EqualFold(name, "Google Chrome") || strings.EqualFold(name, "Chromium") {
		return
	}
	script := `tell application "` + strings.ReplaceAll(name, `"`, `\"`) + `" to activate`
	_ = exec.Command("osascript", "-e", script).Run()
}

func captureActiveWindowWindows() string {
	ps := `(Add-Type -MemberDefinition '[DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();' -Name W -Namespace N -PassThru)::GetForegroundWindow().ToInt64()`
	out, err := exec.Command("powershell", "-NoProfile", "-Command", ps).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func restoreActiveWindowWindows(hwnd string) {
	ps := `
Add-Type -MemberDefinition @'
[DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hWnd);
[DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr hWnd, int nCmdShow);
'@ -Name W -Namespace N -ErrorAction SilentlyContinue
$h = [IntPtr]` + hwnd + `
[N.W]::ShowWindow($h, 5) | Out-Null
[N.W]::SetForegroundWindow($h) | Out-Null
`
	_ = exec.Command("powershell", "-NoProfile", "-Command", ps).Run()
}
