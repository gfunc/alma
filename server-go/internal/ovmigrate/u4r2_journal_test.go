package ovmigrate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

type u4r2FakeStore struct {
	mu    sync.Mutex
	files map[string]openviking.FileContent
	ver   int64
}

func newU4r2FakeStore() *u4r2FakeStore {
	return &u4r2FakeStore{files: map[string]openviking.FileContent{}}
}

func (s *u4r2FakeStore) ReadFile(_ context.Context, uri string) (openviking.FileContent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fc, ok := s.files[uri]
	return fc, ok, nil
}

func (s *u4r2FakeStore) WriteFile(_ context.Context, uri, content, mode string, _ []string, _ bool, exp *int64) (openviking.FileContent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, exists := s.files[uri]
	if exp != nil {
		if !exists || cur.TimestampVersion != *exp {
			return openviking.FileContent{}, &openviking.VersionConflictError{Expected: *exp, Actual: cur.TimestampVersion}
		}
	}
	s.ver++
	next := content
	if mode == "append" && exists {
		next = cur.Content + content
	}
	fc := openviking.FileContent{URI: uri, Content: next, TimestampVersion: s.ver}
	s.files[uri] = fc
	return fc, nil
}

func (s *u4r2FakeStore) WriteIfAbsent(_ context.Context, _, uri, content string, _ []string, _ bool) (bool, openviking.FileContent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.files[uri]; ok {
		return false, cur, nil
	}
	s.ver++
	fc := openviking.FileContent{URI: uri, Content: content, TimestampVersion: s.ver}
	s.files[uri] = fc
	return true, fc, nil
}

func (s *u4r2FakeStore) StatFile(_ context.Context, uri string) (openviking.FileStat, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fc, ok := s.files[uri]
	return openviking.FileStat{URI: uri, Size: int64(len(fc.Content)), TimestampVersion: fc.TimestampVersion}, ok, nil
}

func (s *u4r2FakeStore) DeleteFile(_ context.Context, uri string, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, uri)
	return nil
}

func u4r2MigrateOpts(home string, store FileStore) Options {
	return Options{
		Store:    store,
		Paths:    memscope.Paths{UserID: "u4r2miguser"},
		Scope:    memscope.Scope{Kind: memscope.ScopeDefault},
		LocalDir: filepath.Join(home, ".config", "alma"),
		DataDir:  filepath.Join(home, "alma-data"),
		BaseURL:  "http://127.0.0.1:59991",
		APIKey:   "u4r2-key",
		Now:      func() time.Time { return time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC) },
		ListLocalMemories: func() ([]MemoryRow, error) {
			return nil, nil
		},
	}
}

func TestU4R2MigrateJournalAndDoneRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Run("done write failure rolls back all completed moves", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALMA_DATA_DIR", filepath.Join(home, "alma-data"))
		opts := u4r2MigrateOpts(home, newU4r2FakeStore())
		if err := os.MkdirAll(filepath.Join(opts.LocalDir, "memory"), 0o755); err != nil {
			t.Fatal(err)
		}
		memB := []byte("MEM_ORIG_BYTES_FOR_DONE_FAIL\n")
		dayB := []byte("DAY_ORIG_BYTES_FOR_DONE_FAIL\n")
		if err := os.WriteFile(filepath.Join(opts.LocalDir, "MEMORY.md"), memB, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(opts.LocalDir, "memory", "2026-12-20.md"), dayB, 0o644); err != nil {
			t.Fatal(err)
		}
		donePath := DonePath(opts)
		opts.MoveFn = func(oldpath, newpath string) error {
			if err := moveFileVerify(oldpath, newpath); err != nil {
				return err
			}
			if strings.HasSuffix(oldpath, "2026-12-20.md") {
				if err := os.MkdirAll(donePath, 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(donePath, "blocker"), []byte("x"), 0o644)
			}
			return nil
		}

		res, err := Migrate(ctx, opts)
		if err == nil || res.Done {
			t.Errorf(".done write failure must return error and done=false, got res=%+v err=%v", res, err)
		}
		gotMem, r1 := os.ReadFile(filepath.Join(opts.LocalDir, "MEMORY.md"))
		if r1 != nil || !bytes.Equal(gotMem, memB) {
			t.Errorf("MEMORY.md not restored after .done write failure: %q err=%v", gotMem, r1)
		}
		gotDay, r2 := os.ReadFile(filepath.Join(opts.LocalDir, "memory", "2026-12-20.md"))
		if r2 != nil || !bytes.Equal(gotDay, dayB) {
			t.Errorf("daily note not restored after .done write failure: %q err=%v", gotDay, r2)
		}
	})

	t.Run("partial move journal resume adopts prior backupDir and all files", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALMA_DATA_DIR", filepath.Join(home, "alma-data"))
		opts := u4r2MigrateOpts(home, newU4r2FakeStore())
		if err := os.MkdirAll(filepath.Join(opts.LocalDir, "memory"), 0o755); err != nil {
			t.Fatal(err)
		}
		memB := []byte("MEM_ORIG_BYTES_RESUME_JOURNAL\n")
		dayB := []byte("DAY_ORIG_BYTES_RESUME_JOURNAL\n")
		daySrc := filepath.Join(opts.LocalDir, "memory", "2026-12-20.md")
		memSrc := filepath.Join(opts.LocalDir, "MEMORY.md")
		if err := os.WriteFile(daySrc, dayB, 0o644); err != nil {
			t.Fatal(err)
		}

		priorBackup := filepath.Join(opts.DataDir, "ov-backup", "prior-interrupted-20261227T100000Z")
		if err := os.MkdirAll(priorBackup, 0o755); err != nil {
			t.Fatal(err)
		}
		memDst := filepath.Join(priorBackup, "MEMORY.md")
		if err := writeBytesAtomic(memDst, memB); err != nil {
			t.Fatal(err)
		}
		shaMem := sha256HexBytes(memB)
		journalDoc := map[string]any{
			"backupDir": priorBackup,
			"moves": []map[string]any{
				{"rel": "MEMORY.md", "src": memSrc, "dst": memDst, "sha256": shaMem, "done": true},
			},
		}
		jb, _ := json.Marshal(journalDoc)
		jp := movesJournalPath(opts)
		if err := os.MkdirAll(filepath.Dir(jp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jp, jb, 0o644); err != nil {
			t.Fatal(err)
		}

		res, err := Migrate(ctx, opts)
		if err != nil || !res.Done {
			t.Fatalf("resume with existing .moves.json must complete, got res=%+v err=%v", res, err)
		}
		if filepath.Clean(res.BackupDir) != filepath.Clean(priorBackup) {
			t.Errorf("resume must reuse journal backupDir %s, got %s", priorBackup, res.BackupDir)
		}
		gotB1, e1 := os.ReadFile(filepath.Join(priorBackup, "MEMORY.md"))
		if e1 != nil || !bytes.Equal(gotB1, memB) {
			t.Errorf("adopted MEMORY.md missing from reported backupDir: %q err=%v", gotB1, e1)
		}
		gotB2, e2 := os.ReadFile(filepath.Join(priorBackup, "memory", "2026-12-20.md"))
		if e2 != nil || !bytes.Equal(gotB2, dayB) {
			t.Errorf("remaining daily note not moved into reused backupDir: %q err=%v", gotB2, e2)
		}
		fcMem, foundMem, _ := opts.Store.ReadFile(ctx, mustArchiveURIR2(t, opts.Paths, "MEMORY.md"))
		if !foundMem || fcMem.Content != string(memB) {
			t.Errorf("OV must contain adopted MEMORY.md bytes, found=%v content=%q", foundMem, fcMem.Content)
		}
		fcDay, foundDay, _ := opts.Store.ReadFile(ctx, mustArchiveURIR2(t, opts.Paths, "memory/2026-12-20.md"))
		if !foundDay || fcDay.Content != string(dayB) {
			t.Errorf("OV must contain migrated daily note bytes, found=%v content=%q", foundDay, fcDay.Content)
		}
		if _, serr := os.Stat(jp); !os.IsNotExist(serr) {
			b, _ := os.ReadFile(jp)
			if !strings.Contains(string(b), `"moves":[]`) && len(b) > 5 {
				t.Errorf("journal not cleared or emptied after successful resume: %s", string(b))
			}
		}
	})

	t.Run("rollback never overwrites reappeared src edit", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALMA_DATA_DIR", filepath.Join(home, "alma-data"))
		opts := u4r2MigrateOpts(home, newU4r2FakeStore())
		if err := os.MkdirAll(filepath.Join(opts.LocalDir, "memory"), 0o755); err != nil {
			t.Fatal(err)
		}
		memOrig := []byte("MEMORY_ORIGINAL_BEFORE_MOVE\n")
		memSrc := filepath.Join(opts.LocalDir, "MEMORY.md")
		if err := os.WriteFile(memSrc, memOrig, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(opts.LocalDir, "memory", "2026-12-20.md"), []byte("DAY_SECOND_MOVE\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		newEdit := []byte("NEW_LOCAL_EDIT_AFTER_MOVE_DO_NOT_OVERWRITE\n")
		opts.MoveFn = func(oldpath, newpath string) error {
			if strings.HasSuffix(oldpath, "2026-12-20.md") {
				if err := os.WriteFile(memSrc, newEdit, 0o644); err != nil {
					return err
				}
				return errors.New("injected second move failure")
			}
			return moveFileVerify(oldpath, newpath)
		}

		res, err := Migrate(ctx, opts)
		if err == nil || res.Done {
			t.Fatalf("injected move failure must fail migration, got res=%+v err=%v", res, err)
		}
		gotSrc, rerr := os.ReadFile(memSrc)
		if rerr != nil || !bytes.Equal(gotSrc, newEdit) {
			t.Errorf("rollback overwrote reappeared src edit: got=%q err=%v", gotSrc, rerr)
		}
		matches, _ := filepath.Glob(memSrc + ".restored-*")
		foundPreserved := false
		for _, m := range matches {
			if b, e := os.ReadFile(m); e == nil && bytes.Equal(b, memOrig) {
				foundPreserved = true
			}
		}
		if !foundPreserved {
			t.Errorf("rollback did not preserve original moved bytes at src.restored-* sibling (matches=%v)", matches)
		}
		if !strings.Contains(err.Error(), ".restored-") && !strings.Contains(Status(opts).LastError, ".restored-") {
			t.Errorf("rollback conflict error must surface preserved path, err=%v statusErr=%q", err, Status(opts).LastError)
		}
		if _, serr := os.Stat(DonePath(opts)); !os.IsNotExist(serr) {
			t.Errorf(".done must not exist after failed rollback conflict")
		}
	})

	t.Run("corrupt journal aborts before moving", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		opts := u4r2MigrateOpts(home, newU4r2FakeStore())
		if err := os.MkdirAll(opts.LocalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		memSrc := filepath.Join(opts.LocalDir, "MEMORY.md")
		if err := os.WriteFile(memSrc, []byte("STILL_HERE\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		jp := movesJournalPath(opts)
		if err := os.MkdirAll(filepath.Dir(jp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jp, []byte("{corrupt-moves-journal"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Migrate(ctx, opts)
		if err == nil || res.Done {
			t.Errorf("corrupt .moves.json must abort Migrate with error, got res=%+v err=%v", res, err)
		}
		if b, e := os.ReadFile(memSrc); e != nil || string(b) != "STILL_HERE\n" {
			t.Errorf("local MEMORY.md changed despite corrupt journal abort: %q err=%v", b, e)
		}
	})
}

func TestU4R2MigrateDoneSkipZeroCounters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALMA_DATA_DIR", filepath.Join(home, "alma-data"))
	store := newU4r2FakeStore()
	opts := u4r2MigrateOpts(home, store)
	opts.ListLocalMemories = func() ([]MemoryRow, error) {
		return []MemoryRow{
			{ID: "m1", Content: "u4r2 completed run fact alpha"},
			{ID: "m2", Content: "u4r2 completed run fact beta"},
		}, nil
	}

	r1, err := Migrate(ctx, opts)
	if err != nil || !r1.Done {
		t.Fatalf("first migration run failed: res=%+v err=%v", r1, err)
	}
	if r1.ImportedMemories == 0 {
		t.Fatalf("first migration run must import N>0 memories, got %+v", r1)
	}

	// Corrupt progress between runs must not matter on valid .done fast path.
	progPath := ProgressPath(opts)
	if err := os.MkdirAll(filepath.Dir(progPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(progPath, []byte("{corrupt-progress-on-skip"), 0o644); err != nil {
		t.Fatal(err)
	}

	r2, err := Migrate(ctx, opts)
	if err != nil || !r2.Done || !r2.Skipped {
		t.Fatalf("second migration run must be skipped done, got res=%+v err=%v", r2, err)
	}
	if r2.ImportedMemories != 0 || r2.UploadedFiles != 0 {
		t.Errorf("skipped run must report 0 newly imported/uploaded counters, got imported=%d uploaded=%d", r2.ImportedMemories, r2.UploadedFiles)
	}
}

func mustArchiveURIR2(t *testing.T, p memscope.Paths, rel string) string {
	t.Helper()
	u, err := p.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, rel)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
