package ovmigrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

type FileStore interface {
	ReadFile(ctx context.Context, uri string) (openviking.FileContent, bool, error)
	WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error)
	StatFile(ctx context.Context, uri string) (openviking.FileStat, bool, error)
	DeleteFile(ctx context.Context, uri string, recursive bool) error
}

type ifAbsentFileStore interface {
	WriteIfAbsent(ctx context.Context, rootURI, uri, content string, tags []string, vectorsOnly bool) (bool, openviking.FileContent, error)
}

type MemoryRow struct {
	ID       string
	Content  string
	Metadata string
	BotID    string
	UserID   string
}

type Options struct {
	Store             FileStore
	Paths             memscope.Paths
	Scope             memscope.Scope
	LocalDir          string
	DataDir           string
	ScopeKey          string
	DestinationKey    string
	BaseURL           string
	APIKey            string
	Account           string
	User              string
	HTTPClient        *http.Client
	DB                *sql.DB
	ListLocalMemories func() ([]MemoryRow, error)
	MoveFn            func(oldpath, newpath string) error
	Now               func() time.Time
	ResolveClient     func(ctx context.Context) (FileStore, memscope.Paths, error)
	BeforeUpload      func() error
	BeforeFinalize    func() error
}

type Result struct {
	Done                    bool
	Skipped                 bool
	UploadedFiles           int
	SkippedExistingFiles    int
	ImportedMemories        int
	SkippedExistingMemories int
	SkippedUserScoped       int
	SkippedTemporary        int
	ConflictFiles           int
	BackupDir               string
	DonePath                string
	MemoryURIs              []string
}

type StatusInfo struct {
	Done              bool
	Running           bool
	DonePath          string
	FilesCompleted    int
	MemoriesCompleted int
	LastError         string
}

type ExportOptions struct {
	Store      FileStore
	Paths      memscope.Paths
	Scope      memscope.Scope
	Dir        string
	BaseURL    string
	APIKey     string
	Account    string
	User       string
	HTTPClient *http.Client
}

type ExportResult struct {
	Dir   string
	Files []string
	Bytes int64
}

type fileProgress struct {
	SHA256 string `json:"sha256"`
	URI    string `json:"uri"`
	Status string `json:"status"`
}

type progressDoc struct {
	Files    map[string]fileProgress `json:"files"`
	Memories map[string]string       `json:"memories"`
}

type doneDoc struct {
	Done        bool   `json:"done"`
	CompletedAt string `json:"completedAt"`
	ScopeKey    string `json:"scopeKey"`
	BackupDir   string `json:"backupDir"`
	Files       int    `json:"files"`
	Memories    int    `json:"memories"`
}

type moveRecord struct {
	Rel    string `json:"rel"`
	Src    string `json:"src"`
	Dst    string `json:"dst"`
	SHA256 string `json:"sha256"`
	Done   bool   `json:"done"`
}

type movesJournalDoc struct {
	BackupDir string       `json:"backupDir"`
	Moves     []moveRecord `json:"moves"`
}

func loadMovesJournal(path string) (movesJournalDoc, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return movesJournalDoc{}, nil
		}
		return movesJournalDoc{}, err
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return movesJournalDoc{}, errors.New("ovmigrate: empty .moves.json journal")
	}
	var doc movesJournalDoc
	if trimmed[0] == '[' {
		var arr []moveRecord
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return movesJournalDoc{}, fmt.Errorf("ovmigrate: corrupt .moves.json journal: %w", err)
		}
		doc.Moves = arr
	} else if err := json.Unmarshal(trimmed, &doc); err != nil {
		return movesJournalDoc{}, fmt.Errorf("ovmigrate: corrupt .moves.json journal: %w", err)
	}
	return doc, nil
}

func writeMovesJournal(path, backupDir string, journal []moveRecord) error {
	if journal == nil {
		journal = []moveRecord{}
	}
	return writeJSONAtomic(path, movesJournalDoc{BackupDir: backupDir, Moves: journal})
}

func isSafeStateSegment(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func safeStateSegment(s string) string {
	if isSafeStateSegment(s) {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return "h-" + hex.EncodeToString(sum[:])[:16]
}

func destinationKey(opts Options) string {
	if strings.TrimSpace(opts.DestinationKey) != "" {
		return safeStateSegment(opts.DestinationKey)
	}
	sum := sha256.Sum256([]byte(strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/") + "\n" + opts.Account + "\n" + opts.User))
	return "h-" + hex.EncodeToString(sum[:])[:16]
}

func scopeStateName(opts Options) string {
	if opts.ScopeKey != "" {
		return safeStateSegment(opts.ScopeKey)
	}
	switch opts.Scope.Kind {
	case memscope.ScopeBot:
		return safeStateSegment("bot-" + opts.Scope.BotID)
	case memscope.ScopeWorkspace:
		sum := sha256.Sum256([]byte(opts.Scope.WorkspacePath))
		return "ws-" + hex.EncodeToString(sum[:])[:16]
	default:
		return "default"
	}
}

func stateDir(opts Options) string {
	return filepath.Join(opts.DataDir, "ov-migration", destinationKey(opts))
}

func DonePath(opts Options) string {
	return filepath.Join(stateDir(opts), scopeStateName(opts)+".json")
}

func ProgressPath(opts Options) string {
	return filepath.Join(stateDir(opts), scopeStateName(opts)+".progress.json")
}

func movesJournalPath(opts Options) string {
	return filepath.Join(stateDir(opts), scopeStateName(opts)+".moves.json")
}

var (
	stateMu     sync.Mutex
	runLocks    = map[string]*sync.Mutex{}
	sourceLocks = map[string]*sync.Mutex{}
	running     = map[string]bool{}
	lastErrors  = map[string]string{}
)

func lockForSource(key string) *sync.Mutex {
	stateMu.Lock()
	defer stateMu.Unlock()
	m := sourceLocks[key]
	if m == nil {
		m = &sync.Mutex{}
		sourceLocks[key] = m
	}
	return m
}

func lockForKey(key string) *sync.Mutex {
	stateMu.Lock()
	defer stateMu.Unlock()
	m := runLocks[key]
	if m == nil {
		m = &sync.Mutex{}
		runLocks[key] = m
	}
	return m
}

func setRunning(key string, on bool) {
	stateMu.Lock()
	running[key] = on
	stateMu.Unlock()
}

func setLastError(key, msg string) {
	stateMu.Lock()
	lastErrors[key] = msg
	stateMu.Unlock()
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ovm-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeBytesAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ovexp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func loadProgress(path string) (progressDoc, error) {
	p := progressDoc{Files: map[string]fileProgress{}, Memories: map[string]string{}}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return p, nil
		}
		return progressDoc{}, err
	}
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "null" || trimmed == "" {
		return progressDoc{}, errors.New("ovmigrate: progress file is not a JSON object")
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return progressDoc{}, err
	}
	if p.Files == nil {
		p.Files = map[string]fileProgress{}
	}
	if p.Memories == nil {
		p.Memories = map[string]string{}
	}
	return p, nil
}

func readDone(path string) (doneDoc, bool) {
	var d doneDoc
	b, err := os.ReadFile(path)
	if err != nil {
		return d, false
	}
	if json.Unmarshal(b, &d) != nil || !d.Done {
		return d, false
	}
	return d, true
}

func Status(opts Options) StatusInfo {
	key := DonePath(opts)
	_, done := readDone(key)
	p, perr := loadProgress(ProgressPath(opts))
	if perr != nil {
		p = progressDoc{Files: map[string]fileProgress{}, Memories: map[string]string{}}
	}
	stateMu.Lock()
	r := running[key]
	le := lastErrors[key]
	stateMu.Unlock()
	if le == "" && perr != nil {
		le = safeErr(perr)
	}
	return StatusInfo{
		Done:              done,
		Running:           r,
		DonePath:          key,
		FilesCompleted:    len(p.Files),
		MemoriesCompleted: len(p.Memories),
		LastError:         le,
	}
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func regularFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func collectLocalArchiveRels(opts Options) (userRels, legacyRels []string, err error) {
	paths := opts.Paths
	if regularFile(filepath.Join(opts.LocalDir, "USER.md")) {
		userRels = append(userRels, "USER.md")
	}
	if regularFile(filepath.Join(opts.LocalDir, "MEMORY.md")) {
		legacyRels = append(legacyRels, "MEMORY.md")
	}
	collectDir := func(sub string) ([]string, error) {
		ents, derr := os.ReadDir(filepath.Join(opts.LocalDir, sub))
		if derr != nil {
			if errors.Is(derr, fs.ErrNotExist) {
				return nil, nil
			}
			return nil, derr
		}
		var rels []string
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			rel := sub + "/" + e.Name()
			if _, aerr := paths.ArchiveFileURI(opts.Scope, rel); aerr != nil {
				continue
			}
			if regularFile(filepath.Join(opts.LocalDir, filepath.FromSlash(rel))) {
				rels = append(rels, rel)
			}
		}
		sort.Strings(rels)
		return rels, nil
	}
	memRels, err := collectDir("memory")
	if err != nil {
		return nil, nil, err
	}
	pplRels, err := collectDir("people")
	if err != nil {
		return nil, nil, err
	}
	legacyRels = append(legacyRels, memRels...)
	all := append([]string{}, userRels...)
	all = append(all, legacyRels...)
	all = append(all, pplRels...)
	sort.Strings(all)
	legacyNonMirror := append([]string{}, legacyRels...)
	sort.Strings(legacyNonMirror)
	return all, legacyNonMirror, nil
}

func isActivityMeta(meta string) bool {
	var m map[string]any
	if json.Unmarshal([]byte(meta), &m) != nil || m == nil {
		return false
	}
	act, _ := m["activitySource"].(string)
	return act != ""
}

func botFromMeta(meta string) string {
	var m map[string]any
	if json.Unmarshal([]byte(meta), &m) != nil || m == nil {
		return ""
	}
	b, _ := m["botId"].(string)
	b = strings.TrimSpace(b)
	if b == "alma" {
		return ""
	}
	return b
}

func userIDFromMeta(meta string) string {
	var m map[string]any
	if json.Unmarshal([]byte(meta), &m) != nil || m == nil {
		return ""
	}
	u, _ := m["userId"].(string)
	return strings.TrimSpace(u)
}

func isNonZeroExpiry(v any) bool {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		return s != "" && s != "0"
	case float64:
		return x != 0
	}
	return false
}

func isTemporaryOrExpiringMeta(meta string) bool {
	var m map[string]any
	if json.Unmarshal([]byte(meta), &m) != nil || m == nil {
		return false
	}
	if d, _ := m["durability"].(string); d == "temporary" {
		return true
	}
	if isNonZeroExpiry(m["expiresAt"]) || isNonZeroExpiry(m["expires_at"]) {
		return true
	}
	switch tv := m["tags"].(type) {
	case []any:
		for _, item := range tv {
			if s, ok := item.(string); ok && s == "durability=temporary" {
				return true
			}
		}
	case string:
		if strings.Contains(tv, "durability=temporary") {
			return true
		}
	}
	return false
}

func (o Options) memoriesHasUserIDColumn() (bool, error) {
	rows, err := o.DB.Query(`PRAGMA table_info(memories)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	has := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == "user_id" {
			has = true
		}
	}
	return has, rows.Err()
}

func (o Options) localMemories() ([]MemoryRow, error) {
	if o.ListLocalMemories != nil {
		rows, err := o.ListLocalMemories()
		if err != nil {
			return nil, err
		}
		for i := range rows {
			if rows[i].BotID == "" {
				rows[i].BotID = botFromMeta(rows[i].Metadata)
			}
			if rows[i].UserID == "" {
				rows[i].UserID = userIDFromMeta(rows[i].Metadata)
			}
		}
		return rows, nil
	}
	if o.DB == nil {
		return nil, nil
	}
	hasUserID, err := o.memoriesHasUserIDColumn()
	if err != nil {
		return nil, err
	}
	query := `SELECT id, content, metadata FROM memories`
	if hasUserID {
		query = `SELECT id, content, metadata, COALESCE(user_id, '') FROM memories`
	}
	rows, err := o.DB.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemoryRow
	for rows.Next() {
		var r MemoryRow
		if hasUserID {
			err = rows.Scan(&r.ID, &r.Content, &r.Metadata, &r.UserID)
		} else {
			err = rows.Scan(&r.ID, &r.Content, &r.Metadata)
		}
		if err != nil {
			return nil, err
		}
		r.BotID = botFromMeta(r.Metadata)
		if r.UserID == "" {
			r.UserID = userIDFromMeta(r.Metadata)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func moveFileVerify(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := writeBytesAtomic(dst, b); err != nil {
		return err
	}
	back, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(back, b) {
		return errors.New("backup copy verification failed")
	}
	return os.Remove(src)
}

func writeIfAbsentStore(ctx context.Context, store FileStore, rootURI, uri, content string, tags []string, vectorsOnly bool) (bool, openviking.FileContent, error) {
	if ia, ok := store.(ifAbsentFileStore); ok {
		return ia.WriteIfAbsent(ctx, rootURI, uri, content, tags, vectorsOnly)
	}
	fc, found, rerr := store.ReadFile(ctx, uri)
	if rerr != nil {
		return false, openviking.FileContent{}, rerr
	}
	if found {
		return false, fc, nil
	}
	wfc, werr := store.WriteFile(ctx, uri, content, "replace", tags, vectorsOnly, nil)
	return werr == nil, wfc, werr
}

func mirrorHomeForMigrate(opts Options) string {
	clean := filepath.Clean(opts.LocalDir)
	switch opts.Scope.Kind {
	case memscope.ScopeBot:
		suffix := string(filepath.Separator) + filepath.Join(".config", "alma", "bots", opts.Scope.BotID)
		if strings.HasSuffix(clean, suffix) {
			return strings.TrimSuffix(clean, suffix)
		}
	case memscope.ScopeDefault:
		suffix := string(filepath.Separator) + filepath.Join(".config", "alma")
		if strings.HasSuffix(clean, suffix) {
			return strings.TrimSuffix(clean, suffix)
		}
	}
	h, _ := os.UserHomeDir()
	return h
}

func migrateCfgHash(opts Options) string {
	return persona.ConfigHashForSettings(opts.BaseURL, opts.Account, opts.User, opts.APIKey)
}

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func rollbackMoves(journal []moveRecord, completedThrough int, journalPath, backupDir string) error {
	var errs []error
	for j := completedThrough; j >= 0; j-- {
		if !journal[j].Done {
			continue
		}
		rec := journal[j]
		if _, lerr := os.Lstat(rec.Src); lerr == nil {
			// A new local edit reappeared at src: never overwrite it; preserve both copies.
			base := rec.Src + ".restored-" + time.Now().UTC().Format("20060102T150405Z")
			restored := base
			for n := 1; ; n++ {
				if _, e := os.Lstat(restored); errors.Is(e, fs.ErrNotExist) {
					break
				}
				restored = base + "-" + strconv.Itoa(n)
			}
			if rerr := moveFileVerify(rec.Dst, restored); rerr != nil {
				errs = append(errs, fmt.Errorf("rollback preserved move %s failed: %w", rec.Rel, rerr))
				continue
			}
			if back, rerr := os.ReadFile(restored); rerr != nil || sha256HexBytes(back) != rec.SHA256 {
				errs = append(errs, fmt.Errorf("rollback preserved byte verification failed for %s at %s", rec.Rel, restored))
				continue
			}
			journal[j].Done = false
			log.Printf("[ovmigrate] rollback conflict: %s reappeared, left untouched and preserved moved bytes at %s", rec.Src, restored)
			errs = append(errs, fmt.Errorf("rollback source %s reappeared; moved original preserved at %s", rec.Src, restored))
			continue
		}
		if rerr := moveFileVerify(rec.Dst, rec.Src); rerr != nil {
			errs = append(errs, fmt.Errorf("rollback move %s back failed: %w", rec.Rel, rerr))
			continue
		}
		back, rerr := os.ReadFile(rec.Src)
		if rerr != nil || sha256HexBytes(back) != rec.SHA256 {
			errs = append(errs, fmt.Errorf("rollback byte verification failed for %s", rec.Rel))
			continue
		}
		journal[j].Done = false
	}
	if werr := writeMovesJournal(journalPath, backupDir, journal); werr != nil {
		errs = append(errs, werr)
	}
	return errors.Join(errs...)
}

func Migrate(ctx context.Context, opts Options) (Result, error) {
	donePath := DonePath(opts)
	progressPath := ProgressPath(opts)
	res := Result{DonePath: donePath}
	if (opts.Store == nil && opts.ResolveClient == nil) || opts.LocalDir == "" || opts.DataDir == "" {
		return res, errors.New("ovmigrate: Store, LocalDir and DataDir are required")
	}
	if opts.Scope.Kind == memscope.ScopeBot && (opts.Scope.BotID == "" || !turnauth.ValidateBotID(opts.Scope.BotID)) {
		return res, errors.New("ovmigrate: invalid scope botId")
	}
	srcMu := lockForSource(filepath.Clean(opts.LocalDir) + "\n" + scopeStateName(opts))
	srcMu.Lock()
	defer srcMu.Unlock()
	mu := lockForKey(donePath)
	mu.Lock()
	defer mu.Unlock()

	if d, ok := readDone(donePath); ok {
		res.Done = true
		res.Skipped = true
		res.BackupDir = d.BackupDir
		res.MemoryURIs = []string{}
		res.ImportedMemories = 0
		res.UploadedFiles = 0
		return res, nil
	}

	setRunning(donePath, true)
	defer setRunning(donePath, false)
	setLastError(donePath, "")

	if opts.ResolveClient != nil {
		st, paths, rerr := opts.ResolveClient(ctx)
		if rerr != nil {
			setLastError(donePath, safeErr(rerr))
			return res, rerr
		}
		opts.Store = st
		opts.Paths = paths
	}
	if opts.Store == nil {
		err := errors.New("ovmigrate: Store is required")
		setLastError(donePath, safeErr(err))
		return res, err
	}

	p, perr := loadProgress(progressPath)
	if perr != nil {
		err := fmt.Errorf("ovmigrate: failed to load progress file: %w", perr)
		setLastError(donePath, safeErr(err))
		return res, err
	}
	saveProgress := func() error { return writeJSONAtomic(progressPath, p) }

	journalPath := movesJournalPath(opts)
	priorJournal, jerr := loadMovesJournal(journalPath)
	if jerr != nil {
		setLastError(donePath, safeErr(jerr))
		return res, jerr
	}

	var adopted []moveRecord
	adoptedDstByRel := map[string]string{}
	priorBackupDir := ""
	backupRoot := filepath.Join(opts.DataDir, "ov-backup")
	for _, rec := range priorJournal.Moves {
		if !rec.Done {
			continue
		}
		if rec.Rel != "MEMORY.md" && !strings.HasPrefix(rec.Rel, "memory/") {
			err := fmt.Errorf("ovmigrate: journal move rel not a movable legacy file: %s", rec.Rel)
			setLastError(donePath, safeErr(err))
			return res, err
		}
		if !persona.ValidateArchiveRel(rec.Rel) {
			err := fmt.Errorf("ovmigrate: journal move rel invalid: %s", rec.Rel)
			setLastError(donePath, safeErr(err))
			return res, err
		}
		src := filepath.Clean(rec.Src)
		wantSrc := filepath.Clean(filepath.Join(opts.LocalDir, filepath.FromSlash(rec.Rel)))
		if src != wantSrc || !persona.PathWithinRoot(opts.LocalDir, src) {
			err := fmt.Errorf("ovmigrate: journal move src outside LocalDir: %s", rec.Src)
			setLastError(donePath, safeErr(err))
			return res, err
		}
		if _, serr := os.Lstat(src); serr == nil {
			continue
		} else if !errors.Is(serr, fs.ErrNotExist) {
			err := serr
			setLastError(donePath, safeErr(err))
			return res, err
		}
		dst := filepath.Clean(rec.Dst)
		pb := priorJournal.BackupDir
		if pb == "" {
			pb = strings.TrimSuffix(dst, string(filepath.Separator)+filepath.FromSlash(rec.Rel))
		}
		pb = filepath.Clean(pb)
		if !persona.PathWithinRoot(backupRoot, dst) || !persona.PathWithinRoot(pb, dst) || !persona.PathWithinRoot(backupRoot, pb) {
			err := fmt.Errorf("ovmigrate: journal move dst outside backup root: %s", dst)
			setLastError(donePath, safeErr(err))
			return res, err
		}
		dstB, rerr := os.ReadFile(dst)
		if rerr != nil || sha256HexBytes(dstB) != rec.SHA256 {
			err := fmt.Errorf("ovmigrate: journal completed move verification failed for %s (err=%v)", dst, rerr)
			setLastError(donePath, safeErr(err))
			return res, err
		}
		if priorBackupDir == "" {
			priorBackupDir = pb
		}
		recCopy := rec
		recCopy.Src = src
		recCopy.Dst = dst
		adopted = append(adopted, recCopy)
		adoptedDstByRel[rec.Rel] = dst
	}

	allRels, legacyMoveRels, err := collectLocalArchiveRels(opts)
	if err != nil {
		setLastError(donePath, safeErr(err))
		return res, err
	}
	if len(adopted) > 0 {
		seenRel := map[string]bool{}
		for _, r := range allRels {
			seenRel[r] = true
		}
		for _, a := range adopted {
			if !seenRel[a.Rel] {
				allRels = append(allRels, a.Rel)
				seenRel[a.Rel] = true
			}
		}
		sort.Strings(allRels)
	}

	cfgHash := migrateCfgHash(opts)
	cacheDir := persona.SnapshotCacheDirForConfig(opts.DataDir, opts.BaseURL, opts.Account, opts.User, opts.APIKey)
	ast := &persona.ArchiveStore{
		Client:    opts.Store,
		Paths:     opts.Paths,
		Namespace: opts.BaseURL + "\n" + cfgHash,
		DataDir:   opts.DataDir,
		Home:      mirrorHomeForMigrate(opts),
		CacheDir:  cacheDir,
		CfgHash:   cfgHash,
	}

	rootURIFromRel := func(uri, rel string) string {
		return strings.TrimSuffix(uri, "/"+rel)
	}

	beforeUpload := opts.BeforeUpload
	if beforeUpload == nil {
		beforeUpload = opts.BeforeFinalize
	}
	if beforeUpload != nil {
		if err := beforeUpload(); err != nil {
			setLastError(donePath, safeErr(err))
			return res, err
		}
	}

	for _, rel := range allRels {
		src := filepath.Join(opts.LocalDir, filepath.FromSlash(rel))
		if !persona.PathWithinRoot(opts.LocalDir, src) {
			err := errors.New("ovmigrate: local archive path escaped LocalDir")
			setLastError(donePath, safeErr(err))
			return res, err
		}
		b, rerr := os.ReadFile(src)
		if rerr != nil {
			if dstBackup, ok := adoptedDstByRel[rel]; ok && errors.Is(rerr, fs.ErrNotExist) {
				b, rerr = os.ReadFile(dstBackup)
			}
			if rerr != nil {
				setLastError(donePath, safeErr(rerr))
				return res, rerr
			}
		}
		hash := sha256HexBytes(b)
		uri, uerr := opts.Paths.ArchiveFileURI(opts.Scope, rel)
		if uerr != nil {
			setLastError(donePath, safeErr(uerr))
			return res, uerr
		}

		isMirrorRel := rel == "USER.md" || strings.HasPrefix(rel, "people/")
		skippedProgress, didCreate, conflict := false, false, false
		uerr = func() error {
			unlock := persona.LockArchiveURI(uri)
			defer unlock()

			if fp, ok := p.Files[rel]; ok && fp.SHA256 == hash && (fp.Status == "uploaded" || fp.Status == "exists") {
				_, found, verr := opts.Store.ReadFile(ctx, uri)
				if verr != nil {
					return verr
				}
				if found {
					skippedProgress = true
					return nil
				}
			}
			created, fc, werr := writeIfAbsentStore(ctx, opts.Store, rootURIFromRel(uri, rel), uri, string(b), []string{"source=alma-migrated"}, true)
			if werr != nil {
				return werr
			}
			mirror := isMirrorRel
			isConflict := !created && isMirrorRel && fc.Content != string(b)
			if isConflict {
				mirror = false
				conflict = true
			}
			if cerr := ast.PublishConfirmedUnlocked(opts.Scope, rel, fc.Content, fc.TimestampVersion, uri, mirror); cerr != nil {
				return cerr
			}
			didCreate = created
			return nil
		}()
		if uerr != nil {
			setLastError(donePath, safeErr(uerr))
			return res, uerr
		}
		if skippedProgress {
			res.SkippedExistingFiles++
			continue
		}
		if didCreate {
			res.UploadedFiles++
			p.Files[rel] = fileProgress{SHA256: hash, URI: uri, Status: "uploaded"}
		} else {
			res.SkippedExistingFiles++
			p.Files[rel] = fileProgress{SHA256: hash, URI: uri, Status: "exists"}
			if conflict {
				res.ConflictFiles++
			}
		}
		if serr := saveProgress(); serr != nil {
			setLastError(donePath, safeErr(serr))
			return res, serr
		}
	}

	memRows, merr := opts.localMemories()
	if merr != nil {
		setLastError(donePath, safeErr(merr))
		return res, merr
	}
	type memItem struct {
		hash, content, uri string
	}
	var items []memItem
	seenHash := map[string]bool{}
	wantBot := ""
	if opts.Scope.Kind == memscope.ScopeBot {
		wantBot = turnauth.NormalizeBotID(opts.Scope.BotID)
	}
	for _, r := range memRows {
		if isActivityMeta(r.Metadata) {
			continue
		}
		b := strings.TrimSpace(r.BotID)
		if b == "" {
			b = botFromMeta(r.Metadata)
		}
		if b == "alma" {
			b = ""
		}
		if b != wantBot {
			continue
		}
		if strings.TrimSpace(r.UserID) != "" || userIDFromMeta(r.Metadata) != "" {
			res.SkippedUserScoped++
			continue
		}
		if isTemporaryOrExpiringMeta(r.Metadata) {
			res.SkippedTemporary++
			continue
		}
		c := strings.TrimSpace(r.Content)
		if c == "" {
			continue
		}
		sum := sha256.Sum256([]byte("mig1\n" + wantBot + "\n" + c))
		h := hex.EncodeToString(sum[:])
		if seenHash[h] {
			continue
		}
		seenHash[h] = true
		items = append(items, memItem{hash: h, content: c, uri: opts.Paths.ExplicitMemoryURI("mig-" + h[:24])})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].hash < items[j].hash })

	memTags := []string{"source=alma", "alma-migrated=true"}
	if wantBot != "" {
		memTags = append(memTags, "bot="+wantBot)
	}
	explicitRoot := strings.TrimRight(opts.Paths.ExplicitDirURI(), "/")
	dirty := false
	for i, it := range items {
		if u, ok := p.Memories[it.hash]; ok && u != "" {
			_, found, verr := opts.Store.ReadFile(ctx, u)
			if verr != nil {
				setLastError(donePath, safeErr(verr))
				return res, verr
			}
			if found {
				res.SkippedExistingMemories++
				continue
			}
		}
		created, _, werr := writeIfAbsentStore(ctx, opts.Store, explicitRoot, it.uri, it.content, memTags, true)
		if werr != nil {
			_ = saveProgress()
			setLastError(donePath, safeErr(werr))
			return res, werr
		}
		if created {
			res.ImportedMemories++
		} else {
			res.SkippedExistingMemories++
		}
		p.Memories[it.hash] = it.uri
		dirty = true
		if (i+1)%25 == 0 && dirty {
			if serr := saveProgress(); serr != nil {
				setLastError(donePath, safeErr(serr))
				return res, serr
			}
			dirty = false
		}
	}
	if dirty {
		if serr := saveProgress(); serr != nil {
			setLastError(donePath, safeErr(serr))
			return res, serr
		}
	}
	uris := make([]string, 0, len(p.Memories))
	for _, u := range p.Memories {
		uris = append(uris, u)
	}
	sort.Strings(uris)
	res.MemoryURIs = uris

	moveFn := opts.MoveFn
	if moveFn == nil {
		moveFn = moveFileVerify
	}
	now := opts.now().UTC().Format("20060102T150405Z")
	var moves []string
	for _, rel := range legacyMoveRels {
		src := filepath.Join(opts.LocalDir, filepath.FromSlash(rel))
		if regularFile(src) {
			moves = append(moves, rel)
		}
	}
	hasMovesWork := len(moves) > 0 || len(adopted) > 0
	if opts.BeforeFinalize != nil {
		if err := opts.BeforeFinalize(); err != nil {
			setLastError(donePath, safeErr(err))
			return res, err
		}
	}
	var rollbackAll func(cause error) (Result, error)
	if hasMovesWork {
		if err := os.MkdirAll(backupRoot, 0o755); err != nil {
			setLastError(donePath, safeErr(err))
			return res, err
		}
		backupDir := priorBackupDir
		if backupDir == "" {
			base := filepath.Join(backupRoot, now)
			backupDir = base
			for n := 1; ; n++ {
				err := os.Mkdir(backupDir, 0o755)
				if err == nil {
					break
				}
				if !errors.Is(err, fs.ErrExist) {
					setLastError(donePath, safeErr(err))
					return res, err
				}
				backupDir = base + "-" + strconv.Itoa(n)
			}
		} else if err := os.MkdirAll(backupDir, 0o755); err != nil {
			setLastError(donePath, safeErr(err))
			return res, err
		}
		journal := make([]moveRecord, 0, len(adopted)+len(moves))
		journal = append(journal, adopted...)
		for _, rel := range moves {
			src := filepath.Join(opts.LocalDir, filepath.FromSlash(rel))
			dst := filepath.Join(backupDir, filepath.FromSlash(rel))
			b, rerr := os.ReadFile(src)
			if rerr != nil {
				setLastError(donePath, safeErr(rerr))
				return res, rerr
			}
			journal = append(journal, moveRecord{Rel: rel, Src: src, Dst: dst, SHA256: sha256HexBytes(b), Done: false})
		}
		if err := writeMovesJournal(journalPath, backupDir, journal); err != nil {
			setLastError(donePath, safeErr(err))
			return res, err
		}
		res.BackupDir = backupDir
		rollbackAll = func(cause error) (Result, error) {
			rbErr := rollbackMoves(journal, len(journal)-1, journalPath, backupDir)
			err := cause
			if rbErr != nil {
				err = errors.Join(cause, rbErr)
			}
			setLastError(donePath, safeErr(err))
			return res, err
		}
		for i := range journal {
			if journal[i].Done {
				continue
			}
			dst := journal[i].Dst
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return rollbackAll(err)
			}
			if err := moveFn(journal[i].Src, dst); err != nil {
				_ = os.Remove(dst)
				return rollbackAll(err)
			}
			journal[i].Done = true
			if err := writeMovesJournal(journalPath, backupDir, journal); err != nil {
				return rollbackAll(err)
			}
		}
	}

	if opts.BeforeFinalize != nil {
		if err := opts.BeforeFinalize(); err != nil {
			if rollbackAll != nil {
				return rollbackAll(err)
			}
			setLastError(donePath, safeErr(err))
			return res, err
		}
	}

	d := doneDoc{
		Done:        true,
		CompletedAt: opts.now().UTC().Format("2006-01-02T15:04:05.000Z"),
		ScopeKey:    scopeStateName(opts),
		BackupDir:   res.BackupDir,
		Files:       len(allRels),
		Memories:    len(p.Memories),
	}
	if err := writeJSONAtomic(donePath, d); err != nil {
		if rollbackAll != nil {
			return rollbackAll(err)
		}
		setLastError(donePath, safeErr(err))
		return res, err
	}
	if hasMovesWork {
		if rerr := os.Remove(journalPath); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			log.Printf("[ovmigrate] warning: completed migration but could not remove .moves.json journal %s: %v", journalPath, rerr)
		}
	}
	res.Done = true
	return res, nil
}

func safeErr(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

type lsItem struct {
	URI   string `json:"uri"`
	IsDir bool   `json:"isDir"`
}

func (o ExportOptions) listArchiveRels(ctx context.Context, rootURI string) ([]string, error) {
	q := url.Values{"uri": {rootURI}, "recursive": {"true"}}
	endpoint := strings.TrimRight(o.BaseURL, "/") + "/api/v1/fs/ls?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", o.APIKey)
	req.Header.Set("Accept", "application/json")
	if o.Account != "" {
		req.Header.Set("X-OpenViking-Account", o.Account)
	}
	if o.User != "" {
		req.Header.Set("X-OpenViking-User", o.User)
	}
	hc := o.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, errors.New("openviking: fs/ls transport error")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, errors.New("openviking: fs/ls read error")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("openviking: fs/ls failed: HTTP " + strconv.Itoa(resp.StatusCode))
	}
	var env struct {
		Status string   `json:"status"`
		Result []lsItem `json:"result"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Status != "ok" {
		return nil, errors.New("openviking: fs/ls decode failed")
	}
	prefix := rootURI + "/"
	var rels []string
	for _, it := range env.Result {
		if it.IsDir || !strings.HasPrefix(it.URI, prefix) {
			continue
		}
		rel := strings.TrimPrefix(it.URI, prefix)
		if _, err := o.Paths.ArchiveFileURI(o.Scope, rel); err != nil {
			continue
		}
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	return rels, nil
}

func ensureSafeExportParents(absDir, parentDir, realRoot string) error {
	if !persona.PathWithinRoot(absDir, parentDir) {
		return errors.New("ovmigrate export: parent outside export dir")
	}
	relParent, err := filepath.Rel(absDir, parentDir)
	if err != nil {
		return err
	}
	cur := absDir
	if relParent != "." {
		for _, part := range strings.Split(relParent, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			cur = filepath.Join(cur, part)
			st, lerr := os.Lstat(cur)
			if lerr == nil {
				if st.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("ovmigrate export: parent component is a symlink: %s", cur)
				}
				if !st.IsDir() {
					return fmt.Errorf("ovmigrate export: parent component is not a directory: %s", cur)
				}
				continue
			}
			if !errors.Is(lerr, fs.ErrNotExist) {
				return lerr
			}
			if err := os.Mkdir(cur, 0o755); err != nil {
				if !errors.Is(err, fs.ErrExist) {
					return err
				}
			}
		}
	}
	realParent, err := filepath.EvalSymlinks(parentDir)
	if err != nil {
		return err
	}
	if !persona.PathWithinRoot(realRoot, realParent) {
		return errors.New("ovmigrate export: resolved parent escaped real export root")
	}
	return nil
}

func writeExportCanonical(realRoot, rel string, data []byte) error {
	lexParent := filepath.Join(realRoot, filepath.FromSlash(filepath.Dir(rel)))
	if err := ensureSafeExportParents(realRoot, lexParent, realRoot); err != nil {
		return err
	}
	realParent, err := filepath.EvalSymlinks(lexParent)
	if err != nil {
		return err
	}
	if !persona.PathWithinRoot(realRoot, realParent) {
		return errors.New("ovmigrate export: resolved parent escaped real export root")
	}
	// I/O below touches only realParent (zero symlink components) after final containment verification.
	f, err := os.CreateTemp(realParent, ".ov-export-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(realParent, filepath.Base(filepath.FromSlash(rel))))
}

func Export(ctx context.Context, opts ExportOptions) (ExportResult, error) {
	out := ExportResult{Files: []string{}}
	if opts.Store == nil || strings.TrimSpace(opts.Dir) == "" || strings.TrimSpace(opts.BaseURL) == "" {
		return out, errors.New("ovmigrate export: Store, Dir and BaseURL are required")
	}
	absDir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return out, err
	}
	if st, lerr := os.Lstat(absDir); lerr == nil && st.Mode()&os.ModeSymlink != 0 {
		return out, errors.New("ovmigrate export: export dir itself is a symlink")
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return out, err
	}
	realRoot, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return out, err
	}
	memURI, err := opts.Paths.ArchiveFileURI(opts.Scope, "MEMORY.md")
	if err != nil {
		return out, err
	}
	rootURI := strings.TrimSuffix(memURI, "/MEMORY.md")
	rels, err := opts.listArchiveRels(ctx, rootURI)
	if err != nil {
		return out, err
	}
	for _, rel := range rels {
		if _, verr := opts.Paths.ArchiveFileURI(opts.Scope, rel); verr != nil {
			return out, verr
		}
		dst := filepath.Join(realRoot, filepath.FromSlash(rel))
		if !persona.PathWithinRoot(realRoot, dst) {
			return out, errors.New("ovmigrate export: target path outside export dir")
		}
		uri := rootURI + "/" + rel
		fc, found, rerr := opts.Store.ReadFile(ctx, uri)
		if rerr != nil {
			return out, rerr
		}
		if !found {
			continue
		}
		if werr := writeExportCanonical(realRoot, rel, []byte(fc.Content)); werr != nil {
			return out, werr
		}
		out.Files = append(out.Files, rel)
		out.Bytes += int64(len(fc.Content))
	}
	out.Dir = absDir
	return out, nil
}
