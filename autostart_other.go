//go:build !linux && !darwin && !windows

package main

import "fmt"

func probeAutostart() autostartStatus {
	st := baseAutostartStatus()
	st.Supported = false
	st.Reason = "autostart not supported on " + st.OS
	return st
}

func setAutostart(enabled bool) (autostartStatus, error) {
	st := probeAutostart()
	return st, fmt.Errorf("%s", st.Reason)
}
