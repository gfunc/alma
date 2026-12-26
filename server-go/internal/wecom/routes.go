package wecom

// routes.go is /api/wecom/*: the settings page's status and reconnect, and
// its test send.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/router"
)

// Register adds the routes. Node has none of them, so every one answers:
//
//	GET  /api/wecom/status
//	POST /api/wecom/reconnect
//	POST /api/wecom/chats/:chatId/send   {text} | {filePath, caption?}
func (s *Service) Register(r *router.Registry) {
	r.Handle(http.MethodGet, "/api/wecom/status", Group, false, s.serveStatus)
	r.Handle(http.MethodPost, "/api/wecom/reconnect", Group, false, s.serveReconnect)
	r.Handle(http.MethodPost, "/api/wecom/chats/:chatId/send", Group, true, s.serveSend)
}

func (s *Service) serveStatus(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	httpx.JSON(w, r, http.StatusOK, s.Status())
	return nil
}

func (s *Service) serveReconnect(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	if err := s.Reconnect(r.Context()); err != nil {
		httpx.JSON(w, r, http.StatusBadGateway, obj("ok", false, "error", err.Error()))
		return nil
	}
	httpx.JSON(w, r, http.StatusOK, obj("ok", true))
	return nil
}

// serveSend is {text} or {filePath, caption?}: the settings page's test
// message.
func (s *Service) serveSend(w http.ResponseWriter, r *http.Request, raw []byte, over bool) error {
	in, ok := httpx.JSONBody(r, raw, over)
	if !ok || in == nil {
		httpx.Error(w, r, http.StatusBadRequest, "JSON body required")
		return nil
	}
	chatID := router.Param(r, "chatId")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	var err error
	if p := strings.TrimSpace(str(in.Val("filePath"))); p != "" {
		caption := strings.TrimSpace(str(in.Val("caption")))
		if caption == "" {
			caption = strings.TrimSpace(str(in.Val("text")))
		}
		err = s.SendFile(ctx, chatID, p, caption)
	} else if strings.TrimSpace(str(in.Val("text"))) != "" {
		err = s.SendText(ctx, chatID, str(in.Val("text")))
	} else {
		httpx.Error(w, r, http.StatusBadRequest, "text or filePath required")
		return nil
	}
	switch {
	case err == nil:
		httpx.JSON(w, r, http.StatusOK, obj("ok", true))
	case errors.Is(err, errNotConnected):
		httpx.Error(w, r, http.StatusBadRequest, "WeCom bot not connected")
	default:
		httpx.JSON(w, r, http.StatusBadGateway, obj("ok", false, "error", err.Error()))
	}
	return nil
}
