package memories

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/ovmigrate"
	"github.com/yetone/alma/server-go/internal/persona"
)

func parseStrictMigrateBody(body []byte) (*jsonx.Object, bool) {
	out := jsonx.NewObject()
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return out, true
	}
	var parsed any
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil, false
	}
	m, ok := parsed.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	for k, v := range m {
		if k != "botId" && k != "workspacePath" {
			return nil, false
		}
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		out.Set(k, s)
	}
	return out, true
}

func (s *Service) ovMigrateHTTP(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	if !s.ovActive() {
		httpx.Error(w, r, 400, "memory.source is not openviking")
		return nil
	}
	in, ok := parseStrictMigrateBody(body)
	if !ok {
		httpx.JSON(w, r, 400, map[string]any{"error": "Migration body must be a JSON object with only string botId or workspacePath fields"})
		return nil
	}
	scope, dec, ok := s.resolveOVArchiveScope(w, r, in)
	if !ok {
		return nil
	}
	if rejectToolUserOnly(w, r, dec) {
		return nil
	}
	db := s.ovRawDB()
	if db == nil {
		httpx.Error(w, r, 500, "database is not available")
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		httpx.Error(w, r, 502, safeOVFileErr(err))
		return nil
	}
	cfg := OpenVikingSettingsFromDB(db)
	home, _ := os.UserHomeDir()
	dataDir := persona.ResolveDataDir()
	opts := ovmigrate.Options{
		Store:          b.client,
		Paths:          b.paths,
		Scope:          scope,
		LocalDir:       ovLocalScopeDir(home, scope),
		DataDir:        dataDir,
		DestinationKey: persona.ConfigHashForDB(db),
		BaseURL:        cfg.BaseURL,
		APIKey:         cfg.APIKey,
		Account:        cfg.Account,
		User:           cfg.User,
		DB:             db,
	}
	res, err := ovmigrate.Migrate(ctx, opts)
	if err != nil {
		httpx.JSON(w, r, 502, map[string]any{"ok": false, "done": false, "error": safeOVFileErr(err)})
		return nil
	}
	httpx.JSON(w, r, 200, map[string]any{
		"ok":                      true,
		"done":                    res.Done,
		"skipped":                 res.Skipped,
		"uploadedFiles":           res.UploadedFiles,
		"skippedExistingFiles":    res.SkippedExistingFiles,
		"importedMemories":        res.ImportedMemories,
		"skippedExistingMemories": res.SkippedExistingMemories,
		"skippedUserScoped":       res.SkippedUserScoped,
		"skippedTemporary":        res.SkippedTemporary,
		"conflictFiles":           res.ConflictFiles,
		"backupDir":               res.BackupDir,
		"donePath":                res.DonePath,
		"memoryUris":              res.MemoryURIs,
	})
	return nil
}

func (s *Service) ovMigrateStatusHTTP(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	scope, _, ok := s.resolveOVArchiveScope(w, r, nil)
	if !ok {
		return nil
	}
	dataDir := persona.ResolveDataDir()
	opts := ovmigrate.Options{Scope: scope, DataDir: dataDir}
	if db := s.ovRawDB(); db != nil {
		cfg := OpenVikingSettingsFromDB(db)
		opts.DestinationKey = persona.ConfigHashForDB(db)
		opts.BaseURL = cfg.BaseURL
		opts.Account = cfg.Account
		opts.User = cfg.User
	}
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
	scope, dec, ok := s.resolveOVArchiveScope(w, r, in)
	if !ok {
		return nil
	}
	if rejectToolUserOnly(w, r, dec) {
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
