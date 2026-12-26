package ovmigrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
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
)

type FileStore interface {
	ReadFile(ctx context.Context, uri string) (openviking.FileContent, bool, error)
	WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error)
	StatFile(ctx context.Context, uri string) (openviking.FileStat, bool, error)
	DeleteFile(ctx context.Context, uri string, recursive bool) error
}

type MemoryRow struct {
	ID       string
	Content  string
	Metadata string
	BotID    string
}

type Options struct {
	Store             FileStore
	Paths             memscope.Paths
	Scope             memscope.Scope
	LocalDir          string
	DataDir           string
	ScopeKey          string
	BaseURL           string
	APIKey            string
	Account           string
	User              string
	HTTPClient        *http.Client
	DB                *sql.DB
	ListLocalMemories func() ([]MemoryRow, error)
	Now               func() time.Time
}

type Result struct {
	Done                 bool
	Skipped              bool
	UploadedFiles        int
	SkippedExistingFiles int
	ImportedMemories     int
	BackupDir            string
	DonePath             string
	MemoryURIs           []string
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

func scopeStateName(opts Options) string {
	if opts.ScopeKey != "" {
		return opts.ScopeKey
	}
	switch opts.Scope.Kind {
	case memscope.ScopeBot:
		return "bot-" + opts.Scope.BotID
	case memscope.ScopeWorkspace:
		sum := sha256.Sum256([]byte(opts.Scope.WorkspacePath))
		return "ws-" + hex.EncodeToString(sum[:])[:16]
	default:
		return "default"
	}
}

func DonePath(opts Options) string {
	return filepath.Join(opts.DataDir, "ov-migration", scopeStateName(opts)+".json")
}

func ProgressPath(opts Options) string {
	return filepath.Join(opts.DataDir, "ov-migration", scopeStateName(opts)+".progress.json")
}

var (
	stateMu    sync.Mutex
	runLocks   = map[string]*sync.Mutex{}
	running    = map[string]bool{}
	lastErrors = map[string]string{}
)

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

func loadProgress(path string) progressDoc {
	p := progressDoc{Files: map[string]fileProgress{}, Memories: map[string]string{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &p)
	}
	if p.Files == nil {
		p.Files = map[string]fileProgress{}
	}
	if p.Memories == nil {
		p.Memories = map[string]string{}
	}
	return p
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
	p := loadProgress(ProgressPath(opts))
	stateMu.Lock()
	r := running[key]
	le := lastErrors[key]
	stateMu.Unlock()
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

func (o Options) localMemories() ([]MemoryRow, error) {
	if o.ListLocalMemories != nil {
		return o.ListLocalMemories()
	}
	if o.DB == nil {
		return nil, nil
	}
	rows, err := o.DB.Query(`SELECT id, content, metadata FROM memories`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemoryRow
	for rows.Next() {
		var r MemoryRow
		if err := rows.Scan(&r.ID, &r.Content, &r.Metadata); err != nil {
			return nil, err
		}
		r.BotID = botFromMeta(r.Metadata)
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

func Migrate(ctx context.Context, opts Options) (Result, error) {
	donePath := DonePath(opts)
	res := Result{DonePath: donePath}
	if opts.Store == nil || opts.LocalDir == "" || opts.DataDir == "" {
		return res, errors.New("ovmigrate: Store, LocalDir and DataDir are required")
	}
	mu := lockForKey(donePath)
	mu.Lock()
	defer mu.Unlock()

	if d, ok := readDone(donePath); ok {
		p := loadProgress(ProgressPath(opts))
		uris := make([]string, 0, len(p.Memories))
		for _, u := range p.Memories {
			uris = append(uris, u)
		}
		sort.Strings(uris)
		res.Done = true
		res.Skipped = true
		res.MemoryURIs = uris
		res.BackupDir = d.BackupDir
		res.ImportedMemories = d.Memories
		res.UploadedFiles = len(p.Files)
		return res, nil
	}

	setRunning(donePath, true)
	defer setRunning(donePath, false)
	setLastError(donePath, "")

	p := loadProgress(ProgressPath(opts))
	saveProgress := func() error { return writeJSONAtomic(ProgressPath(opts), p) }

	allRels, legacyMoveRels, err := collectLocalArchiveRels(opts)
	if err != nil {
		setLastError(donePath, safeErr(err))
		return res, err
	}

	ast := &persona.ArchiveStore{
		Client:    opts.Store,
		Paths:     opts.Paths,
		Namespace: opts.BaseURL,
		DataDir:   opts.DataDir,
	}

	for _, rel := range allRels {
		src := filepath.Join(opts.LocalDir, filepath.FromSlash(rel))
		b, rerr := os.ReadFile(src)
		if rerr != nil {
			setLastError(donePath, safeErr(rerr))
			return res, rerr
		}
		sum := sha256.Sum256(b)
		hash := hex.EncodeToString(sum[:])
		if fp, ok := p.Files[rel]; ok && fp.SHA256 == hash && (fp.Status == "uploaded" || fp.Status == "exists") {
			res.SkippedExistingFiles++
			continue
		}
		uri, uerr := opts.Paths.ArchiveFileURI(opts.Scope, rel)
		if uerr != nil {
			setLastError(donePath, safeErr(uerr))
			return res, uerr
		}
		existing, found, rerr := opts.Store.ReadFile(ctx, uri)
		if rerr != nil {
			setLastError(donePath, safeErr(rerr))
			return res, rerr
		}
		if found {
			if cerr := ast.ConfirmLocal(opts.Scope, rel, existing.Content, existing.TimestampVersion, uri); cerr != nil {
				setLastError(donePath, safeErr(cerr))
				return res, cerr
			}
			p.Files[rel] = fileProgress{SHA256: hash, URI: uri, Status: "exists"}
			res.SkippedExistingFiles++
		} else {
			wfc, werr := opts.Store.WriteFile(ctx, uri, string(b), "create", []string{"source=alma-migrated"}, true, nil)
			if werr != nil {
				setLastError(donePath, safeErr(werr))
				return res, werr
			}
			if cerr := ast.ConfirmLocal(opts.Scope, rel, wfc.Content, wfc.TimestampVersion, uri); cerr != nil {
				setLastError(donePath, safeErr(cerr))
				return res, cerr
			}
			p.Files[rel] = fileProgress{SHA256: hash, URI: uri, Status: "uploaded"}
			res.UploadedFiles++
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
		wantBot = opts.Scope.BotID
	}
	for _, r := range memRows {
		if isActivityMeta(r.Metadata) {
			continue
		}
		b := r.BotID
		if b == "" {
			b = botFromMeta(r.Metadata)
		}
		if b != wantBot {
			continue
		}
		c := strings.TrimSpace(r.Content)
		if c == "" {
			continue
		}
		sum := sha256.Sum256([]byte(c))
		h := hex.EncodeToString(sum[:])
		if seenHash[h] {
			continue
		}
		seenHash[h] = true
		items = append(items, memItem{hash: h, content: c, uri: opts.Paths.ExplicitMemoryURI("mig-" + h[:24])})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].hash < items[j].hash })

	memTags := []string{"source=alma", "alma-migrated=true"}
	if opts.Scope.Kind == memscope.ScopeBot && opts.Scope.BotID != "" {
		memTags = append(memTags, "bot="+opts.Scope.BotID)
	}
	dirty := false
	for i, it := range items {
		if u, ok := p.Memories[it.hash]; ok && u != "" {
			continue
		}
		_, found, rerr := opts.Store.ReadFile(ctx, it.uri)
		if rerr != nil {
			setLastError(donePath, safeErr(rerr))
			return res, rerr
		}
		if !found {
			if _, werr := opts.Store.WriteFile(ctx, it.uri, it.content, "create", memTags, true, nil); werr != nil {
				_ = saveProgress()
				setLastError(donePath, safeErr(werr))
				return res, werr
			}
			res.ImportedMemories++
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

	backupDir := ""
	now := opts.now().UTC().Format("20060102T150405Z")
	var moves []string
	for _, rel := range legacyMoveRels {
		if regularFile(filepath.Join(opts.LocalDir, filepath.FromSlash(rel))) {
			moves = append(moves, rel)
		}
	}
	if len(moves) > 0 {
		if err := os.MkdirAll(filepath.Join(opts.DataDir, "ov-backup"), 0o755); err != nil {
			setLastError(donePath, safeErr(err))
			return res, err
		}
		base := filepath.Join(opts.DataDir, "ov-backup", now)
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
		for _, rel := range moves {
			src := filepath.Join(opts.LocalDir, filepath.FromSlash(rel))
			dst := filepath.Join(backupDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				setLastError(donePath, safeErr(err))
				return res, err
			}
			if err := moveFileVerify(src, dst); err != nil {
				setLastError(donePath, safeErr(err))
				return res, err
			}
		}
	}

	d := doneDoc{
		Done:        true,
		CompletedAt: opts.now().UTC().Format("2006-01-02T15:04:05.000Z"),
		ScopeKey:    scopeStateName(opts),
		BackupDir:   backupDir,
		Files:       len(allRels),
		Memories:    len(p.Memories),
	}
	if err := writeJSONAtomic(donePath, d); err != nil {
		setLastError(donePath, safeErr(err))
		return res, err
	}
	res.Done = true
	res.BackupDir = backupDir
	res.ImportedMemories = len(p.Memories)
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

func Export(ctx context.Context, opts ExportOptions) (ExportResult, error) {
	out := ExportResult{Files: []string{}}
	if opts.Store == nil || strings.TrimSpace(opts.Dir) == "" || strings.TrimSpace(opts.BaseURL) == "" {
		return out, errors.New("ovmigrate export: Store, Dir and BaseURL are required")
	}
	absDir, err := filepath.Abs(opts.Dir)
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
		uri := rootURI + "/" + rel
		fc, found, rerr := opts.Store.ReadFile(ctx, uri)
		if rerr != nil {
			return out, rerr
		}
		if !found {
			continue
		}
		dst := filepath.Join(absDir, filepath.FromSlash(rel))
		if werr := writeBytesAtomic(dst, []byte(fc.Content)); werr != nil {
			return out, werr
		}
		out.Files = append(out.Files, rel)
		out.Bytes += int64(len(fc.Content))
	}
	out.Dir = absDir
	return out, nil
}
