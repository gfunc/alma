//go:build linux

package sandbox

import (
	"context"
	"net"
)

func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return ctx
}
