package people

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/turnauth"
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

func (s *Service) resolvePeopleScope(w http.ResponseWriter, r *http.Request, in *jsonx.Object) (memscope.Scope, string, bool) {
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
		if v, ok := in.Get("botId"); ok && v != nil {
			s, isStr := v.(string)
			if !isStr {
				httpx.Error(w, r, 400, "botId must be a string")
				return memscope.Scope{}, "", false
			}
			botIDRaw, botSet = s, true
		}
	}
	if !botSet && r.URL.Query().Has("botId") {
		botIDRaw = r.URL.Query().Get("botId")
		botSet = true
	}
	if !botSet && tok == "" && toolCallID == "" {
		if hb := r.Header.Get("X-Alma-Bot-Id"); hb != "" {
			botIDRaw = hb
			botSet = true
		}
	}

	dec := turnauth.AuthorizeScope(turnauth.ScopeInput{
		Token:      tok,
		ToolCallID: toolCallID,
		ThreadID:   threadID,
		BotID:      botIDRaw,
		BotIDSet:   botSet,
	}, turnauth.Verify, func(tid string) (string, bool, bool) {
		return s.threadBotForPlainChat(r.Context(), tid)
	})
	if !dec.OK {
		httpx.JSON(w, r, dec.Status, map[string]any{"error": dec.Err})
		return memscope.Scope{}, "", false
	}
	if botSet && !turnauth.ValidateBotID(botIDRaw) {
		httpx.Error(w, r, 400, "invalid botId")
		return memscope.Scope{}, "", false
	}
	if !turnauth.ValidateBotID(dec.BotID) {
		httpx.Error(w, r, 400, "invalid botId")
		return memscope.Scope{}, "", false
	}
	scope := personScope(dec.BotID)
	dir, err := s.dirForScope(scope)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to get people")
		return scope, "", false
	}
	return scope, dir, true
}

func (s *Service) threadBotForPlainChat(ctx context.Context, threadID string) (string, bool, bool) {
	if threadID == "" {
		return "", false, false
	}
	botID, hasFn := persona.ThreadBotFor(ctx, threadID)
	if !hasFn {
		return "", false, false
	}
	db := s.dbForOV()
	if db == nil {
		return "", false, false
	}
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

func (s *Service) dirForScope(scope memscope.Scope) (string, error) {
	if scope.Kind == memscope.ScopeBot {
		if scope.BotID == "" || scope.BotID == "alma" || !turnauth.ValidateBotID(scope.BotID) {
			return "", errors.New("invalid botId for people scope")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		botsRoot := filepath.Join(home, ".config", "alma", "bots")
		dir := filepath.Join(botsRoot, scope.BotID, "people")
		if !persona.PathWithinRoot(botsRoot, dir) {
			return "", errors.New("people path outside bots root")
		}
		return dir, nil
	}
	if s.Dir == nil {
		return DefaultDir()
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

func (s *Service) ovArchiveStore(ctx context.Context, scope memscope.Scope, dir string) (*persona.ArchiveStore, error) {
	db := s.dbForOV()
	if db == nil {
		return nil, errors.New("people openviking: database is not available")
	}
	home := archiveHomeForDir(dir)
	if scope.Kind == memscope.ScopeBot {
		home, _ = os.UserHomeDir()
	}
	return persona.NewArchiveStoreForDB(ctx, db, persona.ResolveDataDir(), home)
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
	_, dir, ok := s.resolvePeopleScope(w, r, nil)
	if !ok {
		return nil
	}
	st, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		httpx.JSON(w, r, 200, []any{})
		return nil
	}
	if err != nil || !st.IsDir() {
		httpx.Error(w, r, 500, "Failed to list people")
		return nil
	}
	names, err := readDirNames(dir)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to list people")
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
	scope, dir, ok := s.resolvePeopleScope(w, r, nil)
	if !ok {
		return nil
	}
	rel := "people/" + name + ".md"
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid person name")
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx, scope, dir)
	if err != nil {
		httpx.Error(w, r, 502, safePeopleOVError(err))
		return nil
	}
	res, err := st.SyncMirror(ctx, scope, rel)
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
	rel := "people/" + name + ".md"
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid person name")
		return nil
	}
	scope, dir, ok := s.resolvePeopleScope(w, r, in)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx, scope, dir)
	if err != nil {
		httpx.Error(w, r, 502, safePeopleOVError(err))
		return nil
	}

	if ifAbsent, _ := in.Val("ifAbsent").(bool); ifAbsent {
		full, hasRaw := in.Val("raw").(string)
		if !hasRaw {
			full, hasRaw = in.Val("content").(string)
		}
		if !hasRaw {
			httpx.Error(w, r, 400, "raw is required with ifAbsent")
			return nil
		}
		res, created, werr := st.WriteIfAbsent(ctx, scope, rel, full, nil)
		if werr != nil {
			ovPeopleWriteError(w, r, werr)
			return nil
		}
		if !created {
			httpx.Error(w, r, http.StatusConflict, "Person already exists")
			return nil
		}
		httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, res.Content, res.Synced))
		return nil
	}

	if appendText, hasAppend := in.Val("append").(string); hasAppend && appendText != "" {
		res, uerr := st.Update(ctx, scope, rel, nil, personAppendMerge(appendText))
		if uerr != nil {
			ovPeopleWriteError(w, r, uerr)
			return nil
		}
		httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, res.Content, res.Synced))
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
	res, err := st.Write(ctx, scope, rel, full, nil)
	if err != nil {
		ovPeopleWriteError(w, r, err)
		return nil
	}
	httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, res.Content, res.Synced))
	return nil
}

func (s *Service) ovDelete(w http.ResponseWriter, r *http.Request, name string, in *jsonx.Object) error {
	scope, dir, ok := s.resolvePeopleScope(w, r, in)
	if !ok {
		return nil
	}
	rel := "people/" + name + ".md"
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid person name")
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx, scope, dir)
	if err != nil {
		httpx.Error(w, r, 502, safePeopleOVError(err))
		return nil
	}
	if err := st.Delete(ctx, scope, rel); err != nil {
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
	scope, dir, ok := s.resolvePeopleScope(w, r, in)
	if !ok {
		return nil
	}
	rel := "people/" + name + ".md"
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "Invalid person name")
		return nil
	}
	if s.ovActive() {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		st, err := s.ovArchiveStore(ctx, scope, dir)
		if err != nil {
			httpx.Error(w, r, 502, safePeopleOVError(err))
			return nil
		}
		res, err := st.Update(ctx, scope, rel, nil, personAppendMerge(text))
		if err != nil {
			ovPeopleWriteError(w, r, err)
			return nil
		}
		httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, res.Content, res.Synced))
		return nil
	}
	p := filepath.Join(dir, name+".md")
	if !persona.PathWithinRoot(dir, p) {
		httpx.Error(w, r, 400, "Invalid person name")
		return nil
	}
	next, err := persona.UpdateLocalFile(p, personAppendMerge(text))
	if err != nil {
		httpx.Error(w, r, 500, "Failed to save person: "+safePeopleOVError(err))
		return nil
	}
	httpx.JSON(w, r, 200, personJSONFromRaw(dir, name, next, false))
	return nil
}
