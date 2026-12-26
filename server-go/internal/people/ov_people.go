package people

import (
	"context"
	"database/sql"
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
)

func (s *Service) dbForOV() *sql.DB {
	if s.DB != nil {
		if db := s.DB(); db != nil {
			return db
		}
	}
	return persona.OpenAppDB(os.Getenv("ALMA_DATA_DIR"))
}

func (s *Service) ovActive() bool {
	db := s.dbForOV()
	if db == nil {
		return false
	}
	return persona.MemorySourceFromDB(db) == "openviking"
}

func OwnerMirrorValid(mirrorPath, dataDir string) bool {
	return persona.OwnerMirrorValid(mirrorPath, dataDir)
}

func personScope(botID string) memscope.Scope {
	b := strings.TrimSpace(botID)
	if b != "" && b != "alma" {
		return memscope.Scope{Kind: memscope.ScopeBot, BotID: b}
	}
	return memscope.Scope{Kind: memscope.ScopeDefault}
}

func botIDFromRequest(r *http.Request, in *jsonx.Object) string {
	if in != nil {
		if b, ok := in.Val("botId").(string); ok && b != "" {
			return b
		}
	}
	if r != nil {
		if b := r.URL.Query().Get("botId"); b != "" {
			return b
		}
		if b := r.Header.Get("X-Alma-Bot-Id"); b != "" {
			return b
		}
	}
	return ""
}

func (s *Service) dirForScope(scope memscope.Scope) (string, error) {
	if scope.Kind == memscope.ScopeBot {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".config", "alma", "bots", scope.BotID, "people"), nil
	}
	return s.Dir()
}

func archiveHomeForDir(dir string) string {
	clean := filepath.Clean(dir)
	suffix := string(filepath.Separator) + ".config" + string(filepath.Separator) + "alma" + string(filepath.Separator) + "people"
	if strings.HasSuffix(clean, suffix) {
		return strings.TrimSuffix(clean, suffix)
	}
	h, _ := os.UserHomeDir()
	return h
}

func (s *Service) ovArchiveStore(ctx context.Context, botID string) (*persona.ArchiveStore, memscope.Scope, string, error) {
	scope := personScope(botID)
	dir, err := s.dirForScope(scope)
	if err != nil {
		return nil, scope, "", err
	}
	db := s.dbForOV()
	if db == nil {
		return nil, scope, dir, errors.New("people openviking: database is not available")
	}
	c, paths, ns, err := persona.ResolveOVClient(ctx, db)
	if err != nil {
		return nil, scope, dir, err
	}
	home := archiveHomeForDir(dir)
	if scope.Kind == memscope.ScopeBot {
		home, _ = os.UserHomeDir()
	}
	return &persona.ArchiveStore{
		Client:    c,
		Paths:     paths,
		Namespace: ns,
		DataDir:   persona.ResolveDataDir(),
		Home:      home,
	}, scope, dir, nil
}

func safePeopleOVError(err error) string {
	if err == nil {
		return "unknown error"
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func ovPeopleWriteError(w http.ResponseWriter, r *http.Request, err error) {
	var bad *persona.ArchiveBadRequestError
	if errors.As(err, &bad) {
		httpx.Error(w, r, 400, bad.Error())
		return
	}
	var conf *persona.ArchiveConflictError
	if errors.As(err, &conf) {
		httpx.Error(w, r, 409, "Person profile update conflicted, please retry")
		return
	}
	var rb *persona.ArchiveReadbackError
	if errors.As(err, &rb) {
		httpx.Error(w, r, http.StatusServiceUnavailable, "Archive write acknowledged but readback failed")
		return
	}
	httpx.Error(w, r, http.StatusBadGateway, safePeopleOVError(err))
}

func personJSONFromRaw(dir, name, raw string, synced bool) *jsonx.Object {
	fm, body := ParseFrontmatter(raw)
	o := jsonx.NewObject()
	o.Set("name", name)
	o.Set("content", body)
	o.Set("frontmatter", fm)
	o.Set("hasAvatar", avatarPath(dir, name) != "")
	o.Set("raw", raw)
	if synced {
		o.Set("synced", true)
	}
	return o
}

func (s *Service) ovList(w http.ResponseWriter, r *http.Request) error {
	scope := personScope(botIDFromRequest(r, nil))
	dir, err := s.dirForScope(scope)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to get people")
		return nil
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		httpx.JSON(w, r, 200, []any{})
		return nil
	}
	names, err := readDirNames(dir)
	if err != nil {
		httpx.JSON(w, r, 200, []any{})
		return nil
	}
	out := []any{}
	for _, f := range names {
		if !strings.HasSuffix(f, ".md") {
			continue
		}
		p, err := readPerson(dir, strings.TrimSuffix(f, ".md"))
		if err == nil && p != nil {
			out = append(out, p)
		}
	}
	httpx.JSON(w, r, 200, out)
	return nil
}

func (s *Service) ovGet(w http.ResponseWriter, r *http.Request, name string) error {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, scope, dir, err := s.ovArchiveStore(ctx, botIDFromRequest(r, nil))
	if err != nil {
		httpx.Error(w, r, 502, safePeopleOVError(err))
		return nil
	}
	res, err := st.SyncMirror(ctx, scope, "people/"+name+".md")
	if err != nil {
		ovPeopleWriteError(w, r, err)
		return nil
	}
	if !res.Found {
		httpx.Error(w, r, 404, "Person not found")
		return nil
	}
	httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, res.Content, true))
	return nil
}

func (s *Service) ovPut(w http.ResponseWriter, r *http.Request, name string, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	var full string
	if raw, ok := in.Val("raw").(string); ok {
		full = raw
	} else {
		fm := jsonx.NewObject()
		if v := in.Val("frontmatter"); jsonx.Truthy(v) {
			o, ok := jsonx.AsObject(v)
			if !ok {
				httpx.Error(w, r, 400, "frontmatter must be an object")
				return nil
			}
			fm = o
		}
		fmStr, ok := BuildFrontmatter(fm)
		if !ok {
			httpx.Error(w, r, 400, "Invalid frontmatter values")
			return nil
		}
		content := ""
		if v := in.Val("content"); v != nil {
			s, ok := v.(string)
			if !ok {
				httpx.Error(w, r, 400, "content must be a string")
				return nil
			}
			content = s
		}
		full = fmStr + content
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, scope, dir, err := s.ovArchiveStore(ctx, botIDFromRequest(r, in))
	if err != nil {
		httpx.Error(w, r, 502, safePeopleOVError(err))
		return nil
	}
	res, err := st.Write(ctx, scope, "people/"+name+".md", full, nil)
	if err != nil {
		ovPeopleWriteError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, res.Content, res.Synced))
	return nil
}

func (s *Service) ovDelete(w http.ResponseWriter, r *http.Request, name string) error {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, scope, dir, err := s.ovArchiveStore(ctx, botIDFromRequest(r, nil))
	if err != nil {
		httpx.Error(w, r, 502, safePeopleOVError(err))
		return nil
	}
	if err := st.Delete(ctx, scope, "people/"+name+".md"); err != nil {
		ovPeopleWriteError(w, r, err)
		return nil
	}
	if err := removeAll(avatarPaths(dir, name)); err != nil {
		httpx.Error(w, r, 500, "Failed to delete person avatars: "+safePeopleOVError(err))
		return nil
	}
	success(w, r)
	return nil
}

func personAppendMerge(text string) func(string, bool) (string, error) {
	return func(cur string, _ bool) (string, error) {
		sep := ""
		if cur != "" && !strings.HasSuffix(cur, "\n") {
			sep = "\n"
		}
		return cur + sep + text + "\n", nil
	}
}

func (s *Service) appendRoute(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	name, ok := param(w, r)
	if !ok {
		return nil
	}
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
		httpx.Error(w, r, 400, "text is required")
		return nil
	}
	botID := botIDFromRequest(r, in)
	if s.ovActive() {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		st, scope, dir, err := s.ovArchiveStore(ctx, botID)
		if err != nil {
			httpx.Error(w, r, 502, safePeopleOVError(err))
			return nil
		}
		res, err := st.Update(ctx, scope, "people/"+name+".md", nil, personAppendMerge(text))
		if err != nil {
			ovPeopleWriteError(w, r, err)
			return nil
		}
		httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, res.Content, res.Synced))
		return nil
	}
	scope := personScope(botID)
	dir, err := s.dirForScope(scope)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to save person")
		return nil
	}
	p := filepath.Join(dir, name+".md")
	next, err := persona.UpdateLocalFile(p, personAppendMerge(text))
	if err != nil {
		httpx.Error(w, r, 500, "Failed to save person: "+safePeopleOVError(err))
		return nil
	}
	httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, next, false))
	return nil
}
