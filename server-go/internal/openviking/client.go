// Package openviking is Alma's typed HTTP client for OpenViking.
package openviking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	BaseURL    string
	APIKey     string
	Account    string
	User       string
	HTTPClient *http.Client // nil -> internal client without redirects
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
	if req.QueryExpansion != "" {
		payload["query_expansion"] = req.QueryExpansion
	}
	if req.Limit > 0 {
		payload["limit"] = req.Limit
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if len(req.Level) > 0 {
		payload["level"] = req.Level
	}
	if len(req.ExcludeURIs) > 0 {
		payload["exclude_uris"] = req.ExcludeURIs
	}
	if req.Mode == "list" && len(req.TargetURIs) > 0 {
		payload["target_uri"] = req.TargetURIs
	}
	if req.Purpose != "" {
		payload["purpose"] = req.Purpose
	}
	if len(req.Quotas) > 0 {
		payload["quotas"] = req.Quotas
	}
	if len(req.Tags) > 0 {
		payload["tags"] = req.Tags
	}
	if req.PeerScope != "" && req.Mode == "context" {
		payload["peer_scope"] = req.PeerScope
	}

	env, status, err := c.call(ctx, http.MethodPost, "/api/v1/search/search", nil, payload)
	if err != nil {
		return SearchResult{}, err
	}
	if status != http.StatusOK || env.Status != "ok" {
		return SearchResult{}, apiFailure(http.MethodPost, "/api/v1/search/search", status, env)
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
	if status == http.StatusNotFound || (env.Error != nil && env.Error.Code == "NOT_FOUND" && env.Status != "ok") {
		return FileContent{}, false, nil
	}
	if status != http.StatusOK || env.Status != "ok" {
		return FileContent{}, false, apiFailure(http.MethodGet, "/api/v1/content/read", status, env)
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
		return FileContent{}, apiFailure(http.MethodPost, "/api/v1/content/write", status, env)
	}
	fc, found, rerr := c.ReadFile(ctx, uri)
	if rerr != nil {
		return FileContent{URI: uri}, rerr
	}
	if found {
		return fc, nil
	}
	return FileContent{URI: uri, Content: content}, nil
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

func (c *Client) SetTags(ctx context.Context, uri string, tags []string) error {
	if tags == nil {
		tags = []string{}
	}
	env, status, err := c.call(ctx, http.MethodPost, "/api/v1/content/set_tags", nil, map[string]any{
		"uri": uri, "tags": tags, "mode": "replace", "recursive": false,
	})
	if err != nil {
		return err
	}
	if status != http.StatusOK || env.Status != "ok" {
		return apiFailure(http.MethodPost, "/api/v1/content/set_tags", status, env)
	}
	return nil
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
		return apiFailure(http.MethodDelete, "/api/v1/fs", status, env)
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
		return apiFailure(http.MethodPost, "/api/v1/sessions", status, env)
	}
	patchPath := "/api/v1/sessions/" + url.PathEscape(sessionID) + "/config"
	env2, status2, err2 := c.call(ctx, http.MethodPatch, patchPath, nil, map[string]any{
		"auto_commit_policy": policy,
	})
	if err2 != nil {
		return err2
	}
	if status2 != http.StatusOK || env2.Status != "ok" {
		return apiFailure(http.MethodPatch, patchPath, status2, env2)
	}
	return nil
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
			return err
		}
		if status != http.StatusOK || env.Status != "ok" {
			return apiFailure(http.MethodPost, path, status, env)
		}
		var res struct {
			Added *int `json:"added"`
		}
		if len(env.Result) > 0 {
			_ = json.Unmarshal(env.Result, &res)
		}
		if res.Added != nil && *res.Added != len(batch) {
			return fmt.Errorf("openviking: batch append acknowledged %d messages, sent %d", *res.Added, len(batch))
		}
	}
	return nil
}

type Message struct{ Role, Content string }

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

func apiFailure(method, path string, status int, env apiEnvelope) error {
	if env.Error != nil && env.Error.Code != "" {
		return fmt.Errorf("openviking: %s %s failed: HTTP %d (%s)", method, path, status, env.Error.Code)
	}
	return fmt.Errorf("openviking: %s %s failed: HTTP %d", method, path, status)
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
		var ue *url.Error
		if errors.As(err, &ue) {
			return 0, nil, &url.Error{Op: ue.Op, URL: path, Err: ue.Err}
		}
		return 0, nil, errors.New("openviking: request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, nil, errors.New("openviking: read response failed")
	}
	return resp.StatusCode, raw, nil
}
