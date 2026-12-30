package openviking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	BaseURL    string
	APIKey     string
	Account    string
	User       string
	HTTPClient *http.Client
}

type Client struct {
	baseURL string
	apiKey  string
	account string
	user    string
	hc      *http.Client
}

func New(cfg Config) (*Client, error) {
	rawBase := strings.TrimSpace(cfg.BaseURL)
	if rawBase == "" || strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("openviking: BaseURL and APIKey are required")
	}
	u, err := url.Parse(rawBase)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("openviking: BaseURL must be a valid http or https URL")
	}
	if u.User != nil {
		return nil, errors.New("openviking: BaseURL must not contain userinfo credentials")
	}
	hc := &http.Client{Timeout: 30 * time.Second}
	if cfg.HTTPClient != nil {
		cp := *cfg.HTTPClient
		hc = &cp
		if hc.Timeout <= 0 {
			hc.Timeout = 30 * time.Second
		}
	}
	hc.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{
		baseURL: strings.TrimRight(u.String(), "/"),
		apiKey:  cfg.APIKey,
		account: cfg.Account,
		user:    cfg.User,
		hc:      hc,
	}, nil
}

type Identity struct{ AccountID, UserID string }

func (c *Client) Identity(ctx context.Context) (Identity, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/health", nil, nil)
	if err != nil {
		return Identity{}, err
	}
	if status != http.StatusOK {
		return Identity{}, fmt.Errorf("openviking: GET /health failed: HTTP %d", status)
	}
	var h struct {
		Status    string `json:"status"`
		AccountID string `json:"account_id"`
		UserID    string `json:"user_id"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return Identity{}, errors.New("openviking: decode /health response failed")
	}
	if h.Status != "ok" || h.AccountID == "" || h.UserID == "" {
		return Identity{}, errors.New("openviking: /health did not return an authenticated account_id and user_id")
	}
	return Identity{AccountID: h.AccountID, UserID: h.UserID}, nil
}

type SearchContextRequest struct {
	Query, SessionID, ContextType, QueryExpansion string
	Limit, MaxTokens                              int
	Level                                         []int
	ExcludeURIs, TargetURIs                       []string
	Mode                                          string
	Purpose                                       string
	Quotas                                        map[string]int
	Tags                                          []string
	PeerScope                                     string
}

type SearchEntry struct {
	URI, Category, Detail, Text, Origin string
	Score                               float64
	Tags                                []string
}

type SearchResult struct {
	Entries  []SearchEntry
	Rendered string
	Total    int
}

type searchRow struct {
	URI         string   `json:"uri"`
	Category    string   `json:"category"`
	ContextType string   `json:"context_type"`
	Detail      string   `json:"detail"`
	Text        string   `json:"text"`
	Abstract    string   `json:"abstract"`
	Origin      string   `json:"origin"`
	Score       float64  `json:"score"`
	Tags        []string `json:"tags"`
}

func (r searchRow) entry(listMode bool) SearchEntry {
	cat := r.Category
	if cat == "" {
		cat = r.ContextType
	}
	txt := r.Text
	if listMode && txt == "" {
		txt = r.Abstract
	}
	return SearchEntry{
		URI:      r.URI,
		Category: cat,
		Detail:   r.Detail,
		Text:     txt,
		Origin:   r.Origin,
		Score:    r.Score,
		Tags:     r.Tags,
	}
}

func (c *Client) Search(ctx context.Context, req SearchContextRequest) (SearchResult, error) {
	if req.Mode != "list" && req.Mode != "context" {
		return SearchResult{}, fmt.Errorf("openviking: Search Mode must be \"list\" or \"context\", got %q", req.Mode)
	}
	if req.Mode == "context" && len(req.TargetURIs) > 0 {
		return SearchResult{}, errors.New("openviking: TargetURIs is not supported in mode=context")
	}
	payload := map[string]any{
		"query": req.Query,
		"mode":  req.Mode,
	}
	if req.SessionID != "" {
		payload["session_id"] = req.SessionID
	}
	if req.ContextType != "" {
		payload["context_type"] = req.ContextType
	}
	if req.Limit > 0 {
		payload["limit"] = req.Limit
	}
	if len(req.Tags) > 0 {
		payload["tags"] = req.Tags
	}
	if req.Mode == "list" {
		if len(req.TargetURIs) > 0 {
			payload["target_uri"] = req.TargetURIs
		}
		if len(req.Level) > 0 {
			payload["level"] = req.Level
		}
	} else {
		if req.QueryExpansion != "" {
			payload["query_expansion"] = req.QueryExpansion
		}
		if req.MaxTokens > 0 {
			payload["max_tokens"] = req.MaxTokens
		}
		if len(req.ExcludeURIs) > 0 {
			payload["exclude_uris"] = req.ExcludeURIs
		}
		if req.Purpose != "" {
			payload["purpose"] = req.Purpose
		}
		if len(req.Quotas) > 0 {
			payload["quotas"] = req.Quotas
		}
		if req.PeerScope != "" {
			payload["peer_scope"] = req.PeerScope
		}
	}

	env, status, err := c.call(ctx, http.MethodPost, "/api/v1/search/search", nil, payload)
	if err != nil {
		return SearchResult{}, err
	}
	if status != http.StatusOK || env.Status != "ok" {
		return SearchResult{}, c.apiFailure("search", status, env)
	}
	var res struct {
		Entries   []searchRow `json:"entries"`
		Rendered  string      `json:"rendered"`
		Total     *int        `json:"total"`
		Memories  []searchRow `json:"memories"`
		Resources []searchRow `json:"resources"`
		Skills    []searchRow `json:"skills"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return SearchResult{}, errors.New("openviking: decode search result failed")
	}
	out := SearchResult{Rendered: res.Rendered, Entries: make([]SearchEntry, 0, len(res.Entries))}
	if req.Mode == "context" {
		for _, r := range res.Entries {
			out.Entries = append(out.Entries, r.entry(false))
		}
	} else {
		out.Entries = make([]SearchEntry, 0, len(res.Memories)+len(res.Resources)+len(res.Skills))
		for _, group := range [][]searchRow{res.Memories, res.Resources, res.Skills} {
			for _, r := range group {
				out.Entries = append(out.Entries, r.entry(true))
			}
		}
	}
	if res.Total != nil {
		out.Total = *res.Total
	} else {
		out.Total = len(out.Entries)
	}
	return out, nil
}

type FileContent struct {
	URI, Content     string
	TimestampVersion int64
}

func (c *Client) ReadFile(ctx context.Context, uri string) (FileContent, bool, error) {
	q := url.Values{}
	q.Set("uri", uri)
	q.Set("with_meta", "true")
	env, status, err := c.call(ctx, http.MethodGet, "/api/v1/content/read", q, nil)
	if err != nil {
		return FileContent{}, false, err
	}
	if status == http.StatusNotFound {
		return FileContent{}, false, nil
	}
	if status != http.StatusOK || env.Status != "ok" {
		return FileContent{}, false, c.apiFailure("read file", status, env)
	}
	var content string
	if err := json.Unmarshal(env.Result, &content); err != nil {
		return FileContent{}, false, errors.New("openviking: unexpected content/read result type")
	}
	var ts int64
	if env.Meta != nil && env.Meta.TimestampVersion != nil {
		ts = *env.Meta.TimestampVersion
	}
	return FileContent{URI: uri, Content: content, TimestampVersion: ts}, true, nil
}

// WriteFile writes content and returns the stored file read back with its current
// TimestampVersion. vectorsOnly writes wait for vector indexing; other modes use
// OpenViking's async semantic queue so the call does not block on summary LLMs.
// Non-nil tags replace existing tags. If the write is acknowledged but read-back
// fails, WriteFile returns *WriteReadbackError and callers must not blindly retry append.
func (c *Client) WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (FileContent, error) {
	if mode == "" {
		mode = "replace"
	}
	processingMode := "semantic_and_vectors"
	wait := false
	if vectorsOnly {
		processingMode = "vectors_only"
		wait = true
	}
	payload := map[string]any{
		"uri":             uri,
		"content":         content,
		"mode":            mode,
		"processing_mode": processingMode,
		"wait":            wait,
	}
	if tags != nil {
		payload["tags"] = tags
	}
	if expectedVersion != nil {
		payload["expected_timestamp_version"] = *expectedVersion
	}
	env, status, err := c.call(ctx, http.MethodPost, "/api/v1/content/write", nil, payload)
	if err != nil {
		return FileContent{}, err
	}
	if status == http.StatusConflict {
		return FileContent{}, conflictError(env, expectedVersion)
	}
	if status != http.StatusOK || env.Status != "ok" {
		return FileContent{}, c.apiFailure("write file", status, env)
	}
	fc, found, rerr := c.ReadFile(ctx, uri)
	if rerr != nil {
		return FileContent{}, &WriteReadbackError{URI: uri, Err: rerr}
	}
	if !found {
		return FileContent{}, &WriteReadbackError{URI: uri, Err: errors.New("openviking: file not found on readback after acknowledged write")}
	}
	return fc, nil
}

type VersionConflictError struct{ Expected, Actual int64 }

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("openviking: version conflict (expected=%d, actual=%d)", e.Expected, e.Actual)
}

func conflictError(env apiEnvelope, expectedVersion *int64) error {
	var details struct {
		Expected *int64 `json:"expected_timestamp_version"`
		Actual   *int64 `json:"actual_timestamp_version"`
	}
	if env.Error != nil && len(env.Error.Details) > 0 {
		_ = json.Unmarshal(env.Error.Details, &details)
	}
	vc := &VersionConflictError{}
	if details.Expected != nil {
		vc.Expected = *details.Expected
	} else if expectedVersion != nil {
		vc.Expected = *expectedVersion
	}
	if details.Actual != nil {
		vc.Actual = *details.Actual
	}
	return vc
}

// SetTags merges non-empty k=v tags by key (incoming values win on shared keys,
// unmentioned keys are kept) and verifies via read-back. An empty slice is a no-op.
func (c *Client) SetTags(ctx context.Context, uri string, tags []string) error {
	if len(tags) == 0 {
		return nil
	}
	existing, err := c.readFileTags(ctx, uri)
	if err != nil {
		return err
	}
	env, status, err := c.call(ctx, http.MethodPost, "/api/v1/content/set_tags", nil, map[string]any{
		"uri": uri, "tags": tags, "mode": "append", "recursive": false,
	})
	if err != nil {
		return err
	}
	if status != http.StatusOK || env.Status != "ok" {
		return c.apiFailure("set tags", status, env)
	}
	var res struct {
		TagsUpdated  *bool `json:"tags_updated"`
		SuccessCount *int  `json:"success_count"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return errors.New("openviking: decode set_tags result failed")
	}
	if (res.TagsUpdated != nil && !*res.TagsUpdated) || (res.SuccessCount != nil && *res.SuccessCount == 0) {
		return errors.New("openviking: set_tags reported no tags updated")
	}
	got, err := c.readFileTags(ctx, uri)
	if err != nil {
		return err
	}
	gotMap := make(map[string]string, len(got))
	for _, item := range got {
		if k, v, ok := strings.Cut(item, "="); ok {
			gotMap[k] = v
		}
	}
	incomingKeys := make(map[string]bool, len(tags))
	for _, item := range tags {
		k, v, ok := strings.Cut(item, "=")
		if !ok || gotMap[k] != v {
			return errors.New("openviking: set_tags readback missing requested tag")
		}
		incomingKeys[k] = true
	}
	for _, item := range existing {
		k, v, ok := strings.Cut(item, "=")
		if ok && !incomingKeys[k] && gotMap[k] != v {
			return errors.New("openviking: set_tags readback lost pre-existing tag key")
		}
	}
	return nil
}

func (c *Client) readFileTags(ctx context.Context, uri string) ([]string, error) {
	q := url.Values{}
	q.Set("uri", uri)
	env, status, err := c.call(ctx, http.MethodGet, "/api/v1/fs/attrs", q, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || env.Status != "ok" {
		return nil, c.apiFailure("read file tags", status, env)
	}
	var res struct {
		Attrs struct {
			Tags []string `json:"tags"`
		} `json:"attrs"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return nil, errors.New("openviking: decode fs/attrs result failed")
	}
	return res.Attrs.Tags, nil
}

func (c *Client) DeleteFile(ctx context.Context, uri string, recursive bool) error {
	q := url.Values{}
	q.Set("uri", uri)
	q.Set("recursive", strconv.FormatBool(recursive))
	q.Set("wait", "true")
	env, status, err := c.call(ctx, http.MethodDelete, "/api/v1/fs", q, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status != http.StatusOK || env.Status != "ok" {
		return c.apiFailure("delete file", status, env)
	}
	return nil
}

func (c *Client) EnsureSessionPolicy(ctx context.Context, sessionID string, policy map[string]any) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("openviking: sessionID must not be empty")
	}
	env, status, err := c.call(ctx, http.MethodPost, "/api/v1/sessions", nil, map[string]any{
		"session_id":         sessionID,
		"auto_commit_policy": policy,
	})
	if err != nil {
		return err
	}
	if status >= 200 && status < 300 && env.Status == "ok" {
		return nil
	}
	if status != http.StatusConflict {
		return c.apiFailure("create session", status, env)
	}
	patchPath := "/api/v1/sessions/" + url.PathEscape(sessionID) + "/config"
	env2, status2, err2 := c.call(ctx, http.MethodPatch, patchPath, nil, map[string]any{
		"auto_commit_policy": policy,
	})
	if err2 != nil {
		return err2
	}
	if status2 != http.StatusOK || env2.Status != "ok" {
		return c.apiFailure("update session config", status2, env2)
	}
	return nil
}

// CommitResult is CommitSession's answer.
type CommitResult struct {
	SessionID string
	// Archived is true when OpenViking moved the session's pending messages
	// into an archive and queued their memory extraction (TaskID). False when
	// there was nothing to archive (Reason "no_messages" or
	// "all_within_keep_window"): nothing failed, the session is just current.
	Archived bool
	TaskID   string
	Reason   string
}

// CommitSession archives the session's pending messages and queues their
// memory extraction. The request waits for the archive (file writes under
// OpenViking's session lock, up to 30s when another commit holds it); the
// extraction LLM runs on after the answer and keeps going whatever the
// caller's context does.
func (c *Client) CommitSession(ctx context.Context, sessionID string) (CommitResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return CommitResult{}, errors.New("openviking: sessionID must not be empty")
	}
	path := "/api/v1/sessions/" + url.PathEscape(sessionID) + "/commit"
	env, status, err := c.call(ctx, http.MethodPost, path, nil, map[string]any{})
	if err != nil {
		return CommitResult{}, err
	}
	if status != http.StatusOK || env.Status != "ok" {
		return CommitResult{}, c.apiFailure("commit session", status, env)
	}
	var raw struct {
		SessionID string  `json:"session_id"`
		Archived  bool    `json:"archived"`
		TaskID    *string `json:"task_id"`
		Reason    string  `json:"reason"`
	}
	if err := json.Unmarshal(env.Result, &raw); err != nil {
		return CommitResult{}, errors.New("openviking: decode commit result failed")
	}
	res := CommitResult{SessionID: raw.SessionID, Archived: raw.Archived, Reason: raw.Reason}
	if raw.TaskID != nil {
		res.TaskID = *raw.TaskID
	}
	return res, nil
}

func (c *Client) AppendSessionMessages(ctx context.Context, sessionID string, messages []Message) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("openviking: sessionID must not be empty")
	}
	if len(messages) == 0 {
		return nil
	}
	type msgItem struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	path := "/api/v1/sessions/" + url.PathEscape(sessionID) + "/messages/batch"
	const batchSize = 100
	for start := 0; start < len(messages); start += batchSize {
		end := start + batchSize
		if end > len(messages) {
			end = len(messages)
		}
		batch := make([]msgItem, 0, end-start)
		for _, m := range messages[start:end] {
			batch = append(batch, msgItem{Role: m.Role, Content: m.Content})
		}
		env, status, err := c.call(ctx, http.MethodPost, path, nil, map[string]any{"messages": batch})
		if err != nil {
			return &AppendPartialError{Confirmed: start, Err: err}
		}
		if status != http.StatusOK || env.Status != "ok" {
			return &AppendPartialError{Confirmed: start, Err: c.apiFailure("append messages", status, env)}
		}
		var res struct {
			Added *int `json:"added"`
		}
		if len(env.Result) == 0 || json.Unmarshal(env.Result, &res) != nil || res.Added == nil || *res.Added != len(batch) {
			return &AppendPartialError{Confirmed: start, Err: errors.New("openviking: append batch acknowledgement missing or invalid added count")}
		}
	}
	return nil
}

type Message struct{ Role, Content string }

type AppendPartialError struct {
	Confirmed int
	Err       error
}

func (e *AppendPartialError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("openviking: partial append confirmed=%d: %v", e.Confirmed, e.Err)
	}
	return fmt.Sprintf("openviking: partial append confirmed=%d", e.Confirmed)
}

func (e *AppendPartialError) Unwrap() error { return e.Err }

type WriteReadbackError struct {
	URI string
	Err error
}

func (e *WriteReadbackError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("openviking: write readback failed for %s: %v", e.URI, e.Err)
	}
	return fmt.Sprintf("openviking: write readback failed for %s", e.URI)
}

func (e *WriteReadbackError) Unwrap() error { return e.Err }

type apiErrorInfo struct {
	Code    string          `json:"code"`
	Details json.RawMessage `json:"details"`
}

type apiEnvelope struct {
	Status string          `json:"status"`
	Result json.RawMessage `json:"result"`
	Error  *apiErrorInfo   `json:"error"`
	Meta   *struct {
		TimestampVersion *int64 `json:"timestamp_version"`
	} `json:"meta"`
}

var safeErrorCodeRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func (c *Client) apiFailure(op string, status int, env apiEnvelope) error {
	base := fmt.Sprintf("openviking: %s failed: HTTP %d", op, status)
	if env.Error != nil && safeErrorCodeRE.MatchString(env.Error.Code) {
		if c.apiKey == "" || !strings.Contains(env.Error.Code, c.apiKey) {
			return errors.New(base + " (" + env.Error.Code + ")")
		}
	}
	return errors.New(base)
}

func transportError(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("openviking: request deadline exceeded: %w", context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("openviking: request canceled: %w", context.Canceled)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Errorf("openviking: request deadline exceeded: %w", context.DeadlineExceeded)
	}
	return errors.New("openviking: transport error")
}

func (c *Client) call(ctx context.Context, method, path string, query url.Values, body any) (apiEnvelope, int, error) {
	var env apiEnvelope
	status, raw, err := c.do(ctx, method, path, query, body)
	if err != nil {
		return env, status, err
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &env)
	}
	return env, status, nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) (int, []byte, error) {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, errors.New("openviking: encode request body failed")
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return 0, nil, errors.New("openviking: build request failed")
	}
	req.Header.Set("X-API-Key", c.apiKey)
	if c.account != "" {
		req.Header.Set("X-OpenViking-Account", c.account)
	}
	if c.user != "" {
		req.Header.Set("X-OpenViking-User", c.user)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, nil, transportError(ctx, err)
	}
	return resp.StatusCode, raw, nil
}
