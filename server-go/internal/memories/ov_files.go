package memories

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

func (s *Service) registerOVArchive(r *router.Registry) {
	if s.DB != nil {
		persona.SetDBFunc(s.DB)
	}
	persona.SetThreadBotFunc(func(ctx context.Context, tid string) string {
		if s.ThreadBot == nil {
			return ""
		}
		b, _ := s.ThreadBot(ctx, tid)
		return b
	})
	r.Handle(http.MethodGet, "/api/memories/ov-user", Group, false, s.ovUserGet)
	r.Handle(http.MethodPut, "/api/memories/ov-user", Group, true, s.ovUserPut)
	r.Handle(http.MethodPost, "/api/memories/ov-user/append", Group, true, s.ovUserAppend)
	r.Handle(http.MethodGet, "/api/memories/ov-file", Group, false, s.ovFileGet)
	r.Handle(http.MethodPut, "/api/memories/ov-file", Group, true, s.ovFilePut)
	r.Handle(http.MethodPost, "/api/memories/ov-file-append", Group, true, s.ovFileAppend)
	r.Handle(http.MethodPost, "/api/memories/ov-migrate", Group, true, s.ovMigrateHTTP)
	r.Handle(http.MethodGet, "/api/memories/ov-migrate/status", Group, false, s.ovMigrateStatusHTTP)
	r.Handle(http.MethodPost, "/api/memories/ov-export", Group, true, s.ovExportHTTP)
}

func safeOVFileErr(err error) string {
	if err == nil {
		return "unknown error"
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func ovArchiveHTTPError(w http.ResponseWriter, r *http.Request, err error) {
	var bad *persona.ArchiveBadRequestError
	if errors.As(err, &bad) {
		httpx.Error(w, r, 400, bad.Error())
		return
	}
	var conf *persona.ArchiveConflictError
	if errors.As(err, &conf) {
		httpx.Error(w, r, 409, "Archive version conflict, reload before saving")
		return
	}
	var rb *persona.ArchiveReadbackError
	if errors.As(err, &rb) {
		httpx.Error(w, r, http.StatusServiceUnavailable, "Archive write acknowledged but readback failed")
		return
	}
	httpx.Error(w, r, http.StatusBadGateway, safeOVFileErr(err))
}

func ovFileScope(botID, workspacePath string) memscope.Scope {
	b := strings.TrimSpace(botID)
	if b != "" && b != "alma" {
		return memscope.Scope{Kind: memscope.ScopeBot, BotID: b}
	}
	if strings.TrimSpace(workspacePath) != "" {
		return memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: workspacePath}
	}
	return memscope.Scope{Kind: memscope.ScopeDefault}
}

func ovFileScopeLabel(s memscope.Scope) string {
	switch s.Kind {
	case memscope.ScopeBot:
		return "bot"
	case memscope.ScopeWorkspace:
		return "workspace"
	default:
		return "default"
	}
}

func ovLocalScopeDir(home string, s memscope.Scope) string {
	switch s.Kind {
	case memscope.ScopeBot:
		return filepath.Join(home, ".config", "alma", "bots", s.BotID)
	case memscope.ScopeWorkspace:
		return s.WorkspacePath
	default:
		return filepath.Join(home, ".config", "alma")
	}
}

func ovLocalArchivePath(home string, s memscope.Scope, rel string) (string, error) {
	if !persona.ValidateArchiveRel(rel) {
		return "", errors.New("invalid archive file rel")
	}
	if s.Kind == memscope.ScopeBot && (s.BotID == "" || s.BotID == "alma" || !turnauth.ValidateBotID(s.BotID)) {
		return "", errors.New("invalid botId")
	}
	root := ovLocalScopeDir(home, s)
	target := filepath.Join(root, filepath.FromSlash(rel))
	if !persona.PathWithinRoot(root, target) {
		return "", errors.New("archive local path outside scope root")
	}
	return target, nil
}

func (s *Service) ovArchiveStore(ctx context.Context) (*persona.ArchiveStore, error) {
	db := s.ovRawDB()
	if db == nil {
		return nil, errors.New("openviking archive: database is not available")
	}
	return persona.NewArchiveStoreForDB(ctx, db, persona.ResolveDataDir(), "")
}

func bodyStringOr(in *jsonx.Object, r *http.Request, key string) string {
	if in != nil {
		if v, ok := in.Val(key).(string); ok {
			return v
		}
	}
	if r != nil {
		return r.URL.Query().Get(key)
	}
	return ""
}

func appendLineMerge(text string) func(string, bool) (string, error) {
	return func(cur string, _ bool) (string, error) {
		sep := ""
		if cur != "" && !strings.HasSuffix(cur, "\n") {
			sep = "\n"
		}
		return cur + sep + text + "\n", nil
	}
}

func canonicalFSPath(p string) string {
	c := filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(c); err == nil {
		return real
	}
	return c
}

func validateRegisteredWorkspacePath(db *sql.DB, ws string) (string, bool) {
	if db == nil || strings.TrimSpace(ws) == "" || !filepath.IsAbs(ws) {
		return "", false
	}
	clean := filepath.Clean(ws)
	var regPath string
	err := db.QueryRow(`SELECT path FROM workspaces WHERE path = ? LIMIT 1`, clean).Scan(&regPath)
	if err == nil {
		if filepath.IsAbs(regPath) && canonicalFSPath(regPath) == canonicalFSPath(clean) {
			return clean, true
		}
		return "", false
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	realClean, evalErr := filepath.EvalSymlinks(clean)
	if evalErr != nil {
		return "", false
	}
	rows, qerr := db.Query(`SELECT path FROM workspaces`)
	if qerr != nil {
		return "", false
	}
	defer rows.Close()
	for rows.Next() {
		var rp string
		if rows.Scan(&rp) != nil || !filepath.IsAbs(rp) {
			continue
		}
		if realReg, e2 := filepath.EvalSymlinks(rp); e2 == nil && realReg == realClean {
			return clean, true
		}
	}
	return "", false
}

func (s *Service) threadBotForPlainChat(ctx context.Context, threadID string) (string, bool, bool) {
	if s.ThreadBot == nil || threadID == "" {
		return "", false, false
	}
	db := s.ovRawDB()
	if db == nil {
		return "", false, false
	}
	botID, _ := s.ThreadBot(ctx, threadID)
	var one int
	roomErr := db.QueryRowContext(ctx, `SELECT 1 FROM bot_rooms WHERE thread_id = ? LIMIT 1`, threadID).Scan(&one)
	if roomErr == nil {
		return "", true, false
	}
	if !errors.Is(roomErr, sql.ErrNoRows) {
		return "", false, false
	}
	if err := db.QueryRowContext(ctx, `SELECT 1 FROM chat_threads WHERE id = ? LIMIT 1`, threadID).Scan(&one); err != nil {
		return "", false, false
	}
	return botID, false, true
}

func (s *Service) resolveOVArchiveScope(w http.ResponseWriter, r *http.Request, in *jsonx.Object) (memscope.Scope, turnauth.ScopeDecision, bool) {
	tok := r.Header.Get("X-Alma-Turn-Token")
	if tok == "" && in != nil {
		if s, ok := in.Val("turnToken").(string); ok {
			tok = s
		}
	}
	toolCallID := r.Header.Get("X-Alma-Tool-Call-Id")
	threadID := strings.TrimSpace(r.Header.Get("X-Alma-Thread-Id"))

	botIDRaw := ""
	botSet := false
	if in != nil {
		if v, exists := in.Get("botId"); exists && v != nil {
			s, isStr := v.(string)
			if !isStr {
				httpx.JSON(w, r, 400, map[string]any{"error": "botId must be a string"})
				return memscope.Scope{}, turnauth.ScopeDecision{}, false
			}
			botIDRaw, botSet = s, true
		}
	}
	if !botSet && r.URL.Query().Has("botId") {
		botIDRaw = r.URL.Query().Get("botId")
		botSet = true
	}

	wsRaw := ""
	wsSet := false
	if in != nil {
		if v, exists := in.Get("workspacePath"); exists && v != nil {
			s, isStr := v.(string)
			if !isStr {
				httpx.JSON(w, r, 400, map[string]any{"error": "workspacePath must be a string"})
				return memscope.Scope{}, turnauth.ScopeDecision{}, false
			}
			wsRaw, wsSet = s, true
		}
	}
	if !wsSet && r.URL.Query().Has("workspacePath") {
		wsRaw = r.URL.Query().Get("workspacePath")
		wsSet = true
	}

	dec := turnauth.AuthorizeScope(turnauth.ScopeInput{
		Token:         tok,
		ToolCallID:    toolCallID,
		ThreadID:      threadID,
		BotID:         botIDRaw,
		BotIDSet:      botSet,
		WorkspacePath: wsRaw,
		WorkspaceSet:  wsSet,
	}, turnauth.Verify, func(tid string) (string, bool, bool) {
		return s.threadBotForPlainChat(r.Context(), tid)
	})
	if !dec.OK {
		httpx.JSON(w, r, dec.Status, map[string]any{"error": dec.Err})
		return memscope.Scope{}, dec, false
	}
	if (botSet && !turnauth.ValidateBotID(botIDRaw)) || !turnauth.ValidateBotID(dec.BotID) {
		httpx.JSON(w, r, 400, map[string]any{"error": "invalid botId"})
		return memscope.Scope{}, dec, false
	}

	ws := ""
	if dec.WorkspacePath != "" {
		cleanWS, valid := validateRegisteredWorkspacePath(s.ovRawDB(), dec.WorkspacePath)
		if !valid {
			httpx.JSON(w, r, 400, map[string]any{"error": "workspacePath must be a registered workspace path"})
			return memscope.Scope{}, dec, false
		}
		ws = cleanWS
	}
	scope := ovFileScope(dec.BotID, ws)
	if scope.Kind == memscope.ScopeBot && !turnauth.ValidateBotID(scope.BotID) {
		httpx.JSON(w, r, 400, map[string]any{"error": "invalid botId"})
		return memscope.Scope{}, dec, false
	}
	return scope, dec, true
}

func rejectToolUserOnly(w http.ResponseWriter, r *http.Request, dec turnauth.ScopeDecision) bool {
	if !dec.IsTool {
		return false
	}
	httpx.JSON(w, r, http.StatusForbidden, map[string]any{"error": turnauth.UserOnlyMsg})
	return true
}

func parseExpectedVersionVal(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		if x < 0 || math.Trunc(x) != x || x >= 1e15 {
			return 0, false
		}
		return int64(x), true
	case int64:
		if x < 0 {
			return 0, false
		}
		return x, true
	case int:
		if x < 0 {
			return 0, false
		}
		return int64(x), true
	}
	return 0, false
}

func expectedVersionFromBody(w http.ResponseWriter, r *http.Request, in *jsonx.Object) (*int64, bool, bool) {
	v, exists := in.Get("expectedVersion")
	if !exists {
		return nil, false, true
	}
	if v == nil {
		httpx.JSON(w, r, 400, map[string]any{"error": "expectedVersion must be a nonnegative integer when present"})
		return nil, false, false
	}
	n, ok := parseExpectedVersionVal(v)
	if !ok {
		httpx.JSON(w, r, 400, map[string]any{"error": "expectedVersion must be a non-negative integer"})
		return nil, false, false
	}
	return &n, true, true
}

func (s *Service) ovUserGet(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	var scope memscope.Scope
	if r.URL.Query().Get("global") == "1" {
		// Read-only owner lookup for group replies; writes stay token-scoped and user-only.
		if qb := strings.TrimSpace(r.URL.Query().Get("botId")); qb != "" && turnauth.NormalizeBotID(qb) != "" {
			httpx.JSON(w, r, 400, map[string]any{"error": "global=1 cannot be combined with a non-default botId"})
			return nil
		}
		dec := turnauth.AuthorizeScope(turnauth.ScopeInput{
			Token:      r.Header.Get("X-Alma-Turn-Token"),
			ToolCallID: r.Header.Get("X-Alma-Tool-Call-Id"),
			ThreadID:   strings.TrimSpace(r.Header.Get("X-Alma-Thread-Id")),
		}, turnauth.Verify, func(tid string) (string, bool, bool) {
			return s.threadBotForPlainChat(r.Context(), tid)
		})
		if !dec.OK {
			httpx.JSON(w, r, dec.Status, map[string]any{"error": dec.Err})
			return nil
		}
		scope = memscope.Scope{Kind: memscope.ScopeDefault}
	} else {
		var ok bool
		scope, _, ok = s.resolveOVArchiveScope(w, r, nil)
		if !ok {
			return nil
		}
	}
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p, err := ovLocalArchivePath(home, scope, "USER.md")
		if err != nil {
			httpx.Error(w, r, 400, safeOVFileErr(err))
			return nil
		}
		b, err := os.ReadFile(p)
		found := err == nil
		content := ""
		if found {
			content = string(b)
		}
		httpx.JSON(w, r, 200, map[string]any{
			"found": found, "content": content, "rel": "USER.md",
			"scope": ovFileScopeLabel(scope), "botId": scope.BotID, "synced": false,
		})
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	res, err := st.SyncMirror(ctx, scope, "USER.md")
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	if !res.Found {
		localUnsynced := false
		if mp, lerr := ovLocalArchivePath(home, scope, "USER.md"); lerr == nil {
			if st, serr := os.Stat(mp); serr == nil && st.Mode().IsRegular() {
				localUnsynced = true
			}
		}
		httpx.JSON(w, r, 200, map[string]any{
			"found": false, "localUnsynced": localUnsynced, "content": res.Content, "rel": "USER.md",
			"scope": ovFileScopeLabel(scope), "botId": scope.BotID, "version": res.Version, "synced": false,
		})
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{
		"found": res.Found, "content": res.Content, "rel": "USER.md",
		"scope": ovFileScopeLabel(scope), "botId": scope.BotID, "version": res.Version, "synced": true,
	})
	return nil
}

func (s *Service) ovUserPut(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	scope, dec, ok := s.resolveOVArchiveScope(w, r, in)
	if !ok {
		return nil
	}
	if rejectToolUserOnly(w, r, dec) {
		return nil
	}
	content, ok := in.Val("content").(string)
	if !ok {
		httpx.Error(w, r, 400, "content must be a string")
		return nil
	}
	expVer, hasExp, ok := expectedVersionFromBody(w, r, in)
	if !ok {
		return nil
	}
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		if hasExp {
			httpx.JSON(w, r, 409, map[string]any{"error": "Memory source changed, reload before saving"})
			return nil
		}
		p, err := ovLocalArchivePath(home, scope, "USER.md")
		if err != nil {
			httpx.Error(w, r, 400, safeOVFileErr(err))
			return nil
		}
		if err := persona.AtomicWriteFile(p, content); err != nil {
			httpx.Error(w, r, 500, "Failed to write USER.md: "+safeOVFileErr(err))
			return nil
		}
		httpx.JSON(w, r, 200, map[string]any{
			"found": true, "content": content, "rel": "USER.md",
			"scope": ovFileScopeLabel(scope), "botId": scope.BotID, "synced": false,
		})
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	var res persona.ArchiveWriteResult
	if hasExp {
		res, err = st.PutIfVersion(ctx, scope, "USER.md", content, nil, expVer)
	} else {
		res, err = st.Write(ctx, scope, "USER.md", content, nil)
	}
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{
		"found": true, "content": res.Content, "rel": "USER.md", "scope": ovFileScopeLabel(scope),
		"botId": scope.BotID, "version": res.Version, "updatedAt": res.UpdatedAt, "committed": res.Committed, "synced": res.Synced,
	})
	return nil
}

func (s *Service) ovUserAppend(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	scope, dec, ok := s.resolveOVArchiveScope(w, r, in)
	if !ok {
		return nil
	}
	if rejectToolUserOnly(w, r, dec) {
		return nil
	}
	text, _ := in.Val("text").(string)
	if text == "" {
		text, _ = in.Val("content").(string)
	}
	if strings.TrimSpace(text) == "" {
		httpx.Error(w, r, 400, "text must not be empty")
		return nil
	}
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p, err := ovLocalArchivePath(home, scope, "USER.md")
		if err != nil {
			httpx.Error(w, r, 400, safeOVFileErr(err))
			return nil
		}
		next, err := persona.UpdateLocalFile(p, appendLineMerge(text))
		if err != nil {
			httpx.Error(w, r, 500, "Failed to append USER.md: "+safeOVFileErr(err))
			return nil
		}
		httpx.JSON(w, r, 200, map[string]any{
			"found": true, "content": next, "rel": "USER.md",
			"scope": ovFileScopeLabel(scope), "botId": scope.BotID, "synced": false,
		})
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	res, err := st.Update(ctx, scope, "USER.md", nil, appendLineMerge(text))
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{
		"found": true, "content": res.Content, "rel": "USER.md", "scope": ovFileScopeLabel(scope),
		"botId": scope.BotID, "version": res.Version, "updatedAt": res.UpdatedAt, "committed": res.Committed, "synced": res.Synced,
	})
	return nil
}

func (s *Service) ovFileGet(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	scope, _, ok := s.resolveOVArchiveScope(w, r, nil)
	if !ok {
		return nil
	}
	q := r.URL.Query()
	rel := q.Get("rel")
	if rel == "" {
		rel = "MEMORY.md"
	}
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid archive file rel")
		return nil
	}
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p, err := ovLocalArchivePath(home, scope, rel)
		if err != nil {
			httpx.Error(w, r, 400, safeOVFileErr(err))
			return nil
		}
		b, err := os.ReadFile(p)
		found := err == nil
		content := ""
		if found {
			content = string(b)
		}
		httpx.JSON(w, r, 200, map[string]any{"rel": rel, "found": found, "content": content, "synced": false})
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	res, err := st.SyncMirror(ctx, scope, rel)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{"rel": rel, "found": res.Found, "content": res.Content, "version": res.Version, "synced": res.Found})
	return nil
}

func (s *Service) ovFilePut(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	rel, _ := in.Val("rel").(string)
	if rel == "" {
		rel = r.URL.Query().Get("rel")
	}
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid archive file rel")
		return nil
	}
	scope, dec, ok := s.resolveOVArchiveScope(w, r, in)
	if !ok {
		return nil
	}
	if rel == "USER.md" && rejectToolUserOnly(w, r, dec) {
		return nil
	}
	content, ok := in.Val("content").(string)
	if !ok {
		httpx.Error(w, r, 400, "content must be a string")
		return nil
	}
	mode, _ := in.Val("mode").(string)
	if mode == "" {
		mode = "replace"
	}
	if mode != "replace" && mode != "append" {
		httpx.Error(w, r, 400, "mode must be replace or append")
		return nil
	}
	expVer, hasExp, ok := expectedVersionFromBody(w, r, in)
	if !ok {
		return nil
	}
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		if hasExp {
			httpx.JSON(w, r, 409, map[string]any{"error": "Memory source changed, reload before saving"})
			return nil
		}
		p, err := ovLocalArchivePath(home, scope, rel)
		if err != nil {
			httpx.Error(w, r, 400, safeOVFileErr(err))
			return nil
		}
		var out string
		if mode == "append" {
			out, err = persona.UpdateLocalFile(p, appendLineMerge(content))
		} else {
			err = persona.AtomicWriteFile(p, content)
			out = content
		}
		if err != nil {
			httpx.Error(w, r, 500, "Failed to write archive file: "+safeOVFileErr(err))
			return nil
		}
		httpx.JSON(w, r, 200, map[string]any{"rel": rel, "found": true, "content": out, "synced": false})
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	var res persona.ArchiveWriteResult
	if mode == "append" {
		res, err = st.Append(ctx, scope, rel, content, nil)
	} else if hasExp {
		res, err = st.PutIfVersion(ctx, scope, rel, content, nil, expVer)
	} else {
		res, err = st.Write(ctx, scope, rel, content, nil)
	}
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{"rel": rel, "found": true, "content": res.Content, "version": res.Version, "updatedAt": res.UpdatedAt, "committed": res.Committed, "synced": res.Synced})
	return nil
}

func (s *Service) ovFileAppend(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok && len(bytes.TrimSpace(body)) > 0 {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	scope, dec, ok := s.resolveOVArchiveScope(w, r, in)
	if !ok {
		return nil
	}
	text := ""
	if in != nil {
		text, _ = in.Val("text").(string)
		if text == "" {
			text, _ = in.Val("content").(string)
		}
	}
	if strings.TrimSpace(text) == "" {
		httpx.Error(w, r, 400, "text must not be empty")
		return nil
	}
	file := bodyStringOr(in, r, "file")
	if file == "" {
		file = bodyStringOr(in, r, "rel")
	}
	date := bodyStringOr(in, r, "date")
	if file == "USER.md" {
		if rejectToolUserOnly(w, r, dec) {
			return nil
		}
	}
	var rel string
	if file != "" {
		rel = file
		if rel != "MEMORY.md" && !strings.HasPrefix(rel, "memory/") {
			httpx.Error(w, r, 400, "file must be MEMORY.md or memory/YYYY-MM-DD.md")
			return nil
		}
	} else if date != "" {
		t, err := time.Parse("2006-01-02", date)
		if err != nil || t.Format("2006-01-02") != date {
			httpx.Error(w, r, 400, "date must be YYYY-MM-DD")
			return nil
		}
		rel = "memory/" + date + ".md"
	} else {
		rel = "memory/" + time.Now().In(time.Local).Format("2006-01-02") + ".md"
	}
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid archive file rel")
		return nil
	}
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p, err := ovLocalArchivePath(home, scope, rel)
		if err != nil {
			httpx.Error(w, r, 400, safeOVFileErr(err))
			return nil
		}
		next, err := persona.UpdateLocalFile(p, appendLineMerge(text))
		if err != nil {
			httpx.Error(w, r, 500, "Failed to append archive file: "+safeOVFileErr(err))
			return nil
		}
		httpx.JSON(w, r, 200, map[string]any{"ok": true, "rel": rel, "content": next, "synced": false})
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	res, err := st.Append(ctx, scope, rel, text, nil)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{"ok": true, "rel": rel, "content": res.Content, "version": res.Version, "committed": res.Committed, "synced": res.Synced})
	return nil
}
