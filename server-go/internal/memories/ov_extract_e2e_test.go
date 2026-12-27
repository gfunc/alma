package memories

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

func ovListAllURIs(ctx context.Context, rawURL, key, root string) (map[string]bool, error) {
	q := url.Values{}
	q.Set("uri", root)
	q.Set("recursive", "true")
	q.Set("simple", "true")
	st, body, err := ovRawHTTP(ctx, http.MethodGet, rawURL, key, "/api/v1/fs/ls", q, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, fmt.Errorf("fs/ls %s: status=%d body=%v", root, st, body)
	}
	out := map[string]bool{}
	switch r := body["result"].(type) {
	case []any:
		for _, v := range r {
			if s, ok := v.(string); ok {
				out[s] = true
			}
		}
	case map[string]any:
		for _, k := range []string{"entries", "items", "uris"} {
			if arr, ok := r[k].([]any); ok {
				for _, v := range arr {
					if m, ok := v.(map[string]any); ok {
						if u, ok := m["uri"].(string); ok {
							out[u] = true
						}
					} else if s, ok := v.(string); ok {
						out[s] = true
					}
				}
			}
		}
	}
	return out, nil
}

func ovListSessionCommitTasks(ctx context.Context, rawURL, key string) ([]map[string]any, error) {
	q := url.Values{}
	q.Set("task_type", "session_commit")
	q.Set("limit", "50")
	st, body, err := ovRawHTTP(ctx, http.MethodGet, rawURL, key, "/api/v1/tasks", q, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, fmt.Errorf("list tasks status=%d body=%v", st, body)
	}
	var tasks []map[string]any
	if arr, ok := body["result"].([]any); ok {
		for _, v := range arr {
			if m, ok := v.(map[string]any); ok {
				tasks = append(tasks, m)
			}
		}
	}
	return tasks, nil
}

func ovTaskBelongsToSession(tk map[string]any, sid string) bool {
	if rid, ok := tk["resource_id"].(string); ok && rid == sid {
		return true
	}
	if res, ok := tk["result"].(map[string]any); ok {
		if rsid, ok := res["session_id"].(string); ok && rsid == sid {
			return true
		}
	}
	return false
}

func ovGetTask(ctx context.Context, rawURL, key, taskID string) (map[string]any, error) {
	st, body, err := ovRawHTTP(ctx, http.MethodGet, rawURL, key, "/api/v1/tasks/"+url.PathEscape(taskID), nil, nil)
	if err != nil || st != http.StatusOK {
		return nil, fmt.Errorf("get task %s status=%d err=%v", taskID, st, err)
	}
	if m, ok := body["result"].(map[string]any); ok {
		return m, nil
	}
	return body, nil
}

func TestOVExtractE2ERealVLMSessionCommit(t *testing.T) {
	if os.Getenv("OV_EXTRACT_E2E") != "1" {
		t.Skip("set OV_EXTRACT_E2E=1 to run real VLM session extraction e2e test")
	}

	maxAttempts := 2
	if v := os.Getenv("OV_EXTRACT_E2E_RETRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			maxAttempts = n + 1
		}
	}
	timeoutS := 1500
	if v := os.Getenv("OV_EXTRACT_E2E_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 60 {
			timeoutS = n
		}
	}

	c, rawURL, key, paths := liveOVTestEnv(t)
	var errs []string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err := runOVExtractE2EOnce(t, c, rawURL, key, paths, timeoutS, attempt)
		if err == nil {
			t.Logf("OV_EXTRACT_E2E attempt %d succeeded", attempt)
			return
		}
		errs = append(errs, fmt.Sprintf("attempt %d: %v", attempt, err))
		t.Logf("OV_EXTRACT_E2E attempt %d failed: %v", attempt, err)
	}
	t.Fatalf("OV_EXTRACT_E2E upstream/external failure after %d attempt(s), NOT passed:\n%s", len(errs), strings.Join(errs, "\n"))
}

func runOVExtractE2EOnce(t *testing.T, c *openviking.Client, rawURL, key string, paths memscope.Paths, timeoutS int, attempt int) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutS)*time.Second)
	defer cancel()

	rootURI := paths.MemoriesRootURI()
	beforeURIs, err := ovListAllURIs(ctx, rawURL, key, rootURI)
	if err != nil {
		return fmt.Errorf("initial fs/ls: %w", err)
	}

	botID := fmt.Sprintf("botExtractE2E%d", attempt)
	threadID := "thread-extract-e2e-" + ovRandHex(4)
	sid := paths.SessionID(botID, threadID)
	codename := "AmberBolt" + ovRandHex(4)
	factUser := fmt.Sprintf("请记住我的测试机器狗档案：代号 %s，毛色是纯铜橘色，最爱吃薄荷味的测试饼干。", codename)
	factAsst := fmt.Sprintf("已记下：测试机器狗代号 %s，毛色为纯铜橘色，专属食物是薄荷味测试饼干。", codename)

	cleanup := func() error {
		cctx, ccancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer ccancel()
		var cerrs []string
		afterURIs, lerr := ovListAllURIs(cctx, rawURL, key, rootURI)
		if lerr != nil {
			cerrs = append(cerrs, fmt.Sprintf("cleanup ls: %v", lerr))
		}
		candidates := map[string]bool{}
		for u := range afterURIs {
			if !beforeURIs[u] && strings.HasSuffix(u, ".md") && !strings.HasSuffix(u, ".overview.md") && !strings.HasSuffix(u, ".abstract.md") {
				candidates[u] = true
			}
		}
		sr, serr := c.Search(cctx, openviking.SearchContextRequest{
			Mode: "list", ContextType: "memory", Query: codename, QueryExpansion: "off",
			Limit: 20, MaxTokens: 4000, TargetURIs: []string{rootURI},
		})
		if serr != nil {
			cerrs = append(cerrs, fmt.Sprintf("cleanup search: %v", serr))
		} else {
			for _, e := range sr.Entries {
				if strings.HasSuffix(e.URI, ".md") {
					candidates[e.URI] = true
				}
			}
		}
		for u := range candidates {
			if strings.HasSuffix(u, ".overview.md") || strings.HasSuffix(u, ".abstract.md") {
				continue
			}
			fc, ok, rerr := c.ReadFile(cctx, u)
			if rerr != nil {
				cerrs = append(cerrs, fmt.Sprintf("cleanup read %s: err=%v", u, rerr))
				continue
			}
			if !ok {
				continue
			}
			if !strings.Contains(fc.Content, codename) {
				continue
			}
			if err := c.DeleteFile(cctx, u, false); err != nil {
				cerrs = append(cerrs, fmt.Sprintf("cleanup delete %s: %v", u, err))
			}
		}
		st, _, derr := ovRawHTTP(cctx, http.MethodDelete, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
		if derr != nil || (st != http.StatusOK && st != http.StatusNotFound) {
			cerrs = append(cerrs, fmt.Sprintf("cleanup session delete %s: status=%d err=%v", sid, st, derr))
		}
		if len(cerrs) > 0 {
			return fmt.Errorf("%s", strings.Join(cerrs, "; "))
		}
		return nil
	}

	didClean := false
	defer func() {
		if !didClean {
			if err := cleanup(); err != nil {
				t.Errorf("deferred cleanup failed: %v", err)
			}
		}
	}()

	pol := OpenVikingCommitPolicy{
		MessageCountThreshold:    2,
		PendingTokenThreshold:    500000,
		IdleTimeoutSeconds:       3600,
		MinCommitIntervalSeconds: 0,
		KeepRecentCount:          0,
	}
	if err := c.EnsureSessionPolicy(ctx, sid, pol.Map()); err != nil {
		return fmt.Errorf("EnsureSessionPolicy: %w", err)
	}

	s, db, _, _, _ := ovNewTestService(t, rawURL, key, func(m map[string]any) {
		ov := m["openviking"].(map[string]any)
		ov["commitPolicy"] = map[string]any{
			"messageCountThreshold":    float64(2),
			"pendingTokenThreshold":    float64(500000),
			"idleTimeoutSeconds":       float64(3600),
			"minCommitIntervalSeconds": float64(0),
			"keepRecentCount":          float64(0),
		}
	}, ovServiceOpts{})
	s.ThreadBot = func(context.Context, string) (string, string) { return botID, "" }

	msgs := []TurnMessage{
		ovTurnMsg("u1", "user", ovTextPart(factUser)),
		ovTurnMsg("a1", "assistant", ovTextPart(factAsst)),
	}
	in := ovTurnInput(threadID, "a1", msgs)
	if _, err := s.AfterTurn(ctx, in); err != nil {
		return fmt.Errorf("AfterTurn: %w", err)
	}
	if _, err := s.AfterTurn(ctx, in); err != nil {
		return fmt.Errorf("duplicate AfterTurn: %w", err)
	}
	var rc int
	if err := db.QueryRow(`SELECT count(*) FROM openviking_v2_receipts WHERE session_id = ?`, sid).Scan(&rc); err != nil || rc != 2 {
		return fmt.Errorf("receipt count after duplicate AfterTurn = %d (err=%v), want 2", rc, err)
	}
	if info, found, err := c.SessionInfo(ctx, sid); err != nil || !found || info.TotalMessageCount > 2 {
		return fmt.Errorf("session active message count after duplicate AfterTurn = %+v (found=%v err=%v), want <= 2 active (rest archived)", info, found, err)
	}
	var localMem int
	if err := db.QueryRow(`SELECT count(*) FROM memories`).Scan(&localMem); err != nil || localMem != 0 {
		return fmt.Errorf("local SQLite memories count = %d (err=%v), want 0", localMem, err)
	}

	var taskID string
	appearDeadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(appearDeadline) {
		tasks, err := ovListSessionCommitTasks(ctx, rawURL, key)
		if err != nil {
			return fmt.Errorf("list session commit tasks: %w", err)
		}
		for _, tk := range tasks {
			if ovTaskBelongsToSession(tk, sid) {
				if id, ok := tk["task_id"].(string); ok && id != "" {
					taskID = id
					break
				}
			}
		}
		if taskID != "" {
			break
		}
		time.Sleep(3 * time.Second)
	}

	if taskID == "" {
		q := url.Values{}
		q.Set("task_type", "session_commit")
		q.Set("status", "running")
		st, body, err := ovRawHTTP(ctx, http.MethodGet, rawURL, key, "/api/v1/tasks", q, nil)
		if err != nil || st != http.StatusOK {
			return fmt.Errorf("check running tasks before manual commit: status=%d err=%v", st, err)
		}
		if arr, ok := body["result"].([]any); ok && len(arr) > 0 {
			return fmt.Errorf("commit queue has %d running tasks and auto-commit did not start for session", len(arr))
		}
		st, body, err = ovRawHTTP(ctx, http.MethodPost, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid)+"/commit", nil, map[string]any{})
		if err != nil || st != http.StatusOK {
			return fmt.Errorf("manual commit fallback: status=%d body=%v err=%v", st, body, err)
		}
		if res, ok := body["result"].(map[string]any); ok {
			taskID, _ = res["task_id"].(string)
		}
		if taskID == "" {
			taskID, _ = body["task_id"].(string)
		}
		if taskID == "" {
			return fmt.Errorf("manual commit fallback returned no task_id: %v", body)
		}
		t.Logf("fallback manual commit used (spec-sanctioned after clean queue check), task_id=%s", taskID)
	} else {
		t.Logf("auto-commit task accepted, task_id=%s", taskID)
	}

	terminal := ""
	lastErr := ""
	for time.Now().Before(ctxDeadline(ctx)) {
		tk, err := ovGetTask(ctx, rawURL, key, taskID)
		if err != nil {
			time.Sleep(5 * time.Second)
			continue
		}
		st, _ := tk["status"].(string)
		switch st {
		case "completed":
			terminal = st
		case "failed", "cancelled":
			terminal = st
			lastErr = fmt.Sprint(tk["error"])
			if res, ok := tk["result"].(map[string]any); ok && lastErr == "<nil>" {
				lastErr = fmt.Sprint(res)
			}
		}
		if terminal != "" {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if terminal != "completed" {
		return fmt.Errorf("session_commit task %s terminal=%q error=%s (upstream VLM failure or timeout)", taskID, terminal, lastErr)
	}

	searchDeadline := time.Now().Add(180 * time.Second)
	var hitURI, hitContent string
	for time.Now().Before(searchDeadline) {
		sr, err := c.Search(ctx, openviking.SearchContextRequest{
			Mode: "context", ContextType: "memory",
			Query: "George 测试机器狗 代号 毛色 纯铜橘 薄荷饼干", QueryExpansion: "off",
			Limit: 10, MaxTokens: 2000,
		})
		if err != nil {
			return fmt.Errorf("semantic context search returned error: %w", err)
		}
		checked := 0
		for _, e := range sr.Entries {
			if !strings.HasSuffix(e.URI, ".md") || strings.HasSuffix(e.URI, ".overview.md") || strings.HasSuffix(e.URI, ".abstract.md") {
				continue
			}
			if checked >= 10 {
				break
			}
			checked++
			fc, ok, rerr := c.ReadFile(ctx, e.URI)
			if rerr != nil {
				return fmt.Errorf("ReadFile candidate %s failed: %w", e.URI, rerr)
			}
			if ok && strings.Contains(fc.Content, codename) {
				hitURI, hitContent = e.URI, fc.Content
				break
			}
		}
		if hitURI != "" {
			break
		}
		time.Sleep(8 * time.Second)
	}
	if hitURI == "" {
		return fmt.Errorf("extracted memory containing codename %s not found in semantic search within 180s after task completed", codename)
	}
	t.Logf("semantic hit verified via ReadFile uri=%s content_head=%q", hitURI, hitContent[:min(160, len(hitContent))])

	if err := cleanup(); err != nil {
		return fmt.Errorf("explicit cleanup: %w", err)
	}
	didClean = true

	residueDeadline := time.Now().Add(60 * time.Second)
	for {
		sr, err := c.Search(ctx, openviking.SearchContextRequest{
			Mode: "list", ContextType: "memory", Query: codename, QueryExpansion: "off",
			Limit: 20, MaxTokens: 4000, TargetURIs: []string{rootURI},
		})
		if err != nil {
			return fmt.Errorf("post-cleanup verification search failed: %w", err)
		}
		residue := 0
		for _, e := range sr.Entries {
			if strings.Contains(e.Text, codename) || strings.Contains(e.URI, codename) {
				residue++
			}
		}
		if residue == 0 {
			break
		}
		if time.Now().After(residueDeadline) {
			return fmt.Errorf("after cleanup %d search entries still reference codename %s", residue, codename)
		}
		time.Sleep(5 * time.Second)
	}
	_, found, serr := c.SessionInfo(ctx, sid)
	if serr != nil {
		return fmt.Errorf("post-cleanup SessionInfo failed: %w", serr)
	}
	if found {
		return fmt.Errorf("session %s still present after cleanup", sid)
	}
	return nil
}

func ctxDeadline(ctx context.Context) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d
	}
	return time.Now().Add(15 * time.Minute)
}
