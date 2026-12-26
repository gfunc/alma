package openviking_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func liveClient(t *testing.T) (*openviking.Client, string, string) {
	t.Helper()
	envFile := os.Getenv("ALMA_TEST_OV_ENV_FILE")
	rawURL := os.Getenv("ALMA_TEST_OV_URL")
	if rawURL == "" {
		rawURL = os.Getenv("ALMA_TEST_OPENVIKING_URL")
	}
	key := os.Getenv("ALMA_TEST_OV_API_KEY")
	if envFile == "" && rawURL == "" && key == "" {
		t.Skip("set ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY (or ALMA_TEST_OV_ENV_FILE) from scripts/ov-test-docker.sh to run real OV integration tests")
	}
	if envFile != "" {
		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatalf("ALMA_TEST_OV_ENV_FILE %q cannot be read: %v", envFile, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			switch k {
			case "ALMA_TEST_OV_URL":
				if rawURL == "" {
					rawURL = v
				}
			case "ALMA_TEST_OV_API_KEY":
				if key == "" {
					key = v
				}
			}
		}
	}
	if rawURL == "" || key == "" {
		t.Fatalf("incomplete OpenViking test configuration: ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY are both required when OV test env vars are set")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		t.Fatalf("invalid ALMA_TEST_OV_URL %q: %v", rawURL, err)
	}
	portStr := u.Port()
	if portStr == "" {
		t.Fatalf("refusing OpenViking test URL without explicit port: %s", rawURL)
	}
	portNum, perr := strconv.Atoi(portStr)
	if perr != nil || portNum < 1024 || portNum > 65535 || portNum == 1933 {
		t.Fatalf("refusing unsafe OpenViking test port %q (must be numeric 1024..65535 and not production port 1933)", portStr)
	}
	c, err := openviking.New(openviking.Config{BaseURL: rawURL, APIKey: key})
	if err != nil {
		t.Fatalf("openviking.New: %v", err)
	}
	return c, strings.TrimRight(rawURL, "/"), key
}

func rawCall(t *testing.T, method, rawURL, key, path string, query url.Values, body any) (int, map[string]any) {
	t.Helper()
	u := rawURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-API-Key", key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("raw call %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	bb, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var out map[string]any
	if len(bb) > 0 {
		_ = json.Unmarshal(bb, &out)
	}
	return resp.StatusCode, out
}

func toInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	default:
		return -1
	}
}

func writeRetry(t *testing.T, c *openviking.Client, uri, content, mode string, tags []string, vectorsOnly bool, expected *int64) openviking.FileContent {
	t.Helper()
	ctx := context.Background()
	var lastErr error
	for i := 0; i < 20; i++ {
		fc, err := c.WriteFile(ctx, uri, content, mode, tags, vectorsOnly, expected)
		if err == nil {
			return fc
		}
		var vc *openviking.VersionConflictError
		if expected == nil && errors.As(err, &vc) {
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		t.Fatalf("WriteFile(%s, mode=%s): %v", uri, mode, err)
	}
	t.Fatalf("WriteFile(%s) kept conflicting after retries: %v", uri, lastErr)
	return openviking.FileContent{}
}

func assertStat404(t *testing.T, c *openviking.Client, rawURL, key, uri string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, _ := rawCall(t, http.MethodGet, rawURL, key, "/api/v1/fs/stat", url.Values{"uri": {uri}}, nil)
	if st != http.StatusNotFound {
		t.Errorf("expected fs/stat 404 after cleanup for %s, got HTTP %d", uri, st)
	}
	fc, found, err := c.ReadFile(ctx, uri)
	if err == nil && found {
		t.Errorf("expected ReadFile found=false after cleanup for %s, got fc=%+v", uri, fc)
	}
}

func cleanupDeleteFile(t *testing.T, c *openviking.Client, uri string, recursive bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.DeleteFile(ctx, uri, recursive); err != nil {
		t.Errorf("cleanup DeleteFile(%s, recursive=%v) failed: %v", uri, recursive, err)
	}
}

func cleanupSession(t *testing.T, rawURL, key, sid string) {
	t.Helper()
	st, _ := rawCall(t, http.MethodDelete, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
	if st < 200 || st >= 300 {
		t.Errorf("cleanup DELETE session %s returned HTTP %d, want 2xx", sid, st)
		return
	}
	st, _ = rawCall(t, http.MethodGet, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
	if st != http.StatusNotFound {
		t.Errorf("session %s not cleaned up: GET status=%d, want 404", sid, st)
	}
}

func TestLiveIdentityAndUserScope(t *testing.T) {
	c, _, _ := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil || id.AccountID == "" || id.UserID == "" {
		t.Fatalf("Identity expected non-empty account/user from real OV, got %+v err=%v", id, err)
	}
	if wantAcct := os.Getenv("ALMA_TEST_OV_ACCOUNT"); wantAcct != "" && id.AccountID != wantAcct {
		t.Fatalf("Identity AccountID = %q, want %q", id.AccountID, wantAcct)
	}
	if wantUser := os.Getenv("ALMA_TEST_OV_USER"); wantUser != "" && id.UserID != wantUser {
		t.Fatalf("Identity UserID = %q, want %q", id.UserID, wantUser)
	}
	t.Logf("Identity account_id=%s user_id=%s", id.AccountID, id.UserID)

	p := memscope.Paths{UserID: id.UserID}
	uri := p.ExplicitMemoryURI("b0ident-" + randHex(4))
	t.Cleanup(func() {
		cleanupDeleteFile(t, c, uri, false)
	})
	if !strings.HasPrefix(uri, "viking://user/"+id.UserID+"/memories/alma-explicit/") {
		t.Fatalf("explicit URI %q not under user %q memories", uri, id.UserID)
	}
	content := "identity scope memory " + randHex(4)
	if _, err := c.WriteFile(ctx, uri, content, "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatalf("WriteFile explicit memory under Identity UserID: %v", err)
	}
	fc, found, err := c.ReadFile(ctx, uri)
	if err != nil || !found || fc.Content != content {
		t.Fatalf("ReadFile after WriteFile = (%+v, %v, %v), want content %q", fc, found, err, content)
	}
	if err := c.DeleteFile(ctx, uri, false); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, found, err := c.ReadFile(ctx, uri); err != nil || found {
		t.Fatalf("ReadFile after DeleteFile found=%v err=%v, want found=false err=nil", found, err)
	}
}

func TestLiveWriteAppendAndVersionConflict(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	scope := memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: "/tmp/b0-ov-test-" + randHex(6)}
	rootURI, err := p.ArchiveFileURI(scope, "MEMORY.md")
	if err != nil {
		t.Fatalf("ArchiveFileURI: %v", err)
	}
	scopeRoot := strings.TrimSuffix(rootURI, "/MEMORY.md")
	t.Cleanup(func() {
		cleanupDeleteFile(t, c, scopeRoot, true)
		assertStat404(t, c, rawURL, key, scopeRoot)
	})

	uri := rootURI
	w1 := writeRetry(t, c, uri, "line1\n", "replace", []string{"source=alma"}, true, nil)
	if w1.URI != uri || w1.Content != "line1\n" || w1.TimestampVersion <= 0 {
		t.Fatalf("WriteFile replace result = %+v, want URI=%q Content=%q TimestampVersion>0", w1, uri, "line1\n")
	}
	w2 := writeRetry(t, c, uri, "line2\n", "append", nil, true, nil)
	fc, found, err := c.ReadFile(ctx, uri)
	if err != nil || !found || fc.Content != "line1\nline2\n" {
		t.Fatalf("resources append not byte-preserved: fc=%+v found=%v err=%v, want %q", fc, found, err, "line1\nline2\n")
	}
	if w2.TimestampVersion <= 0 {
		t.Fatalf("append WriteFile TimestampVersion = %d, want >0", w2.TimestampVersion)
	}

	vctx, vcancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer vcancel()
	wv := writeRetry(t, c, uri, "version-a\n", "replace", nil, true, nil)
	verA := wv.TimestampVersion
	wv2, err := c.WriteFile(vctx, uri, "version-b\n", "replace", nil, true, &verA)
	if err != nil {
		t.Fatalf("WriteFile with correct expectedVersion failed: %v", err)
	}
	if wv2.TimestampVersion == 0 {
		t.Fatalf("WriteFile with expectedVersion returned TimestampVersion=0, want real version")
	}
	_, err = c.WriteFile(vctx, uri, "version-c-stale\n", "replace", nil, true, &verA)
	var vc *openviking.VersionConflictError
	if err == nil || !errors.As(err, &vc) {
		t.Fatalf("WriteFile with stale expectedVersion error = %v, want *VersionConflictError via errors.As", err)
	} else {
		if vc.Expected != verA {
			t.Fatalf("VersionConflictError.Expected = %d, want %d", vc.Expected, verA)
		}
		if vc.Actual <= verA {
			t.Fatalf("VersionConflictError.Actual = %d, want > expected %d", vc.Actual, verA)
		}
	}
	after, found, err := c.ReadFile(vctx, uri)
	if err != nil || !found || after.Content != "version-b\n" {
		t.Fatalf("stale 409 write modified file: content=%q found=%v err=%v", after.Content, found, err)
	}

	missingURI, _ := p.ArchiveFileURI(scope, "memory/2026-12-26.md")
	staleMissing := int64(999999)
	_, err = c.WriteFile(vctx, missingURI, "x", "replace", nil, true, &staleMissing)
	if !errors.As(err, &vc) {
		t.Fatalf("WriteFile expectedVersion on missing file error = %v, want *VersionConflictError", err)
	}
}

func TestLiveWriteSemanticModeWritesExactBytes(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	scope := memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: "/tmp/b0-sem-" + randHex(6)}
	uri, err := p.ArchiveFileURI(scope, "memory/2026-12-25.md")
	if err != nil {
		t.Fatalf("ArchiveFileURI: %v", err)
	}
	scopeRoot := strings.TrimSuffix(uri, "/memory/2026-12-25.md")
	t.Cleanup(func() {
		cleanupDeleteFile(t, c, scopeRoot, true)
		assertStat404(t, c, rawURL, key, scopeRoot)
	})

	tok := "b0sem" + randHex(8)
	content := "semantic mode exact daily note " + tok + "\n"
	start := time.Now()
	w, err := c.WriteFile(ctx, uri, content, "replace", []string{"source=alma"}, false, nil)
	if err != nil {
		t.Fatalf("WriteFile vectorsOnly=false: %v", err)
	}
	if w.TimestampVersion <= 0 {
		t.Fatalf("WriteFile vectorsOnly=false TimestampVersion=%d, want >0", w.TimestampVersion)
	}
	fc, found, err := c.ReadFile(ctx, uri)
	if err != nil || !found || fc.Content != content {
		t.Fatalf("immediate ReadFile after async write = (%q, %v, %v), want exact %q", fc.Content, found, err, content)
	}

	indexedMs := -1.0
	for time.Since(start) < 40*time.Second {
		res, serr := c.Search(ctx, openviking.SearchContextRequest{
			Mode: "list", Query: tok, TargetURIs: []string{scopeRoot}, Level: []int{2}, Limit: 10,
		})
		if serr == nil {
			for _, e := range res.Entries {
				if e.URI == uri {
					indexedMs = float64(time.Since(start).Microseconds()) / 1000.0
					break
				}
			}
		}
		if indexedMs >= 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("semantic_and_vectors write async list visibility from write start: %.1f ms (negative means >40s)", indexedMs)
}

func TestLiveVectorsOnlyVisibilitySetTagsDelete(t *testing.T) {
	c, _, _ := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	uri := p.ExplicitMemoryURI("b0vec-" + randHex(4))
	token := "b0vis" + randHex(8)
	t.Cleanup(func() {
		cleanupDeleteFile(t, c, uri, false)
	})

	startWrite := time.Now()
	if _, err := c.WriteFile(ctx, uri, "explicit memory note "+token, "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatalf("WriteFile vectorsOnly: %v", err)
	}
	writeDone := time.Now()
	visMs := -1.0
	for time.Since(writeDone) < 10*time.Second {
		res, err := c.Search(ctx, openviking.SearchContextRequest{
			Mode:       "list",
			Query:      token,
			TargetURIs: []string{p.MemoriesRootURI()},
			Level:      []int{2},
			Tags:       []string{"source=alma"},
			Limit:      10,
		})
		if err != nil {
			t.Fatalf("Search list: %v", err)
		}
		hit := false
		for _, e := range res.Entries {
			if e.URI == uri {
				hit = true
				if !strings.Contains(e.Text, token) {
					t.Fatalf("SearchEntry.Text = %q, want to contain token %q", e.Text, token)
				}
				if res.Total < len(res.Entries) {
					t.Fatalf("SearchResult.Total = %d < len(Entries) = %d", res.Total, len(res.Entries))
				}
			}
		}
		if hit {
			visMs = float64(time.Since(writeDone).Microseconds()) / 1000.0
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if visMs < 0 {
		t.Fatalf("vectorsOnly file %s not visible in Search list within 10s", uri)
	}
	totalWriteToVisibleMs := float64(time.Since(startWrite).Microseconds()) / 1000.0
	t.Logf("vectors_only visibility_ms_from_write_return=%.2f write_plus_visibility_ms=%.2f", visMs, totalWriteToVisibleMs)

	if err := c.SetTags(ctx, uri, []string{"durability=temporary"}); err != nil {
		t.Fatalf("SetTags: %v", err)
	}
	resSrc, err := c.Search(ctx, openviking.SearchContextRequest{
		Mode: "list", Query: token, TargetURIs: []string{p.MemoriesRootURI()},
		Level: []int{2}, Tags: []string{"source=alma", "durability=temporary"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search by preserved source tag: %v", err)
	}
	srcKept := false
	for _, e := range resSrc.Entries {
		if e.URI == uri {
			srcKept = true
		}
	}
	if !srcKept {
		t.Fatalf("SetTags with only durability=temporary wiped existing source=alma tag (entries=%+v)", resSrc.Entries)
	}
	res, err := c.Search(ctx, openviking.SearchContextRequest{
		Mode: "list", Query: token, TargetURIs: []string{p.MemoriesRootURI()},
		Level: []int{2}, Tags: []string{"durability=temporary"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search by new tag: %v", err)
	}
	foundTagged := false
	for _, e := range res.Entries {
		if e.URI == uri {
			foundTagged = true
		}
	}
	if !foundTagged {
		t.Fatalf("SetTags durability=temporary did not reflect in tag-filtered Search (entries=%+v)", res.Entries)
	}
	resNo, err := c.Search(ctx, openviking.SearchContextRequest{
		Mode: "list", Query: token, TargetURIs: []string{p.MemoriesRootURI()},
		Level: []int{2}, Tags: []string{"durability=permanent"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search by other tag: %v", err)
	}
	for _, e := range resNo.Entries {
		if e.URI == uri {
			t.Fatalf("entry with durability=temporary matched filter durability=permanent: %+v", e)
		}
	}

	if err := c.DeleteFile(ctx, uri, false); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, found, err := c.ReadFile(ctx, uri); err != nil || found {
		t.Fatalf("ReadFile after DeleteFile found=%v err=%v, want false/nil", found, err)
	}
	resAfterDel, err := c.Search(ctx, openviking.SearchContextRequest{
		Mode: "list", Query: token, TargetURIs: []string{p.MemoriesRootURI()}, Level: []int{2}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search after DeleteFile: %v", err)
	}
	for _, e := range resAfterDel.Entries {
		if e.URI == uri {
			t.Fatalf("deleted file %s still returned by vector Search: %+v", uri, e)
		}
	}
	if err := c.DeleteFile(ctx, uri, false); err != nil {
		t.Fatalf("idempotent second DeleteFile returned error: %v", err)
	}

	testDir := p.MemoriesRootURI() + "/alma-b0-dir-" + randHex(4)
	t.Cleanup(func() { cleanupDeleteFile(t, c, testDir, true) })
	if _, err := c.WriteFile(ctx, testDir+"/child.md", "child", "replace", nil, true, nil); err != nil {
		t.Fatalf("WriteFile child: %v", err)
	}
	if err := c.DeleteFile(ctx, testDir, false); err == nil {
		t.Fatal("DeleteFile recursive=false on non-empty directory should return error")
	}
	if err := c.DeleteFile(ctx, testDir, true); err != nil {
		t.Fatalf("DeleteFile recursive=true: %v", err)
	}
}

func TestLiveSearchContextPeerExclusion(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	peerID := "b0peer-" + randHex(4)
	peerDir := p.PeersRootURI() + "/" + peerID
	peerURI := peerDir + "/memories/alma/pfact.md"
	privURI := p.ExplicitMemoryURI("b0priv-" + randHex(4))
	tok := "b0tok" + randHex(10)

	t.Cleanup(func() {
		cleanupDeleteFile(t, c, peerDir, true)
		cleanupDeleteFile(t, c, privURI, false)
		assertStat404(t, c, rawURL, key, peerDir)
		st, _ := rawCall(t, http.MethodGet, rawURL, key, "/api/v1/fs/stat", url.Values{"uri": {privURI}}, nil)
		if st != http.StatusNotFound {
			t.Errorf("private test memory %s not cleaned up (stat HTTP %d)", privURI, st)
		}
	})

	if _, err := c.WriteFile(ctx, peerURI, "peer isolated preference "+tok, "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatalf("WriteFile peer memory fixture at %s failed: %v", peerURI, err)
	}
	if _, err := c.WriteFile(ctx, privURI, "owner private memory "+tok, "replace", []string{"source=alma"}, true, nil); err != nil {
		t.Fatalf("WriteFile private memory fixture: %v", err)
	}

	peerIndexed := false
	privIndexed := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline) && !(peerIndexed && privIndexed); {
		pr, err := c.Search(ctx, openviking.SearchContextRequest{
			Mode: "list", Query: tok, TargetURIs: []string{peerDir}, Level: []int{2}, Limit: 10,
		})
		if err != nil {
			t.Fatalf("Search list peerDir: %v", err)
		}
		for _, e := range pr.Entries {
			if e.URI == peerURI {
				peerIndexed = true
			}
		}
		vr, err := c.Search(ctx, openviking.SearchContextRequest{
			Mode: "list", Query: tok, TargetURIs: []string{p.MemoriesRootURI()}, Level: []int{2}, Limit: 10,
		})
		if err != nil {
			t.Fatalf("Search list memoriesRoot: %v", err)
		}
		for _, e := range vr.Entries {
			if e.URI == privURI {
				privIndexed = true
			}
		}
		if !(peerIndexed && privIndexed) {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if !peerIndexed || !privIndexed {
		t.Fatalf("precondition failed: peer indexed=%v private indexed=%v (real fixtures must be searchable)", peerIndexed, privIndexed)
	}

	sawPeerInControl := false
	otherPeerOriginsInControl := 0
	peerOriginSeen := ""
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !sawPeerInControl; {
		ctrl, err := c.Search(ctx, openviking.SearchContextRequest{
			Mode: "context", Query: tok, ContextType: "memory", QueryExpansion: "off",
			Limit: 10, MaxTokens: 1600, PeerScope: "actor",
		})
		if err != nil {
			t.Fatalf("control Search context without ExcludeURIs: %v", err)
		}
		for _, e := range ctrl.Entries {
			if e.Origin == "other_peer" {
				otherPeerOriginsInControl++
			}
			if e.URI == peerURI {
				peerOriginSeen = e.Origin
				sawPeerInControl = true
			}
		}
		if !sawPeerInControl {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if !sawPeerInControl {
		t.Fatalf("negative control failed: peer memory was not recallable in context mode without ExcludeURIs (other_peer count seen=%d)", otherPeerOriginsInControl)
	}
	if peerOriginSeen == "" {
		t.Fatalf("B0 Search did not expose Origin from real OV for recalled peer entry %s", peerURI)
	}

	guardedOK := false
	var rawOtherPeer, rawPeerURIs, nonEmptyOrigin int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !guardedOK; {
		g, err := c.Search(ctx, openviking.SearchContextRequest{
			Mode: "context", Query: tok, ContextType: "memory", QueryExpansion: "off",
			Limit: 10, MaxTokens: 1600, ExcludeURIs: []string{p.PeersRootURI()}, PeerScope: "actor",
		})
		if err != nil {
			t.Fatalf("guarded Search context: %v", err)
		}
		rawOtherPeer, rawPeerURIs, nonEmptyOrigin = 0, 0, 0
		privFound := false
		for _, e := range g.Entries {
			if e.Origin != "" {
				nonEmptyOrigin++
			}
			if e.Origin == "other_peer" {
				rawOtherPeer++
			}
			if strings.HasPrefix(e.URI, p.PeersRootURI()+"/") || e.URI == peerURI {
				rawPeerURIs++
			}
			if e.URI == privURI || strings.Contains(e.Text, tok) {
				privFound = true
			}
		}
		if rawPeerURIs == 0 && rawOtherPeer == 0 && privFound {
			guardedOK = true
		} else {
			time.Sleep(200 * time.Millisecond)
		}
	}
	t.Logf("B0 Search peer scope evidence: unfiltered_peer_origin=%q guarded_raw_other_peer=%d guarded_raw_peer_uris=%d guarded_non_empty_origins=%d; U1 must verify its own Origin != other_peer post-filter via public retrieve", peerOriginSeen, rawOtherPeer, rawPeerURIs, nonEmptyOrigin)
	if !guardedOK || rawPeerURIs != 0 || rawOtherPeer != 0 {
		t.Fatalf("guarded ExcludeURIs search did not exclude peer items on real OV: guardedOK=%v rawOtherPeer=%d rawPeerURIs=%d", guardedOK, rawOtherPeer, rawPeerURIs)
	}
}

func TestLiveReadFileMissingAndMeta(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	missing := p.ExplicitMemoryURI("b0missing-" + randHex(8))
	fc, found, err := c.ReadFile(ctx, missing)
	if err != nil || found || fc != (openviking.FileContent{}) {
		t.Fatalf("ReadFile missing = (%+v, %v, %v), want (zero, false, nil)", fc, found, err)
	}

	scope := memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: "/tmp/b0-readmeta-" + randHex(6)}
	uri, err := p.ArchiveFileURI(scope, "USER.md")
	if err != nil {
		t.Fatalf("ArchiveFileURI: %v", err)
	}
	root := strings.TrimSuffix(uri, "/USER.md")
	t.Cleanup(func() {
		cleanupDeleteFile(t, c, root, true)
		assertStat404(t, c, rawURL, key, root)
	})
	content := "  exact USER bytes\nline2\n"
	w, err := c.WriteFile(ctx, uri, content, "replace", nil, true, nil)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	fc, found, err = c.ReadFile(ctx, uri)
	if err != nil || !found || fc.Content != content || fc.TimestampVersion <= 0 || fc.URI != uri {
		t.Fatalf("ReadFile with_meta = (%+v, %v, %v), want content=%q and TimestampVersion>0", fc, found, err, content)
	}
	if w.TimestampVersion != fc.TimestampVersion {
		t.Fatalf("WriteFile returned TimestampVersion %d, subsequent ReadFile has %d", w.TimestampVersion, fc.TimestampVersion)
	}
}

func TestLiveSessionPolicyAndAppendBatching(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	sid := p.SessionID("b0bot", "b0thread-"+randHex(8))

	t.Cleanup(func() {
		cleanupSession(t, rawURL, key, sid)
	})

	pol := map[string]any{
		"message_count_threshold":     800,
		"pending_token_threshold":     900000,
		"idle_timeout_seconds":        1800,
		"min_commit_interval_seconds": 1200,
		"keep_recent_count":           0,
	}
	if err := c.EnsureSessionPolicy(ctx, sid, pol); err != nil {
		t.Fatalf("EnsureSessionPolicy create: %v", err)
	}
	pol2 := map[string]any{
		"message_count_threshold":     700,
		"pending_token_threshold":     900000,
		"idle_timeout_seconds":        1800,
		"min_commit_interval_seconds": 1200,
		"keep_recent_count":           0,
	}
	if err := c.EnsureSessionPolicy(ctx, sid, pol2); err != nil {
		t.Fatalf("EnsureSessionPolicy update existing: %v", err)
	}

	st, body := rawCall(t, http.MethodGet, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
	if st != http.StatusOK || body["status"] != "ok" {
		t.Fatalf("GET session after EnsureSessionPolicy: HTTP %d body=%v", st, body)
	}
	res, _ := body["result"].(map[string]any)
	gotPol, _ := res["auto_commit_policy"].(map[string]any)
	if gotPol == nil || toInt(gotPol["message_count_threshold"]) != 700 || toInt(gotPol["idle_timeout_seconds"]) != 1800 {
		t.Fatalf("session auto_commit_policy = %v, want message_count_threshold=700 idle_timeout_seconds=1800", gotPol)
	}

	msgs := make([]openviking.Message, 105)
	for i := range msgs {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = openviking.Message{Role: role, Content: fmt.Sprintf("b0-message-%d-%s", i, sid[:12])}
	}
	if err := c.AppendSessionMessages(ctx, sid, msgs); err != nil {
		t.Fatalf("AppendSessionMessages 105 messages: %v", err)
	}
	if err := c.AppendSessionMessages(ctx, sid, nil); err != nil {
		t.Fatalf("AppendSessionMessages empty slice: %v", err)
	}
	st, body = rawCall(t, http.MethodGet, rawURL, key, "/api/v1/sessions/"+url.PathEscape(sid), nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET session after append: HTTP %d", st)
	}
	res, _ = body["result"].(map[string]any)
	if mc := toInt(res["message_count"]); mc != 105 {
		t.Fatalf("session message_count after appending 105 = %d, want 105", mc)
	}
}

func TestLiveReadFile4ConcurrentPerf(t *testing.T) {
	c, rawURL, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	p := memscope.Paths{UserID: id.UserID}
	scope := memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: "/tmp/b0-perf-" + randHex(6)}
	scopeRoot, err := p.ArchiveFileURI(scope, "MEMORY.md")
	if err != nil {
		t.Fatalf("ArchiveFileURI scope root: %v", err)
	}
	scopeRoot = strings.TrimSuffix(scopeRoot, "/MEMORY.md")
	t.Cleanup(func() {
		cleanupDeleteFile(t, c, scopeRoot, true)
		assertStat404(t, c, rawURL, key, scopeRoot)
	})
	var uris, contents []string
	for i, rel := range []string{"MEMORY.md", "USER.md", "memory/2026-12-26.md", "people/bench.md"} {
		u, err := p.ArchiveFileURI(scope, rel)
		if err != nil {
			t.Fatalf("ArchiveFileURI(%s): %v", rel, err)
		}
		content := strings.Repeat(fmt.Sprintf("file %d content line\n", i), 8)
		uris = append(uris, u)
		contents = append(contents, content)
		if _, err := c.WriteFile(ctx, u, content, "replace", nil, true, nil); err != nil {
			t.Fatalf("WriteFile perf fixture: %v", err)
		}
	}
	readBatch := func() (time.Duration, int) {
		start := time.Now()
		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				fc, found, err := c.ReadFile(ctx, uris[i])
				if err != nil {
					errCh <- err
					return
				}
				if !found || fc.Content != contents[i] {
					errCh <- fmt.Errorf("mismatch content for %s (found=%v)", uris[i], found)
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		nErr := 0
		for range errCh {
			nErr++
		}
		return time.Since(start), nErr
	}

	for i := 0; i < 5; i++ {
		if _, nErr := readBatch(); nErr != 0 {
			t.Fatalf("warmup batch %d had %d errors", i, nErr)
		}
	}
	const n = 30
	samples := make([]float64, 0, n)
	errCount := 0
	for i := 0; i < n; i++ {
		d, nErr := readBatch()
		errCount += nErr
		samples = append(samples, float64(d)/float64(time.Millisecond))
	}
	if errCount != 0 {
		t.Fatalf("4-file concurrent ReadFile batches had %d file errors out of %d files", errCount, 4*n)
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	mean := sum / float64(n)
	median := (sorted[n/2-1] + sorted[n/2]) / 2
	p95 := sorted[(95*n+99)/100-1]
	stats := map[string]any{
		"metric":    "ReadFile_4_concurrent_files",
		"samples":   n,
		"warmup":    5,
		"errors":    errCount,
		"median_ms": median,
		"mean_ms":   mean,
		"p95_ms":    p95,
		"min_ms":    sorted[0],
		"max_ms":    sorted[n-1],
		"budget_ms": 100.0,
	}
	bb, _ := json.Marshal(stats)
	fmt.Printf("OV_READ_PERF_JSON=%s\n", bb)
	t.Logf("ReadFile 4 concurrent files: median=%.3fms mean=%.3fms p95=%.3fms (N=%d, errors=%d)", median, mean, p95, n, errCount)
	if median > 100.0 {
		t.Fatalf("ReadFile 4-file concurrent median %.3fms exceeds 100ms budget", median)
	}
}
