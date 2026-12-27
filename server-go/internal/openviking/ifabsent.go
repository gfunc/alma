package openviking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
)

type batchConflictDetails struct {
	ConflictType string `json:"conflict_type"`
	Retryable    bool   `json:"retryable"`
}

type batchErrorBody struct {
	Code    string                `json:"code"`
	Message string                `json:"message"`
	Details *batchConflictDetails `json:"details"`
}

func mkdirAlreadyExists(code, msg string) bool {
	return code == "CONFLICT" && strings.Contains(strings.ToLower(msg), "already exists")
}

func batchTargetExists(code, msg string) bool {
	return code == "CONFLICT" && strings.Contains(strings.ToLower(msg), "already exists")
}

func batchConflictIsBusy(code, msg string, d *batchConflictDetails) bool {
	if code != "CONFLICT" {
		return false
	}
	if d != nil && d.ConflictType == "path_busy" {
		return true
	}
	return strings.Contains(strings.ToLower(msg), "resource is busy")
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
	const maxBusyAttempts = 24
	for attempt := 0; ; attempt++ {
		status, raw, err := c.do(ctx, http.MethodPost, "/api/v1/content/batch-write", nil, payload)
		if err != nil {
			return false, FileContent{}, err
		}
		var env struct {
			Status string          `json:"status"`
			Error  *batchErrorBody `json:"error"`
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &env)
		}
		if status == http.StatusConflict {
			if env.Error != nil && batchConflictIsBusy(env.Error.Code, env.Error.Message, env.Error.Details) {
				// Concurrent batch-writes under one root_uri can lose OV's transient
				// path_busy lock before if_absent is evaluated. Retry within budget,
				// then fall back to a single readback reconcile.
				if attempt < maxBusyAttempts {
					delay := 15*time.Millisecond + time.Duration(attempt)*10*time.Millisecond
					if delay > 150*time.Millisecond {
						delay = 150 * time.Millisecond
					}
					delay += time.Duration(rand.Int64N(int64(delay) + 1))
					timer := time.NewTimer(delay)
					select {
					case <-ctx.Done():
						timer.Stop()
						return false, FileContent{}, ctx.Err()
					case <-timer.C:
					}
					continue
				}
				fc, found, rerr := c.ReadFile(ctx, uri)
				if rerr == nil && found {
					return false, fc, nil
				}
				return false, FileContent{}, fmt.Errorf("openviking: batch-write still busy after %d attempts: HTTP %d", maxBusyAttempts+1, status)
			}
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
		break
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
