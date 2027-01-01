package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// WecomStatus is GET /api/wecom/status from Go's wecom.Service.
type WecomStatus struct {
	State       string  `json:"state"`
	LastError   string  `json:"lastError"`
	ConnectedAt *string `json:"connectedAt"`
}

func (c *Client) WecomStatusGet(ctx context.Context) (*WecomStatus, error) {
	var out WecomStatus
	if err := c.wsDo(ctx, http.MethodGet, "/api/wecom/status", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) WecomReconnect(ctx context.Context) error {
	return c.wsDo(ctx, http.MethodPost, "/api/wecom/reconnect", nil, nil)
}

// WecomChatSend sends one proactive text message to a raw WeCom chat id or userid.
// A disconnected bot surfaces the server's "WeCom bot not connected" 400 text.
func (c *Client) WecomChatSend(ctx context.Context, chatID, text string) error {
	if chatID == "" {
		return errors.New("chatId required")
	}
	var out struct {
		OK bool `json:"ok"`
	}
	body := map[string]any{"text": text}
	if err := c.wsDo(ctx, http.MethodPost, "/api/wecom/chats/"+url.PathEscape(chatID)+"/send", body, &out); err != nil {
		return err
	}
	if !out.OK {
		return errors.New("WeCom send failed")
	}
	return nil
}
