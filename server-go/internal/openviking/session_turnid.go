package openviking

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
)

type TaggedMessage struct {
	Role    string
	Content string
	TurnID  string
}

func (c *Client) AppendTaggedMessages(ctx context.Context, sessionID string, items []TaggedMessage) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("openviking: sessionID must not be empty")
	}
	const batchSize = 100
	p := "/api/v1/sessions/" + url.PathEscape(sessionID) + "/messages/batch"
	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		msgs := make([]map[string]any, 0, end-start)
		for _, it := range items[start:end] {
			m := map[string]any{"role": it.Role, "content": it.Content}
			if it.TurnID != "" {
				m["turn_id"] = it.TurnID
			}
			msgs = append(msgs, m)
		}
		env, status, err := c.call(ctx, http.MethodPost, p, nil, map[string]any{"messages": msgs})
		if err != nil {
			return err
		}
		if status != http.StatusOK || env.Status != "ok" {
			return c.apiFailure("append tagged messages", status, env)
		}
		var res struct {
			Added *int `json:"added"`
		}
		if err := json.Unmarshal(env.Result, &res); err != nil || res.Added == nil || *res.Added != len(msgs) {
			return errors.New("openviking: batch append acknowledgement mismatch")
		}
	}
	return nil
}

// SessionTurnIDs returns non-empty turn_id values present in active session messages and stored archives.
func (c *Client) SessionTurnIDs(ctx context.Context, sessionID string) (map[string]bool, error) {
	out := map[string]bool{}
	if strings.TrimSpace(sessionID) == "" {
		return out, errors.New("openviking: sessionID must not be empty")
	}
	collect := func(raw json.RawMessage) error {
		var list []struct {
			TurnID string `json:"turn_id"`
		}
		if len(raw) == 0 {
			return nil
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		for _, m := range list {
			if m.TurnID != "" {
				out[m.TurnID] = true
			}
		}
		return nil
	}

	ctxPath := "/api/v1/sessions/" + url.PathEscape(sessionID) + "/context"
	env, status, err := c.call(ctx, http.MethodGet, ctxPath, nil, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || env.Status != "ok" {
		return nil, c.apiFailure("get session context", status, env)
	}
	var ctxRes struct {
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(env.Result, &ctxRes); err != nil {
		return nil, errors.New("openviking: decode session context failed")
	}
	if err := collect(ctxRes.Messages); err != nil {
		return nil, errors.New("openviking: decode context messages failed")
	}

	sessPath := "/api/v1/sessions/" + url.PathEscape(sessionID)
	senv, sstatus, err := c.call(ctx, http.MethodGet, sessPath, nil, nil)
	if err != nil {
		return nil, err
	}
	if sstatus != http.StatusOK || senv.Status != "ok" {
		return nil, c.apiFailure("get session for archives", sstatus, senv)
	}
	var sessRes struct {
		User struct {
			AccountID string `json:"account_id"`
			UserID    string `json:"user_id"`
		} `json:"user"`
	}
	_ = json.Unmarshal(senv.Result, &sessRes)
	if sessRes.User.UserID == "" {
		return out, nil
	}
	histURI := "viking://user/" + sessRes.User.UserID + "/sessions/" + sessionID + "/history"
	q := url.Values{}
	q.Set("uri", histURI)
	lenv, lstatus, err := c.call(ctx, http.MethodGet, "/api/v1/fs/ls", q, nil)
	if err != nil || lstatus != http.StatusOK || lenv.Status != "ok" {
		return out, nil
	}
	var entries []struct {
		URI   string `json:"uri"`
		IsDir bool   `json:"isDir"`
	}
	if err := json.Unmarshal(lenv.Result, &entries); err != nil {
		return out, nil
	}
	for _, e := range entries {
		if !e.IsDir {
			continue
		}
		aid := path.Base(e.URI)
		ap := "/api/v1/sessions/" + url.PathEscape(sessionID) + "/archives/" + url.PathEscape(aid)
		aenv, ast, err := c.call(ctx, http.MethodGet, ap, nil, nil)
		if err != nil || ast != http.StatusOK || aenv.Status != "ok" {
			continue
		}
		var ares struct {
			Messages json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(aenv.Result, &ares); err != nil {
			continue
		}
		_ = collect(ares.Messages)
	}
	return out, nil
}
