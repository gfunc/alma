package sandbox

import (
	"net/http"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/router"
)

const (
	TerminalForbiddenMessage = "terminal endpoints are unavailable inside the sandbox"
	LocalAPIForbiddenMessage = "endpoint is unavailable inside the sandbox"
)

func LocalPeerAllowed(r *http.Request) bool {
	return terminalPeerAllowed(r)
}

func TerminalPeerAllowed(r *http.Request) bool {
	return LocalPeerAllowed(r)
}

func RequireLocalPeer(h router.Handler) router.Handler {
	return func(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
		if !LocalPeerAllowed(r) {
			httpx.JSON(w, r, http.StatusForbidden, map[string]any{"error": LocalAPIForbiddenMessage})
			return nil
		}
		return h(w, r, body, over)
	}
}

func RequireLocalPeerHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !LocalPeerAllowed(r) {
			httpx.JSON(w, r, http.StatusForbidden, map[string]any{"error": LocalAPIForbiddenMessage})
			return
		}
		next.ServeHTTP(w, r)
	})
}
