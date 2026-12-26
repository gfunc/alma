package memories

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

func ovSearchAllOV(t *testing.T, c *openviking.Client, paths memscope.Paths) []openviking.SearchEntry {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := c.Search(ctx, openviking.SearchContextRequest{
		Mode:        "list",
		ContextType: "memory",
		Query:       "*",
		TargetURIs:  []string{paths.MemoriesRootURI()},
		Level:       []int{2},
		Limit:       1000,
	})
	if err != nil {
		t.Fatalf("OV list search: %v", err)
	}
	return res.Entries
}

func ovFindOVEntry(entries []openviking.SearchEntry, uri string) (openviking.SearchEntry, bool) {
	for _, e := range entries {
		if e.URI == uri {
			return e, true
		}
	}
	return openviking.SearchEntry{}, false
}

func TestOVCRUDRoutesRealOV(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	s, db, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, nil, ovServiceOpts{})
	s.ThreadBot = func(ctx context.Context, threadID string) (string, string) { return "botU1", "" }
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	if _, err := db.Exec(`INSERT INTO memories (id, content, metadata, thread_id, message_id, created_at, updated_at, user_id) VALUES ('local-row-1', 'local sqlite only secret', '{"source":"manual"}', NULL, NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', NULL)`); err != nil {
		t.Fatalf("seed local sqlite row: %v", err)
	}

	tok := "ovcrud" + ovRandHex(5)
	fact := "User keeps a vintage Leica M6 camera tagged " + tok

	// Create.
	st, raw, created := ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{
		"content":  fact,
		"threadId": "thread-crud-bot",
		"metadata": map[string]any{"source": "manual"},
	})
	if st != http.StatusCreated || created == nil {
		t.Fatalf("POST /api/memories status = %d, want 201; body=%s", st, raw)
	}
	id, _ := created.Val("id").(string)
	if !strings.HasPrefix(id, "ov_") {
		t.Fatalf("created id = %q, want ov_ prefix", id)
	}
	uri, err := paths.DecodeAllowedMemoryID(id)
	if err != nil {
		t.Fatalf("created id failed DecodeAllowedMemoryID: %v", err)
	}
	cl.trackFile(uri)
	if cstr, _ := created.Val("content").(string); !strings.Contains(cstr, "Leica M6") {
		t.Fatalf("created content = %v, want fact text", created.Val("content"))
	}
	if got := ovMetaStrFromObj(created, "source"); got != "manual" {
		t.Fatalf("created metadata.source = %q, want manual", got)
	}
	for _, k := range []string{"createdAt", "updatedAt"} {
		if _, ok := created.Val(k).(string); !ok {
			t.Fatalf("created missing string %s: %s", k, raw)
		}
	}
	if fc, found, err := c.ReadFile(ctx, uri); err != nil || !found || !strings.Contains(fc.Content, tok) {
		t.Fatalf("direct OV ReadFile after create: found=%v err=%v content=%q", found, err, fc.Content)
	}
	ovEntries := ovSearchAllOV(t, c, paths)
	if e, ok := ovFindOVEntry(ovEntries, uri); !ok {
		t.Fatalf("created file %s absent from OV memories list search", uri)
	} else {
		if !slices.Contains(e.Tags, "source=alma") || !slices.Contains(e.Tags, "bot=botU1") {
			t.Fatalf("created OV tags = %v, want source=alma and bot=botU1", e.Tags)
		}
	}

	// Immediate semantic search via vectors_only.
	st, raw, sr := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/search", map[string]any{"query": tok + " Leica camera", "limit": 10})
	if st != http.StatusOK || sr == nil {
		t.Fatalf("POST /api/memories/search status = %d, want 200 body=%s", st, raw)
	}
	resultsAny, _ := sr.Val("results").([]any)
	foundInSearch := false
	for _, r := range resultsAny {
		if ro, ok := jsonx.AsObject(r); ok && ro.Val("id") == id {
			foundInSearch = true
		}
	}
	if !foundInSearch {
		t.Fatalf("search results missing created id %s: %s", id, raw)
	}
	if oq, _ := sr.Val("originalQuery").(string); oq == "" {
		t.Fatalf("search response missing originalQuery: %s", raw)
	}
	st, _, qerr := ovDoHTTP(t, srv, http.MethodPost, "/api/memories/search", map[string]any{"query": "  "})
	if st != http.StatusBadRequest || qerr == nil || qerr.Val("error") == nil {
		t.Fatalf("empty search query status = %d, want 400 with error json", st)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("OV create/search invoked local Embed %d times", embedCalls.Load())
	}

	// List shapes and filters.
	st, raw, _ = ovDoHTTP(t, srv, http.MethodGet, "/api/memories", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/memories status = %d body=%s", st, raw)
	}
	allRows := ovDecodeRows(t, raw)
	if !slices.Contains(ovRowIDs(allRows), id) {
		t.Fatalf("flat list missing created id %s: %v", id, ovRowIDs(allRows))
	}
	if slices.Contains(ovRowIDs(allRows), "local-row-1") {
		t.Fatal("OV list leaked local SQLite memory row")
	}
	st, raw, _ = ovDoHTTP(t, srv, http.MethodGet, "/api/memories?from=activity", nil)
	if st != http.StatusOK || len(ovDecodeRows(t, raw)) != 0 {
		t.Fatalf("from=activity list should be empty, status=%d body=%s", st, raw)
	}
	st, raw, _ = ovDoHTTP(t, srv, http.MethodGet, "/api/memories?from=activity&limit=10&offset=0", nil)
	if st != http.StatusOK {
		t.Fatalf("paginated from=activity status = %d body=%s", st, raw)
	}
	var actPage struct {
		Items []map[string]any `json:"items"`
		Total float64          `json:"total"`
	}
	if err := json.Unmarshal(raw, &actPage); err != nil || len(actPage.Items) != 0 || actPage.Total != 0 {
		t.Fatalf("paginated from=activity = %s, want empty items and total 0", raw)
	}
	st, raw, _ = ovDoHTTP(t, srv, http.MethodGet, "/api/memories?from=chat", nil)
	if st != http.StatusOK || !slices.Contains(ovRowIDs(ovDecodeRows(t, raw)), id) {
		t.Fatalf("from=chat list missing created memory: %s", raw)
	}

	// 14 fillers plus the initial memory give 15 non-expired items from this test.
	for i := 0; i < 14; i++ {
		st, raw, _ = ovDoHTTP(t, srv, http.MethodPost, "/api/memories", map[string]any{
			"content":  "Pagination filler note " + tok + " index " + strings.Repeat("x", i%3) + " num " + itoa(i),
			"metadata": map[string]any{"source": "manual"},
		})
		if st != http.StatusCreated {
			t.Fatalf("filler POST %d status = %d body=%s", i, st, raw)
		}
		if o, _ := jsonx.Parse(raw); o != nil {
			if oo, ok := jsonx.AsObject(o); ok {
				if fid, ok := oo.Val("id").(string); ok {
					if furi, err := paths.DecodeAllowedMemoryID(fid); err == nil {
						cl.trackFile(furi)
					}
				}
			}
		}
	}
	_, rawAll, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories?limit=1000&offset=0", nil)
	allPageIDs := ovRowIDs(ovDecodeRows(t, rawAll))
	_, rawP, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories?limit=10&offset=5", nil)
	p10 := ovRowIDs(ovDecodeRows(t, rawP))
	if len(allPageIDs) < 15 || len(p10) != 10 || !reflect.DeepEqual(p10, allPageIDs[5:15]) {
		t.Fatalf("limit=10&offset=5 ids = %v, want all[5:15] (%v); all len=%d", p10, sliceIDs(allPageIDs, 5, 15), len(allPageIDs))
	}
	_, rawP5, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories?limit=5&offset=5", nil)
	if p5 := ovRowIDs(ovDecodeRows(t, rawP5)); !reflect.DeepEqual(p5, p10[:5]) {
		t.Fatalf("limit=5&offset=5 ids = %v, want first half of limit=10&offset=5 (%v)", p5, p10[:5])
	}
	_, rawOffOnly, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories?offset=5", nil)
	offOnlyIDs := ovRowIDs(ovDecodeRows(t, rawOffOnly))
	wantLen := min(20, len(allPageIDs)-5)
	if len(offOnlyIDs) != wantLen || !reflect.DeepEqual(offOnlyIDs, allPageIDs[5:5+wantLen]) {
		t.Fatalf("offset-only pagination (?offset=5) returned %v, want default limit 20 slice %v", offOnlyIDs, allPageIDs[5:5+wantLen])
	}
	_, rawBig, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories?limit=100000", nil)
	bigIDs := ovRowIDs(ovDecodeRows(t, rawBig))
	for _, mustHave := range allPageIDs {
		if !containsStr(bigIDs, mustHave) {
			t.Fatalf("limit=100000 export list missing item %s", mustHave)
		}
	}
	var totalObj struct {
		Total float64 `json:"total"`
	}
	if err := json.Unmarshal(rawP, &totalObj); err != nil {
		t.Fatalf("decode paginated total: %v", err)
	}
	if totalObj.Total != float64(len(allPageIDs)) {
		t.Fatalf("paginated total = %v, want %d (non-expired OV count)", totalObj.Total, len(allPageIDs))
	}

	// Update content and durability, tags preserved on content-only PUT.
	st, _, _ = ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(id), map[string]any{"metadata": map[string]any{"durability": "temporary"}})
	if st != http.StatusOK {
		t.Fatalf("PUT durability temporary status = %d", st)
	}
	updatedText := "User now shoots a Leica Q3 digital camera tagged " + tok
	st, raw, upObj := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(id), map[string]any{"content": updatedText})
	if st != http.StatusOK || upObj == nil {
		t.Fatalf("PUT content status = %d body=%s", st, raw)
	}
	if upObj.Val("id") != id || ovMetaStrFromObj(upObj, "durability") != "temporary" {
		t.Fatalf("PUT content did not preserve id/durability: %s", raw)
	}
	if fc, found, err := c.ReadFile(ctx, uri); err != nil || !found || !strings.Contains(fc.Content, "Leica Q3") {
		t.Fatalf("OV ReadFile after PUT: found=%v err=%v content=%q", found, err, fc.Content)
	}
	ovEntries = ovSearchAllOV(t, c, paths)
	eAfterPut, _ := ovFindOVEntry(ovEntries, uri)
	if !slices.Contains(eAfterPut.Tags, "durability=temporary") || !slices.Contains(eAfterPut.Tags, "source=alma") {
		t.Fatalf("PUT content clobbered tags on OV: %v", eAfterPut.Tags)
	}
	hasExpires := slices.ContainsFunc(eAfterPut.Tags, func(t string) bool { return strings.HasPrefix(t, "expires_at=") })
	if !hasExpires {
		t.Fatalf("temporary durability tag missing expires_at on OV: %v", eAfterPut.Tags)
	}
	st, raw, upObj = ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(id), map[string]any{"metadata": map[string]any{"durability": "permanent"}})
	if st != http.StatusOK || ovMetaStrFromObj(upObj, "durability") != "permanent" {
		t.Fatalf("PUT durability permanent = %d body=%s", st, raw)
	}
	ovEntries = ovSearchAllOV(t, c, paths)
	ePerm, _ := ovFindOVEntry(ovEntries, uri)
	if slices.Contains(ePerm.Tags, "durability=temporary") || !slices.Contains(ePerm.Tags, "durability=permanent") {
		t.Fatalf("permanent switch tags wrong on OV: %v", ePerm.Tags)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("PUT invoked local Embed %d times", embedCalls.Load())
	}

	// Security: forged IDs outside memories/, non-ov IDs, missing files, directories.
	resourceCanaryDir := cl.trackFile("viking://user/" + paths.UserID + "/resources/alma-u1-canary-" + ovRandHex(3))
	resourceCanary := cl.trackFile(resourceCanaryDir + "/keep.md")
	if _, err := c.WriteFile(ctx, resourceCanary, "canary resource must never be deleted", "replace", nil, true, nil); err != nil {
		t.Fatalf("write resource canary: %v", err)
	}
	peerCanaryRoot := cl.trackFile(paths.PeersRootURI() + "/canary-" + ovRandHex(3))
	peerCanary := cl.trackFile(peerCanaryRoot + "/memories/keep.md")
	if _, err := c.WriteFile(ctx, peerCanary, "canary peer file must never be deleted", "replace", nil, true, nil); err != nil {
		t.Fatalf("write peer canary: %v", err)
	}
	for _, badID := range []string{
		memscope.EncodeMemoryID(resourceCanary),
		memscope.EncodeMemoryID(peerCanary),
		"plain-not-ov-id",
		"ov_!!!notbase64",
	} {
		st, _, _ = ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(badID), map[string]any{"content": "hacked"})
		if st != http.StatusBadRequest {
			t.Fatalf("PUT forged id %q status = %d, want 400", badID, st)
		}
		st, raw, _ = ovDoHTTP(t, srv, http.MethodDelete, "/api/memories/"+url.PathEscape(badID), nil)
		if st != http.StatusBadRequest {
			t.Fatalf("DELETE forged id %q status = %d body=%s, want 400", badID, st, raw)
		}
	}
	for _, canary := range []string{resourceCanary, peerCanary} {
		if _, found, err := c.StatFile(ctx, canary); err != nil || !found {
			t.Fatalf("canary %s deleted after forged ID requests: found=%v err=%v", canary, found, err)
		}
	}
	missingURI := paths.ExplicitDirURI() + "definitely-missing-" + ovRandHex(4) + ".md"
	missingID := memscope.EncodeMemoryID(missingURI)
	if st, _, _ := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(missingID), map[string]any{"content": "x"}); st != http.StatusNotFound {
		t.Fatalf("PUT missing OV file status = %d, want 404", st)
	}
	if st, _, _ := ovDoHTTP(t, srv, http.MethodDelete, "/api/memories/"+url.PathEscape(missingID), nil); st != http.StatusNotFound {
		t.Fatalf("DELETE missing OV file status = %d, want 404", st)
	}
	dirURI := cl.trackFile(paths.MemoriesRootURI() + "/dir-" + ovRandHex(4) + ".md")
	childURI := cl.trackFile(dirURI + "/child.md")
	if _, err := c.WriteFile(ctx, childURI, "child inside md-named directory", "replace", nil, true, nil); err != nil {
		t.Fatalf("write child in .md dir: %v", err)
	}
	dirID := memscope.EncodeMemoryID(dirURI)
	if st, _, _ := ovDoHTTP(t, srv, http.MethodPut, "/api/memories/"+url.PathEscape(dirID), map[string]any{"content": "x"}); st != http.StatusBadRequest {
		t.Fatalf("PUT directory URI (md-suffixed) status = %d, want 400", st)
	}
	if st, _, _ := ovDoHTTP(t, srv, http.MethodDelete, "/api/memories/"+url.PathEscape(dirID), nil); st != http.StatusBadRequest {
		t.Fatalf("DELETE directory URI (md-suffixed) status = %d, want 400", st)
	}
	if _, found, _ := c.StatFile(ctx, childURI); !found {
		t.Fatal("child file deleted via directory ID")
	}

	// Clear routes must refuse with HTTP 400 and never touch OV or local rows.
	for _, clearReq := range [][2]any{
		{http.MethodDelete, "/api/memories"},
		{http.MethodDelete, "/api/memories?threadId=thread-crud-bot"},
		{http.MethodPost, "/api/memories/clear"},
	} {
		body := map[string]any{"from": "chat"}
		st, raw, o := ovDoHTTP(t, srv, clearReq[0].(string), clearReq[1].(string), body)
		if st != http.StatusBadRequest || o == nil || o.Val("error") == nil || o.Val("error") == "" {
			t.Fatalf("%s %s clear status = %d, want 400 with {error}: %s", clearReq[0], clearReq[1], st, raw)
		}
	}
	if _, found, err := c.StatFile(ctx, uri); err != nil || !found {
		t.Fatalf("memory deleted despite clear refusal: found=%v err=%v", found, err)
	}
	var localRows int
	if err := db.QueryRow(`SELECT count(*) FROM memories WHERE id = 'local-row-1'`).Scan(&localRows); err != nil || localRows != 1 {
		t.Fatalf("local sqlite rows touched by OV clear/list: count=%d err=%v", localRows, err)
	}

	// Stats shape.
	st, raw, stats := ovDoHTTP(t, srv, http.MethodGet, "/api/memories/stats", nil)
	if st != http.StatusOK || stats == nil {
		t.Fatalf("stats status = %d body=%s", st, raw)
	}
	if tot, ok := stats.Val("total").(float64); !ok || tot < 15 {
		t.Fatalf("stats.total = %v, want >=15", stats.Val("total"))
	}
	bySource, ok := jsonx.AsObject(stats.Val("bySource"))
	if !ok || bySource == nil {
		t.Fatalf("stats.bySource not object: %s", raw)
	}
	if manualN, ok := bySource.Val("manual").(float64); !ok || manualN < 15 {
		t.Fatalf("stats.bySource.manual = %v, want >=15", bySource.Val("manual"))
	}
	if bt, ok := jsonx.AsObject(stats.Val("byThread")); !ok || bt == nil {
		t.Fatalf("stats.byThread missing or not object: %s", raw)
	}

	// Delete valid ID and verify OV vector/file deletion and 404 on repeat.
	st, raw, _ = ovDoHTTP(t, srv, http.MethodDelete, "/api/memories/"+url.PathEscape(id), nil)
	if st != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("DELETE valid id status = %d body=%s, want 204 empty", st, raw)
	}
	if _, found, err := c.StatFile(ctx, uri); err != nil || found {
		t.Fatalf("OV file still present after DELETE: found=%v err=%v", found, err)
	}
	if st, _, _ := ovDoHTTP(t, srv, http.MethodDelete, "/api/memories/"+url.PathEscape(id), nil); st != http.StatusNotFound {
		t.Fatalf("repeat DELETE status = %d, want 404", st)
	}
}

func ovMetaStrFromObj(o *jsonx.Object, key string) string {
	if o == nil {
		return ""
	}
	m, ok := jsonx.AsObject(o.Val("metadata"))
	if !ok || m == nil {
		return ""
	}
	s, _ := m.Val(key).(string)
	return s
}

func sliceIDs(ids []string, lo, hi int) []string {
	if lo > len(ids) {
		lo = len(ids)
	}
	if hi > len(ids) {
		hi = len(ids)
	}
	return ids[lo:hi]
}

func itoa(i int) string {
	return strconv.Itoa(i)
}
