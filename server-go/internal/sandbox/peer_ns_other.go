//go:build !linux

package sandbox

import "net/http"

// Non-Linux hosts have no bwrap PID-namespace sandbox; terminal requests are allowed.
func terminalPeerAllowed(r *http.Request) bool {
	return true
}
