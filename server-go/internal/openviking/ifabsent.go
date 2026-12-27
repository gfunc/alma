package openviking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func mkdirAlreadyExists(code, msg string) bool {
	return code == "CONFLICT" && strings.Contains(strings.ToLower(msg), "already exists")
}

func batchTargetExists(code, msg string) bool {
	return code == "CONFLICT" && strings.Contains(strings.ToLower(msg), "already exists")
}

func (c *Client) ensureDir(ctx context.Context, dirURI string) error {
	status, raw, err := c.do(ctx, http.MethodPost, "/api/v1/fs/mkdir", nil, map[string]any{"uri": dirURI})
	if err != nil {
		return err
	}
	var env struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &env)
	}
	if status == http.StatusOK && env.Status == "ok" {
		return nil
	}
	if status == http.StatusConflict && env.Error != nil && mkdirAlreadyExists(env.Error.Code, env.Error.Message) {
		return nil
	}
	return fmt.Errorf("openviking: mkdir failed: HTTP %d", status)
}

// WriteIfAbsent atomically creates uri with if_absent under an existing (or
// ensured) rootURI via batch-write. On 409 already-exists it reads and returns
// the current file with created=false and nil error. Tags in the operation are
// persisted by OpenViking v0.5.10.
func (c *Client) WriteIfAbsent(ctx context.Context, rootURI, uri, content string, tags []string, vectorsOnly bool) (bool, FileContent, error) {
	if strings.TrimSpace(rootURI) == "" || strings.TrimSpace(uri) == "" {
		return false, FileContent{}, errors.New("openviking: WriteIfAbsent requires rootURI and uri")
	}
	if err := c.ensureDir(ctx, rootURI); err != nil {
		return false, FileContent{}, err
	}
	processingMode := "semantic_and_vectors"
	wait := false
	if vectorsOnly {
		processingMode = "vectors_only"
		wait = true
	}
	op := map[string]any{
		"uri":       uri,
		"content":   content,
		"mode":      "upsert",
		"if_absent": true,
	}
	if len(tags) > 0 {
		op["tags"] = tags
	}
	payload := map[string]any{
		"root_uri":        rootURI,
		"operations":      []map[string]any{op},
		"processing_mode": processingMode,
		"wait":            wait,
	}
	status, raw, err := c.do(ctx, http.MethodPost, "/api/v1/content/batch-write", nil, payload)
	if err != nil {
		return false, FileContent{}, err
	}
	var env struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &env)
	}
	if status == http.StatusConflict {
		if env.Error != nil && batchTargetExists(env.Error.Code, env.Error.Message) {
			fc, found, rerr := c.ReadFile(ctx, uri)
			if rerr != nil {
				return false, FileContent{}, rerr
			}
			if !found {
				return false, FileContent{}, errors.New("openviking: batch-write reported existing target but readback found none")
			}
			return false, fc, nil
		}
		return false, FileContent{}, fmt.Errorf("openviking: batch-write conflict failed: HTTP %d", status)
	}
	if status != http.StatusOK || env.Status != "ok" {
		return false, FileContent{}, fmt.Errorf("openviking: batch-write failed: HTTP %d", status)
	}
	fc, found, rerr := c.ReadFile(ctx, uri)
	if rerr != nil {
		return false, FileContent{}, &WriteReadbackError{URI: uri, Err: rerr}
	}
	if !found {
		return false, FileContent{}, &WriteReadbackError{URI: uri, Err: errors.New("openviking: created file missing on readback")}
	}
	return true, fc, nil
}
