//go:build !linux

package sandbox

import (
	"context"
	"net"
	"net/http"
)

func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return ctx
}

// Non-Linux hosts have no bwrap PID-namespace sandbox; terminal requests are allowed.
func terminalPeerAllowed(r *http.Request) bool {
	return true
}
