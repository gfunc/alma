package openviking

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

type FileStat struct {
	URI              string
	Size             int64
	IsDir            bool
	TimestampVersion int64
}

func (c *Client) StatFile(ctx context.Context, uri string) (FileStat, bool, error) {
	if strings.TrimSpace(uri) == "" {
		return FileStat{}, false, errors.New("openviking: uri must not be empty")
	}
	q := url.Values{}
	q.Set("uri", uri)
	env, status, err := c.call(ctx, http.MethodGet, "/api/v1/fs/stat", q, nil)
	if err != nil {
		return FileStat{}, false, err
	}
	if status == http.StatusNotFound {
		return FileStat{}, false, nil
	}
	if status != http.StatusOK || env.Status != "ok" {
		return FileStat{}, false, c.apiFailure("stat file", status, env)
	}
	var raw struct {
		URI              string `json:"uri"`
		Size             int64  `json:"size"`
		IsDir            bool   `json:"isDir"`
		TimestampVersion int64  `json:"timestamp_version"`
	}
	if err := json.Unmarshal(env.Result, &raw); err != nil {
		return FileStat{}, false, errors.New("openviking: decode fs/stat result failed")
	}
	return FileStat{URI: raw.URI, Size: raw.Size, IsDir: raw.IsDir, TimestampVersion: raw.TimestampVersion}, true, nil
}

type SessionInfo struct {
	SessionID         string
	MessageCount      int
	TotalMessageCount int
}

func (c *Client) SessionInfo(ctx context.Context, sessionID string) (SessionInfo, bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return SessionInfo{}, false, errors.New("openviking: sessionID must not be empty")
	}
	path := "/api/v1/sessions/" + url.PathEscape(sessionID)
	env, status, err := c.call(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return SessionInfo{}, false, err
	}
	if status == http.StatusNotFound {
		return SessionInfo{}, false, nil
	}
	if status != http.StatusOK || env.Status != "ok" {
		return SessionInfo{}, false, c.apiFailure("get session", status, env)
	}
	var raw struct {
		SessionID         string `json:"session_id"`
		MessageCount      int    `json:"message_count"`
		TotalMessageCount int    `json:"total_message_count"`
	}
	if err := json.Unmarshal(env.Result, &raw); err != nil {
		return SessionInfo{}, false, errors.New("openviking: decode session result failed")
	}
	return SessionInfo{SessionID: raw.SessionID, MessageCount: raw.MessageCount, TotalMessageCount: raw.TotalMessageCount}, true, nil
}
