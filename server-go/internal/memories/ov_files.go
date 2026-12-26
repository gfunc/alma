package memories

import (
	"bytes"
	"context"
	"errors"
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
)

func (s *Service) registerOVArchive(r *router.Registry) {
	if s.DB != nil {
		persona.SetDBFunc(s.DB)
	}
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
		httpx.Error(w, r, 409, "Archive update conflicted, please retry")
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

func (s *Service) ovArchiveStore(ctx context.Context) (*persona.ArchiveStore, error) {
	db := s.ovRawDB()
	if db == nil {
		return nil, errors.New("openviking archive: database is not available")
	}
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		return nil, err
	}
	return &persona.ArchiveStore{
		Client:    b.client,
		Paths:     b.paths,
		Namespace: b.scopeKey,
		DataDir:   persona.ResolveDataDir(),
	}, nil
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

func (s *Service) ovUserGet(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	q := r.URL.Query()
	scope := ovFileScope(q.Get("botId"), q.Get("workspacePath"))
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p := filepath.Join(ovLocalScopeDir(home, scope), "USER.md")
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
	content, ok := in.Val("content").(string)
	if !ok {
		httpx.Error(w, r, 400, "content must be a string")
		return nil
	}
	scope := ovFileScope(bodyStringOr(in, r, "botId"), bodyStringOr(in, r, "workspacePath"))
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p := filepath.Join(ovLocalScopeDir(home, scope), "USER.md")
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
	res, err := st.Write(ctx, scope, "USER.md", content, nil)
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{
		"found": true, "content": res.Content, "rel": "USER.md", "scope": ovFileScopeLabel(scope),
		"botId": scope.BotID, "version": res.Version, "updatedAt": res.UpdatedAt, "synced": res.Synced,
	})
	return nil
}

func (s *Service) ovUserAppend(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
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
	scope := ovFileScope(bodyStringOr(in, r, "botId"), bodyStringOr(in, r, "workspacePath"))
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p := filepath.Join(ovLocalScopeDir(home, scope), "USER.md")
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
		"botId": scope.BotID, "version": res.Version, "updatedAt": res.UpdatedAt, "synced": res.Synced,
	})
	return nil
}

func (s *Service) ovFileGet(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	q := r.URL.Query()
	rel := q.Get("rel")
	if rel == "" {
		rel = "MEMORY.md"
	}
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid archive file rel")
		return nil
	}
	scope := ovFileScope(q.Get("botId"), q.Get("workspacePath"))
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p := filepath.Join(ovLocalScopeDir(home, scope), filepath.FromSlash(rel))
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
	httpx.JSON(w, r, 200, map[string]any{"rel": rel, "found": res.Found, "content": res.Content, "version": res.Version, "synced": true})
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
	scope := ovFileScope(bodyStringOr(in, r, "botId"), bodyStringOr(in, r, "workspacePath"))
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p := filepath.Join(ovLocalScopeDir(home, scope), filepath.FromSlash(rel))
		var out string
		var err error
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
	} else {
		res, err = st.Write(ctx, scope, rel, content, nil)
	}
	if err != nil {
		ovArchiveHTTPError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{"rel": rel, "found": true, "content": res.Content, "version": res.Version, "updatedAt": res.UpdatedAt, "synced": res.Synced})
	return nil
}

func (s *Service) ovFileAppend(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok && len(bytes.TrimSpace(body)) > 0 {
		httpx.Error(w, r, 400, "Invalid JSON body")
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
	scope := ovFileScope(bodyStringOr(in, r, "botId"), bodyStringOr(in, r, "workspacePath"))
	home, _ := os.UserHomeDir()
	if !s.ovActive() {
		p := filepath.Join(ovLocalScopeDir(home, scope), filepath.FromSlash(rel))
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
	httpx.JSON(w, r, 200, map[string]any{"ok": true, "rel": rel, "content": res.Content, "version": res.Version, "synced": res.Synced})
	return nil
}
