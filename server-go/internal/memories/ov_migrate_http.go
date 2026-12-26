package memories

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/ovmigrate"
	"github.com/yetone/alma/server-go/internal/persona"
)

func ovMigrateOptionsFromBody(r *http.Request, body []byte, over bool) ovmigrate.Options {
	var botID, ws string
	if len(bytes.TrimSpace(body)) > 0 {
		if in, ok := httpx.JSONBody(r, body, over); ok {
			botID, _ = in.Val("botId").(string)
			ws, _ = in.Val("workspacePath").(string)
		}
	}
	if botID == "" {
		botID = r.URL.Query().Get("botId")
	}
	if ws == "" {
		ws = r.URL.Query().Get("workspacePath")
	}
	return ovmigrate.Options{Scope: ovFileScope(botID, ws)}
}

func (s *Service) ovMigrateHTTP(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	if !s.ovActive() {
		httpx.Error(w, r, 400, "memory.source is not openviking")
		return nil
	}
	db := s.ovRawDB()
	if db == nil {
		httpx.Error(w, r, 500, "database is not available")
		return nil
	}
	partial := ovMigrateOptionsFromBody(r, body, over)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		httpx.Error(w, r, 502, safeOVFileErr(err))
		return nil
	}
	cfg := OpenVikingSettingsFromDB(db)
	home, _ := os.UserHomeDir()
	opts := ovmigrate.Options{
		Store:    b.client,
		Paths:    b.paths,
		Scope:    partial.Scope,
		LocalDir: ovLocalScopeDir(home, partial.Scope),
		DataDir:  persona.ResolveDataDir(),
		BaseURL:  cfg.BaseURL,
		APIKey:   cfg.APIKey,
		Account:  cfg.Account,
		User:     cfg.User,
		DB:       db,
	}
	res, err := ovmigrate.Migrate(ctx, opts)
	if err != nil {
		httpx.JSON(w, r, 502, map[string]any{"ok": false, "done": false, "error": safeOVFileErr(err)})
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{
		"ok":                   true,
		"done":                 res.Done,
		"skipped":              res.Skipped,
		"uploadedFiles":        res.UploadedFiles,
		"skippedExistingFiles": res.SkippedExistingFiles,
		"importedMemories":     res.ImportedMemories,
		"backupDir":            res.BackupDir,
		"donePath":             res.DonePath,
		"memoryUris":           res.MemoryURIs,
	})
	return nil
}

func (s *Service) ovMigrateStatusHTTP(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	q := r.URL.Query()
	scope := ovFileScope(q.Get("botId"), q.Get("workspacePath"))
	opts := ovmigrate.Options{Scope: scope, DataDir: persona.ResolveDataDir()}
	st := ovmigrate.Status(opts)
	httpx.JSON(w, r, 200, map[string]any{
		"done":              st.Done,
		"running":           st.Running,
		"donePath":          st.DonePath,
		"filesCompleted":    st.FilesCompleted,
		"memoriesCompleted": st.MemoriesCompleted,
		"lastError":         st.LastError,
	})
	return nil
}

func (s *Service) ovExportHTTP(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	in, ok := httpx.JSONBody(r, body, over)
	if !ok {
		httpx.Error(w, r, 400, "Invalid JSON body")
		return nil
	}
	dir, _ := in.Val("dir").(string)
	if dir == "" {
		httpx.Error(w, r, 400, "dir is required")
		return nil
	}
	db := s.ovRawDB()
	if db == nil {
		httpx.Error(w, r, 500, "database is not available")
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		httpx.Error(w, r, 502, safeOVFileErr(err))
		return nil
	}
	cfg := OpenVikingSettingsFromDB(db)
	scope := ovFileScope(bodyStringOr(in, r, "botId"), bodyStringOr(in, r, "workspacePath"))
	res, err := ovmigrate.Export(ctx, ovmigrate.ExportOptions{
		Store:   b.client,
		Paths:   b.paths,
		Scope:   scope,
		Dir:     dir,
		BaseURL: cfg.BaseURL,
		APIKey:  cfg.APIKey,
		Account: cfg.Account,
		User:    cfg.User,
	})
	if err != nil {
		httpx.Error(w, r, 502, safeOVFileErr(err))
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{"ok": true, "dir": res.Dir, "files": res.Files, "count": len(res.Files), "bytes": res.Bytes})
	return nil
}
