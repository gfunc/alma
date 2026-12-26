package sandbox

import "net/http"

const TerminalForbiddenMessage = "terminal endpoints are unavailable inside the sandbox"

// TerminalPeerAllowed reports whether a terminal HTTP or WebSocket request comes from
// a process in this server's PID namespace, or a remote non-loopback peer not in local /proc.
func TerminalPeerAllowed(r *http.Request) bool {
	return terminalPeerAllowed(r)
}
