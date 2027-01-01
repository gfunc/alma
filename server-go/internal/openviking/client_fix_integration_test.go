package openviking_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

type forwardFunc func() (int, []byte)

func startForwardingProxy(t *testing.T, targetURL string, hook func(w http.ResponseWriter, r *http.Request, body []byte, forward forwardFunc) bool) *httptest.Server {
	t.Helper()
	hc := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forward := func() (int, []byte) {
			req, err := http.NewRequest(r.Method, targetURL+r.URL.RequestURI(), bytes.NewReader(reqBody))
			if err != nil {
				return http.StatusBadGateway, nil
			}
			if ct := r.Header.Get("Content-Type"); ct != "" {
				req.Header.Set("Content-Type", ct)
			}
			if k := r.Header.Get("X-API-Key"); k != "" {
				req.Header.Set("X-API-Key", k)
			}
			resp, err := hc.Do(req)
			if err != nil {
				return http.StatusBadGateway, []byte(`{"status":"error","error":{"code":"BAD_GATEWAY"}}`)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, b
		}
		if hook != nil && hook(w, r, reqBody, forward) {
			return
		}
		st, rb := forward()
		w.Header().Set("Content-Type", "application/json")
		if st == 0 {
			st = http.StatusBadGateway
		}
		w.WriteHeader(st)
		_, _ = w.Write(rb)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func proxyResponse(w http.ResponseWriter, st int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(st)
	_, _ = io.WriteString(w, body)
}

func newClientAt(t *testing.T, baseURL, key string) *openviking.Client {
	t.Helper()
	c, err := openviking.New(openviking.Config{BaseURL: baseURL, APIKey: key})
	if err != nil {
		t.Fatalf("openviking.New(%s): %v", baseURL, err)
	}
	return c
}

func readAttrsTags(t *testing.T, rawURL, key, uri string) map[string]string {
	t.Helper()
	st, body := rawCall(t, http.MethodGet, rawURL, key, "/api/v1/fs/attrs", url.Values{"uri": {uri}}, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/fs/attrs for %s returned HTTP %d (body keys %v)", uri, st, body)
	}
	res, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("fs/attrs result not object: %v", body["result"])
	}
	attrs, ok := res["attrs"].(map[string]any)
	if !ok {
		t.Fatalf("fs/attrs result.attrs not object: %v", res)
	}
	rawTags, ok := attrs["tags"].([]any)
	if !ok {
		t.Fatalf("fs/attrs attrs.tags not list: %v", attrs["tags"])
	}
	out := make(map[string]string, len(rawTags))
	for _, rt := range rawTags {
		s, ok := rt.(string)
		if !ok {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}

func TestLiveSetTagsMergePreservesUnrelatedTags(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	uri := p.ExplicitMemoryURI("b0tagmerge-" + randHex(4))
	token := "b0tagtok" + randHex(6)
	t.Cleanup(func() {
		cleanupDeleteFile(t, c, uri, false)
	})

	initialTags := []string{"source=alma", "project=p1", "durability=temporary"}
	if _, err := c.WriteFile(ctx, uri, "settags merge probe "+token, "replace", initialTags, true, nil); err != nil {
		t.Fatalf("WriteFile initial tags: %v", err)
	}
	got0 := readAttrsTags(t, rawURL, key, uri)
	if got0["source"] != "alma" || got0["project"] != "p1" || got0["durability"] != "temporary" {
		t.Fatalf("precondition initial tags = %v, want source=alma project=p1 durability=temporary", got0)
	}

	if err := c.SetTags(ctx, uri, []string{"durability=temporary"}); err != nil {
		t.Errorf("SetTags same-value durability failed: %v", err)
	}
	got1 := readAttrsTags(t, rawURL, key, uri)
	if got1["source"] != "alma" || got1["project"] != "p1" || got1["durability"] != "temporary" {
		t.Errorf("after SetTags([durability=temporary]) tags = %v, want source=alma project=p1 durability=temporary preserved", got1)
	}

	if err := c.SetTags(ctx, uri, []string{"durability=permanent"}); err != nil {
		t.Errorf("SetTags durability=permanent failed: %v", err)
	}
	got2 := readAttrsTags(t, rawURL, key, uri)
	if got2["source"] != "alma" || got2["project"] != "p1" || got2["durability"] != "permanent" || len(got2) != 3 {
		t.Errorf("after SetTags([durability=permanent]) tags = %v, want source=alma project=p1 durability=permanent (3 keys)", got2)
	}

	resSearch, serr := c.Search(ctx, openviking.SearchContextRequest{
		Mode: "list", Query: token, TargetURIs: []string{p.MemoriesRootURI()},
		Level: []int{2}, Tags: []string{"source=alma", "project=p1", "durability=permanent"}, Limit: 10,
	})
	if serr != nil {
		t.Errorf("Search by merged tags failed: %v", serr)
	} else {
		foundInSearch := false
		for _, e := range resSearch.Entries {
			if e.URI == uri {
				foundInSearch = true
			}
		}
		if !foundInSearch {
			t.Errorf("entry %s not found in Search with merged tags [source=alma project=p1 durability=permanent] (got %d entries)", uri, len(resSearch.Entries))
		}
	}

	for _, emptyIn := range [][]string{{}, nil} {
		if err := c.SetTags(ctx, uri, emptyIn); err != nil {
			t.Errorf("SetTags empty slice should be a nil no-op, got %v", err)
		}
		gotAfterEmpty := readAttrsTags(t, rawURL, key, uri)
		if gotAfterEmpty["source"] != "alma" || gotAfterEmpty["project"] != "p1" || gotAfterEmpty["durability"] != "permanent" || len(gotAfterEmpty) != 3 {
			t.Errorf("SetTags empty slice wiped or changed tags: %v, want unchanged 3 tags", gotAfterEmpty)
		}
	}
}

func createTestSession(t *testing.T, rawURL, key, sid string) {
	t.Helper()
	st, body := rawCall(t, http.MethodPost, rawURL, key, "/api/v1/sessions", nil, map[string]any{
		"session_id": sid,
		"auto_commit_policy": map[string]any{
			"message_count_threshold":     800,
			"pending_token_threshold":     900000,
			"idle_timeout_seconds":        1800,
			"min_commit_interval_seconds": 1200,
			"keep_recent_count":           0,
		},
	})
	if st != http.StatusOK {
		t.Fatalf("create session %s: HTTP %d body=%v", sid, st, body)
	}
	t.Cleanup(func() {
		cleanupSession(t, rawURL, key, sid)
	})
}

func sessionMessageCount(t *testing.T, rawURL, key, sid string) int {
	t.Helper()
	st, body := rawCall(t, http.MethodGet, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET session %s: HTTP %d", sid, st)
	}
	res, _ := body["result"].(map[string]any)
	return toInt(res["message_count"])
}

func rewriteResultField(t *testing.T, rb []byte, key string, val any, deleteKey bool) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rb, &m); err != nil {
		t.Fatalf("unmarshal forwarded response: %v", err)
	}
	res, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("forwarded response result not object: %s", string(rb))
	}
	if deleteKey {
		delete(res, key)
	} else {
		res[key] = val
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLiveAppendPartialErrorFaultProxyOverRealOV(t *testing.T) {
	_, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	msgs105 := make([]openviking.Message, 105)
	for i := range msgs105 {
		msgs105[i] = openviking.Message{Role: "user", Content: fmt.Sprintf("partial-batch-test-%d-%s", i, randHex(2))}
	}

	t.Run("second batch HTTP 502 over real OV", func(t *testing.T) {
		sid := "b0part502-" + randHex(8)
		createTestSession(t, rawURL, key, sid)
		var batchCalls atomic.Int32
		srv := startForwardingProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte, forward forwardFunc) bool {
			if strings.HasSuffix(r.URL.Path, "/messages/batch") {
				n := batchCalls.Add(1)
				if n == 2 {
					proxyResponse(w, http.StatusBadGateway, `{"status":"error","error":{"code":"INTERNAL","message":"proxy-fault-secret-marker"}}`)
					return true
				}
			}
			return false
		})
		pc := newClientAt(t, srv.URL, key)
		err := pc.AppendSessionMessages(ctx, sid, msgs105)
		var pe *openviking.AppendPartialError
		asOK := errors.As(err, &pe)
		confirmed := -1
		if asOK && pe != nil {
			confirmed = pe.Confirmed
		}
		serverCount := sessionMessageCount(t, rawURL, key, sid)
		leaked := err != nil && strings.Contains(err.Error(), "proxy-fault-secret-marker")
		if err == nil || !asOK || confirmed != 100 || serverCount != 100 || leaked {
			t.Fatalf("105 msgs with 2nd batch HTTP 502: err=%v asAppendPartial=%v confirmed=%d (want 100) real_ov_message_count=%d (want 100) leaked=%v",
				err, asOK, confirmed, serverCount, leaked)
		}
	})

	t.Run("second batch response missing added", func(t *testing.T) {
		sid := "b0partnoadd2-" + randHex(6)
		createTestSession(t, rawURL, key, sid)
		var batchCalls atomic.Int32
		srv := startForwardingProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte, forward forwardFunc) bool {
			if strings.HasSuffix(r.URL.Path, "/messages/batch") {
				n := batchCalls.Add(1)
				st, rb := forward()
				if n == 2 && st == http.StatusOK {
					rb = rewriteResultField(t, rb, "added", nil, true)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(st)
				_, _ = w.Write(rb)
				return true
			}
			return false
		})
		pc := newClientAt(t, srv.URL, key)
		err := pc.AppendSessionMessages(ctx, sid, msgs105)
		var pe *openviking.AppendPartialError
		asOK := errors.As(err, &pe)
		confirmed := -1
		if asOK && pe != nil {
			confirmed = pe.Confirmed
		}
		serverCount := sessionMessageCount(t, rawURL, key, sid)
		if err == nil || !asOK || confirmed != 100 || serverCount != 105 {
			t.Fatalf("2nd batch missing added: err=%v asAppendPartial=%v confirmed=%d (want 100 confirmed prior batches) real_ov_message_count=%d (want 105 actual stored)",
				err, asOK, confirmed, serverCount)
		}
	})

	t.Run("first batch ack variants rejected with Confirmed 0", func(t *testing.T) {
		variants := []struct {
			name   string
			mode   string
			value  any
			delete bool
		}{
			{"missing added", "rewrite", nil, true},
			{"null added", "rewrite", nil, false},
			{"wrong-type added string", "rewrite", "5", false},
			{"mismatched added count", "rewrite", 3, false},
			{"first batch 502 no forward", "http502", nil, false},
		}
		for _, v := range variants {
			t.Run(v.name, func(t *testing.T) {
				sid := "b0part1-" + randHex(8)
				createTestSession(t, rawURL, key, sid)
				srv := startForwardingProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte, forward forwardFunc) bool {
					if strings.HasSuffix(r.URL.Path, "/messages/batch") {
						if v.mode == "http502" {
							proxyResponse(w, http.StatusInternalServerError, `{"status":"error","error":{"code":"INTERNAL"}}`)
							return true
						}
						st, rb := forward()
						rb = rewriteResultField(t, rb, "added", v.value, v.delete)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(st)
						_, _ = w.Write(rb)
						return true
					}
					return false
				})
				pc := newClientAt(t, srv.URL, key)
				msgs := make([]openviking.Message, 5)
				copy(msgs, msgs105[:5])
				err := pc.AppendSessionMessages(ctx, sid, msgs)
				var pe *openviking.AppendPartialError
				asOK := errors.As(err, &pe)
				confirmed := -1
				if asOK && pe != nil {
					confirmed = pe.Confirmed
				}
				if err == nil || !asOK || confirmed != 0 {
					t.Fatalf("variant %s: err=%v asAppendPartial=%v confirmed=%d, want non-nil error, *AppendPartialError, Confirmed=0 (err was %v)",
						v.name, err, asOK, confirmed, err)
				}
			})
		}
	})
}

func TestLiveWriteReadbackErrorFaultProxyOverRealOV(t *testing.T) {
	realC, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := realC.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}

	t.Run("readback 404 after acknowledged write", func(t *testing.T) {
		uri := p.ExplicitMemoryURI("b0wrb404-" + randHex(4))
		content := "written to real OV before readback 404 " + randHex(4)
		t.Cleanup(func() {
			cleanupDeleteFile(t, realC, uri, false)
		})
		srv := startForwardingProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte, forward forwardFunc) bool {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/content/read" {
				proxyResponse(w, http.StatusNotFound, `{"status":"error","result":null,"error":{"code":"NOT_FOUND"}}`)
				return true
			}
			return false
		})
		pc := newClientAt(t, srv.URL, key)
		fc, err := pc.WriteFile(ctx, uri, content, "replace", nil, true, nil)
		var wre *openviking.WriteReadbackError
		asOK := errors.As(err, &wre)
		wreURIOK := asOK && wre != nil && wre.URI == uri
		unwrapOK := asOK && wre != nil && errors.Unwrap(wre) != nil

		st, body := rawCall(t, http.MethodGet, rawURL, key, "/api/v1/content/read", url.Values{"uri": {uri}}, nil)
		onRealServer := st == http.StatusOK && body["result"] == content
		if err == nil || !asOK || !wreURIOK || !unwrapOK || !onRealServer {
			t.Fatalf("WriteFile with readback 404: err=%v asWriteReadback=%v uriMatch=%v unwrapNonNil=%v file_on_real_ov=%v returnedFC=%+v",
				err, asOK, wreURIOK, unwrapOK, onRealServer, fc)
		}
	})

	t.Run("readback HTTP 500 echoing API key in code", func(t *testing.T) {
		uri := p.ExplicitMemoryURI("b0wrb500-" + randHex(4))
		content := "written to real OV before readback 500 " + randHex(4)
		t.Cleanup(func() {
			cleanupDeleteFile(t, realC, uri, false)
		})
		srv := startForwardingProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte, forward forwardFunc) bool {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/content/read" {
				proxyResponse(w, http.StatusInternalServerError, fmt.Sprintf(`{"status":"error","error":{"code":%q,"message":"%s"}}`, key, key))
				return true
			}
			return false
		})
		pc := newClientAt(t, srv.URL, key)
		_, err := pc.WriteFile(ctx, uri, content, "replace", nil, true, nil)
		var wre *openviking.WriteReadbackError
		asOK := errors.As(err, &wre)
		wreURIOK := asOK && wre != nil && wre.URI == uri
		leaked := err != nil && strings.Contains(err.Error(), key)

		st, body := rawCall(t, http.MethodGet, rawURL, key, "/api/v1/content/read", url.Values{"uri": {uri}}, nil)
		onRealServer := st == http.StatusOK && body["result"] == content
		if err == nil || !asOK || !wreURIOK || leaked || !onRealServer {
			t.Fatalf("WriteFile with readback 500: err=%v asWriteReadback=%v uriMatch=%v leakedKey=%v file_on_real_ov=%v",
				err, asOK, wreURIOK, leaked, onRealServer)
		}
	})
}

func TestLiveSearchModeParameterHygiene(t *testing.T) {
	_, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	id, err := newClientAt(t, rawURL, key).Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}

	var mu sync.Mutex
	var bodies []map[string]any
	srv := startForwardingProxy(t, rawURL, func(w http.ResponseWriter, r *http.Request, body []byte, forward forwardFunc) bool {
		if r.URL.Path == "/api/v1/search/search" {
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil {
				t.Errorf("proxy received non-JSON search body: %v", err)
			}
			mu.Lock()
			bodies = append(bodies, m)
			mu.Unlock()
		}
		return false
	})
	pc := newClientAt(t, srv.URL, key)

	_, err = pc.Search(ctx, openviking.SearchContextRequest{
		Mode:           "list",
		Query:          "mode hygiene probe",
		TargetURIs:     []string{p.MemoriesRootURI()},
		Level:          []int{2},
		Limit:          5,
		MaxTokens:      500,
		QueryExpansion: "off",
		ExcludeURIs:    []string{p.PeersRootURI()},
		Purpose:        "chat",
		Quotas:         map[string]int{"preferences": 1},
		PeerScope:      "actor",
	})
	if err != nil {
		t.Fatalf("list Search with mixed-mode fields must succeed on real OV: %v", err)
	}

	_, err = pc.Search(ctx, openviking.SearchContextRequest{
		Mode:           "context",
		Query:          "mode hygiene probe",
		Level:          []int{2},
		ExcludeURIs:    []string{p.PeersRootURI()},
		MaxTokens:      1600,
		QueryExpansion: "off",
		Purpose:        "chat",
		Quotas:         map[string]int{"preferences": 1},
		PeerScope:      "actor",
		Limit:          5,
	})
	if err != nil {
		t.Fatalf("context Search with Level set must succeed on real OV without sending level: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("recorded %d search request bodies, want 2", len(bodies))
	}
	listBody := bodies[0]
	lv, hasLevel := listBody["level"].([]any)
	if !hasLevel || len(lv) != 1 || toInt(lv[0]) != 2 {
		t.Fatalf("list request body level = %v, want [2] (body=%v)", listBody["level"], listBody)
	}
	for _, k := range []string{"max_tokens", "exclude_uris", "query_expansion", "purpose", "quotas", "peer_scope"} {
		if _, present := listBody[k]; present {
			t.Errorf("list request body contains context-only field %q: %v", k, listBody)
		}
	}
	if _, present := listBody["target_uri"]; !present {
		t.Errorf("list request body missing target_uri: %v", listBody)
	}

	ctxBody := bodies[1]
	for _, k := range []string{"level", "target_uri"} {
		if _, present := ctxBody[k]; present {
			t.Errorf("context request body contains list-only field %q: %v", k, ctxBody)
		}
	}
	for _, k := range []string{"exclude_uris", "max_tokens", "query_expansion", "peer_scope"} {
		if _, present := ctxBody[k]; !present {
			t.Errorf("context request body missing context field %q: %v", k, ctxBody)
		}
	}
}
