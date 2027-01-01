package memories

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/router"
)

const (
	ovClearRefusedMsg   = "Clearing memories is disabled when memory.source is openviking"
	ovRestoreRefusedMsg = "Archive restore is disabled when memory.source is openviking"
)

func (s *Service) listDispatch(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	if s.ovActive() {
		return s.ovList(w, r, body, over)
	}
	return s.list(w, r, body, over)
}

func (s *Service) statsDispatch(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	if s.ovActive() {
		return s.ovStats(w, r, body, over)
	}
	return s.stats(w, r, body, over)
}

func (s *Service) getDispatch(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	if s.ovActive() {
		return s.ovGet(w, r, body, over)
	}
	return s.get(w, r, body, over)
}

func ovSourceFromTags(tags []string) string {
	switch ovTagValue(tags, "source") {
	case "alma", "manual":
		return "manual"
	case "auto":
		return "auto"
	case "chat":
		return "chat"
	default:
		return "unknown"
	}
}

func ovMemoryRow(uri, content string, tags []string, ts int64, score *float64) *jsonx.Object {
	row := jsonx.NewObject()
	row.Set("id", memscope.EncodeMemoryID(uri))
	row.Set("content", content)
	meta := jsonx.NewObject()
	meta.Set("source", ovSourceFromTags(tags))
	tagAny := make([]any, 0, len(tags))
	for _, t := range tags {
		tagAny = append(tagAny, t)
	}
	meta.Set("tags", tagAny)
	meta.Set("accessCount", float64(0))
	if d := ovTagValue(tags, "durability"); d == "temporary" || d == "permanent" {
		meta.Set("durability", d)
	}
	if b := ovTagValue(tags, "bot"); b != "" {
		meta.Set("botId", b)
	}
	row.Set("metadata", meta)
	row.Set("threadId", nil)
	row.Set("messageId", nil)
	row.Set("userId", nil)
	stamp := ""
	if ts > 0 {
		stamp = time.UnixMilli(ts).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	row.Set("createdAt", stamp)
	row.Set("updatedAt", stamp)
	if score != nil {
		row.Set("score", *score)
	}
	return row
}

func ovEmptyRows() []any { return make([]any, 0) }

func (s *Service) ovList(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	q, ok := query(r)
	if !ok {
		httpx.Error(w, r, 400, "Invalid query parameters")
		return nil
	}
	from, ok1 := qstr(q, "from")
	limit, hasLimit, ok2 := qint(q, "limit")
	offset, hasOffset, ok3 := qint(q, "offset")
	if !ok1 || !ok2 || !ok3 {
		httpx.Error(w, r, 400, "Invalid query parameters")
		return nil
	}
	if limit == 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()

	if from == fromActivityFilter {
		if !hasLimit && !hasOffset {
			httpx.JSON(w, r, 200, ovEmptyRows())
			return nil
		}
		out := jsonx.NewObject()
		out.Set("items", ovEmptyRows())
		out.Set("total", float64(0))
		out.Set("limit", float64(limit))
		out.Set("offset", float64(offset))
		httpx.JSON(w, r, 200, out)
		return nil
	}

	b, err := s.ovBackendFor(ctx, s.ovRawDB())
	if err != nil {
		log.Printf("[Memory] OpenViking list unavailable: %v", err)
		httpx.Error(w, r, 502, "OpenViking memory backend unavailable")
		return nil
	}
	entries, err := ovFetchMemoriesList(ctx, b.client, b.paths.MemoriesRootURI(), "*")
	if err != nil {
		log.Printf("[Memory] OpenViking list failed: %v", err)
		httpx.Error(w, r, 502, "Failed to list OpenViking memories")
		return nil
	}
	entries = ovUnexpiredEntries(entries, time.Now())
	slices.SortFunc(entries, func(a, b openviking.SearchEntry) int { return strings.Compare(a.URI, b.URI) })

	if !hasLimit && !hasOffset {
		if len(entries) > 100 {
			entries = entries[:100]
		}
		rows := make([]any, 0, len(entries))
		for _, e := range entries {
			rows = append(rows, ovMemoryRow(e.URI, e.Text, e.Tags, 0, nil))
		}
		httpx.JSON(w, r, 200, rows)
		return nil
	}

	total := int64(len(entries))
	start := min(offset, total)
	end := min(start+max(limit, 0), total)
	rows := make([]any, 0, end-start)
	for _, e := range entries[start:end] {
		rows = append(rows, ovMemoryRow(e.URI, e.Text, e.Tags, 0, nil))
	}
	out := jsonx.NewObject()
	out.Set("items", rows)
	out.Set("total", float64(total))
	out.Set("limit", float64(limit))
	out.Set("offset", float64(offset))
	httpx.JSON(w, r, 200, out)
	return nil
}

func ovResolveProjectTagValue(db *sql.DB, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || db == nil {
		return ""
	}
	if wp, err := workspaceProject(db, raw); err == nil && wp.id != "" {
		return wp.id
	}
	var idStr string
	if err := db.QueryRow(`SELECT id FROM workspaces WHERE LOWER(name) = LOWER(?) LIMIT 1`, raw).Scan(&idStr); err == nil && idStr != "" {
		if wp, err := workspaceProject(db, idStr); err == nil && wp.id != "" {
			return wp.id
		}
		return idStr
	}
	return raw
}

func (s *Service) ovSearch(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	in, ok := jsonBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	queryText, isStr := in.Val("query").(string)
	if !isStr || jsonx.TrimJS(queryText) == "" {
		httpx.Error(w, r, 400, "Query is required")
		return nil
	}
	limit := 10
	if n, ok := numericInt(in.Val("limit")); ok && n > 0 {
		limit = n
	}
	fetchLimit := max(limit*4, 100)
	var tags []string
	if arr, ok := in.Val("tags").([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok && s != "" {
				tags = append(tags, s)
			}
		}
	}
	botScoped := false
	botID := ""
	if bVal, isStr := in.Val("botId").(string); isStr && strings.TrimSpace(bVal) != "" {
		botScoped = true
		botID = strings.TrimSpace(bVal)
		if botID == "alma" {
			botID = ""
		}
	}
	projectTag := ""
	if pVal, isStr := in.Val("projectId").(string); isStr && strings.TrimSpace(pVal) != "" {
		projectTag = ovResolveProjectTagValue(s.ovRawDB(), pVal)
	}

	b, err := s.ovBackendFor(ctx, s.ovRawDB())
	if err != nil {
		log.Printf("[Memory] OpenViking search unavailable: %v", err)
		httpx.Error(w, r, 502, "OpenViking memory backend unavailable")
		return nil
	}
	res, err := b.client.Search(ctx, openviking.SearchContextRequest{
		Mode:        "list",
		ContextType: "memory",
		Query:       jsonx.TrimJS(queryText),
		TargetURIs:  []string{b.paths.MemoriesRootURI()},
		Level:       []int{2},
		Limit:       fetchLimit,
		Tags:        tags,
	})
	if err != nil {
		log.Printf("[Memory] OpenViking search failed: %v", err)
		httpx.Error(w, r, 502, "Failed to search OpenViking memories")
		return nil
	}

	rootPrefix := b.paths.MemoriesRootURI() + "/"
	now := time.Now()
	rows := make([]any, 0, min(limit, len(res.Entries)))
	for _, e := range res.Entries {
		if len(rows) >= limit {
			break
		}
		if !strings.HasPrefix(e.URI, rootPrefix) || !strings.HasSuffix(e.URI, ".md") || isExpiredTemporaryEntry(e.Tags, now) {
			continue
		}
		if !ovEntryMatchesBot(e.Tags, botID, botScoped) {
			continue
		}
		if projectTag != "" && ovTagValue(e.Tags, "project") != projectTag {
			continue
		}
		score := e.Score
		rows = append(rows, ovMemoryRow(e.URI, e.Text, e.Tags, 0, &score))
	}
	out := jsonx.NewObject()
	out.Set("results", rows)
	out.Set("originalQuery", jsonx.TrimJS(queryText))
	httpx.JSON(w, r, 200, out)
	return nil
}

func (s *Service) ovCreate(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	in, ok := jsonBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	contentRaw, isStr := in.Val("content").(string)
	if !isStr || jsonx.TrimJS(contentRaw) == "" {
		httpx.Error(w, r, 400, "Content is required")
		return nil
	}
	content := jsonx.TrimJS(contentRaw)
	threadID, ok1 := optString(in.Val("threadId"))
	mv, mpresent := in.Get("metadata")
	meta, ok2 := plainMeta(mv, mpresent)
	if !ok1 || !ok2 {
		httpx.Error(w, r, 400, "Invalid metadata")
		return nil
	}

	db := s.ovRawDB()
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		log.Printf("[Memory] OpenViking create unavailable: %v", err)
		httpx.Error(w, r, 502, "OpenViking memory backend unavailable")
		return nil
	}

	tags := []string{"source=alma"}
	botID := ""
	if threadID != "" && s.ThreadBot != nil {
		botID, _ = s.ThreadBot(ctx, threadID)
	}
	if botID == "" && meta != nil {
		if m, ok := meta.Val("botId").(string); ok {
			botID = strings.TrimSpace(m)
		}
	}
	if botID != "" && botID != "alma" {
		tags = append(tags, "bot="+botID)
	}
	projectID := ""
	if threadID != "" {
		if p, perr := threadProject(db, threadID); perr == nil {
			projectID = p.id
		}
	}
	if projectID != "" {
		tags = append(tags, "project="+projectID)
	}
	dur := ""
	if meta != nil {
		dur, _ = meta.Val("durability").(string)
	}
	switch dur {
	case "temporary":
		tags = append(tags, "durability=temporary", "expires_at="+strconv.FormatInt(time.Now().Add(24*time.Hour).Unix(), 10))
	case "permanent":
		tags = append(tags, "durability=permanent")
	}

	slug := slugFromContent(content)
	uri := b.paths.ExplicitMemoryURI(slug + "-" + ovRandomHex(4))
	fc, werr := b.client.WriteFile(ctx, uri, content, "replace", tags, true, nil)
	ts := fc.TimestampVersion
	storedContent := fc.Content
	if werr != nil {
		var rbErr *openviking.WriteReadbackError
		if errors.As(werr, &rbErr) {
			if rfc, found, rerr := b.client.ReadFile(ctx, uri); rerr == nil && found {
				storedContent, ts = rfc.Content, rfc.TimestampVersion
			} else {
				storedContent, ts = content, time.Now().UnixMilli()
			}
		} else {
			log.Printf("[Memory] OpenViking create write failed: %v", werr)
			httpx.Error(w, r, 500, "Failed to create memory")
			return nil
		}
	}
	if storedContent == "" {
		storedContent = content
	}
	httpx.JSON(w, r, 201, ovMemoryRow(uri, storedContent, tags, ts, nil))
	return nil
}

func (s *Service) ovGet(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	idParam := router.Param(r, "id")
	if strings.EqualFold(idParam, "status") || strings.EqualFold(idParam, "rebuild-progress") {
		return httpx.ErrDefer
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	b, err := s.ovBackendFor(ctx, s.ovRawDB())
	if err != nil {
		httpx.Error(w, r, 502, "OpenViking memory backend unavailable")
		return nil
	}
	uri, err := b.paths.DecodeAllowedMemoryID(idParam)
	if err != nil {
		httpx.Error(w, r, 404, "Memory not found")
		return nil
	}
	st, found, err := b.client.StatFile(ctx, uri)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to stat memory")
		return nil
	}
	if !found || st.IsDir {
		httpx.Error(w, r, 404, "Memory not found")
		return nil
	}
	fc, found, rerr := b.client.ReadFile(ctx, uri)
	if rerr != nil {
		httpx.Error(w, r, 500, "Failed to read memory")
		return nil
	}
	if !found {
		httpx.Error(w, r, 404, "Memory not found")
		return nil
	}
	tags, tagErr := ovFetchSingleFileTags(ctx, b.client, uri)
	if tagErr != nil {
		log.Printf("[Memory] OpenViking get tag lookup failed: %v", tagErr)
	}
	if isExpiredTemporaryEntry(tags, time.Now()) {
		httpx.Error(w, r, 404, "Memory not found")
		return nil
	}
	httpx.JSON(w, r, 200, ovMemoryRow(uri, fc.Content, tags, fc.TimestampVersion, nil))
	return nil
}

func (s *Service) ovUpdate(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 25*time.Second)
	defer cancel()
	b, err := s.ovBackendFor(ctx, s.ovRawDB())
	if err != nil {
		log.Printf("[Memory] OpenViking update unavailable: %v", err)
		httpx.Error(w, r, 502, "OpenViking memory backend unavailable")
		return nil
	}
	uri, err := b.paths.DecodeAllowedMemoryID(router.Param(r, "id"))
	if err != nil {
		httpx.Error(w, r, 400, "Invalid memory id")
		return nil
	}
	unlockURI := s.lockOVURI(b.scopeKey + "\n" + uri)
	defer unlockURI()

	st, found, err := b.client.StatFile(ctx, uri)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to stat memory")
		return nil
	}
	if !found {
		httpx.Error(w, r, 404, "Memory not found")
		return nil
	}
	if st.IsDir {
		httpx.Error(w, r, 400, "Memory id does not reference a file")
		return nil
	}
	in, ok := jsonBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	cv := in.Val("content")
	if cv != nil {
		if _, ok := cv.(string); !ok {
			httpx.Error(w, r, 400, "Invalid content")
			return nil
		}
	}
	mv, mpresent := in.Get("metadata")
	meta, ok := plainMeta(mv, mpresent)
	if !ok {
		httpx.Error(w, r, 400, "Invalid metadata")
		return nil
	}
	dur := ""
	if meta != nil && meta.Has("durability") {
		d, isStr := meta.Val("durability").(string)
		if !isStr || (d != "temporary" && d != "permanent") {
			httpx.Error(w, r, 400, `durability must be "permanent" or "temporary"`)
			return nil
		}
		dur = d
	}

	fc, found, rerr := b.client.ReadFile(ctx, uri)
	if rerr != nil {
		httpx.Error(w, r, 500, "Failed to read memory")
		return nil
	}
	if !found {
		httpx.Error(w, r, 404, "Memory not found")
		return nil
	}
	curContent, curTS := fc.Content, fc.TimestampVersion

	if c, ok := cv.(string); ok && jsonx.TrimJS(c) != "" {
		newContent := jsonx.TrimJS(c)
		done := false
		writeAcked := false
		for attempt := 0; attempt < 3 && !done; attempt++ {
			fresh, okFresh, err := b.client.ReadFile(ctx, uri)
			if err != nil || !okFresh {
				continue
			}
			ver := fresh.TimestampVersion
			wf, werr := b.client.WriteFile(ctx, uri, newContent, "replace", nil, true, &ver)
			if werr == nil {
				curContent, curTS, done = wf.Content, wf.TimestampVersion, true
				break
			}
			var rbErr *openviking.WriteReadbackError
			if errors.As(werr, &rbErr) {
				writeAcked = true
				break
			}
			var vcErr *openviking.VersionConflictError
			if errors.As(werr, &vcErr) {
				continue
			}
			log.Printf("[Memory] OpenViking update write failed: %v", werr)
			httpx.Error(w, r, 500, "Failed to update memory")
			return nil
		}
		if writeAcked {
			if rfc, okRB, rerr := b.client.ReadFile(ctx, uri); rerr == nil && okRB {
				curContent, curTS = rfc.Content, rfc.TimestampVersion
			} else {
				httpx.Error(w, r, 503, "Memory write acknowledged but readback failed")
				return nil
			}
		} else if !done {
			httpx.Error(w, r, 409, "Memory update conflicted, please retry")
			return nil
		}
	}

	if dur != "" {
		tagSet := []string{"durability=" + dur}
		if dur == "temporary" {
			tagSet = append(tagSet, "expires_at="+strconv.FormatInt(time.Now().Add(24*time.Hour).Unix(), 10))
		} else {
			tagSet = append(tagSet, "expires_at=0")
		}
		if err := b.client.SetTags(ctx, uri, tagSet); err != nil {
			log.Printf("[Memory] OpenViking set_tags failed: %v", err)
			httpx.Error(w, r, 500, "Failed to update memory durability")
			return nil
		}
	}

	tags, _ := ovFetchSingleFileTags(ctx, b.client, uri)
	httpx.JSON(w, r, 200, ovMemoryRow(uri, curContent, tags, curTS, nil))
	return nil
}

func ovFetchSingleFileTags(ctx context.Context, c *openviking.Client, uri string) ([]string, error) {
	res, err := c.Search(ctx, openviking.SearchContextRequest{
		Mode:        "list",
		ContextType: "memory",
		Query:       "*",
		TargetURIs:  []string{uri},
		Level:       []int{2},
		Limit:       5,
	})
	if err != nil {
		return nil, err
	}
	for _, e := range res.Entries {
		if e.URI == uri {
			return e.Tags, nil
		}
	}
	return []string{}, nil
}

func (s *Service) ovDeleteOne(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	b, err := s.ovBackendFor(ctx, s.ovRawDB())
	if err != nil {
		httpx.Error(w, r, 502, "OpenViking memory backend unavailable")
		return nil
	}
	uri, err := b.paths.DecodeAllowedMemoryID(router.Param(r, "id"))
	if err != nil {
		httpx.Error(w, r, 400, "Invalid memory id")
		return nil
	}
	st, found, err := b.client.StatFile(ctx, uri)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to stat memory")
		return nil
	}
	if !found {
		httpx.Error(w, r, 404, "Memory not found")
		return nil
	}
	if st.IsDir {
		httpx.Error(w, r, 400, "Memory id does not reference a file")
		return nil
	}
	if err := b.client.DeleteFile(ctx, uri, false); err != nil {
		log.Printf("[Memory] OpenViking delete failed: %v", err)
		httpx.Error(w, r, 500, "Failed to delete memory")
		return nil
	}
	httpx.NoContent(w)
	return nil
}

func (s *Service) ovClear(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	httpx.Error(w, r, 400, ovClearRefusedMsg)
	return nil
}

func (s *Service) ovStats(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()

	var total int
	bySource := jsonx.NewObject()
	var statErr error
	b, berr := s.ovBackendFor(ctx, s.ovRawDB())
	if berr != nil {
		statErr = berr
	} else if entries, err := ovFetchMemoriesList(ctx, b.client, b.paths.MemoriesRootURI(), "*"); err != nil {
		statErr = err
	} else {
		entries = ovUnexpiredEntries(entries, time.Now())
		total = len(entries)
		for _, e := range entries {
			src := ovSourceFromTags(e.Tags)
			n, _ := bySource.Val(src).(float64)
			bySource.Set(src, n+1)
		}
	}

	out := jsonx.NewObject()
	out.Set("total", float64(total))
	out.Set("bySource", bySource)
	out.Set("byThread", jsonx.NewObject())
	out.Set("activity", float64(0))

	s.health.mu.Lock()
	var failCopy *jsonx.Object
	if s.health.failure != nil {
		failCopy = s.health.failure.Clone()
	}
	s.health.mu.Unlock()
	if failCopy != nil {
		out.Set("extraction", failCopy)
	} else if statErr != nil {
		f := jsonx.NewObject()
		f.Set("model", "openviking")
		f.Set("error", extractReason(statErr))
		f.Set("at", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		f.Set("inARow", float64(1))
		out.Set("extraction", f)
	}
	httpx.JSON(w, r, 200, out)
	return nil
}

func slugFromContent(content string) string {
	runes := []rune(strings.TrimSpace(content))
	if len(runes) > 24 {
		runes = runes[:24]
	}
	return string(runes)
}
