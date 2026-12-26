package persona

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/store"
)

type FileResult struct {
	Content string
	Err     error // nil 表示成功读到（含空文件）；ErrNotFound 表示 404
}
type BatchReader interface {
	ReadBatch(ctx context.Context, uris []string) map[string]FileResult
}

type OVDeps struct {
	Reader   BatchReader
	Paths    memscope.Paths // 只依赖纯值包 memscope，persona 与 openviking 互不 import
	Timeout  time.Duration  // 默认 800ms
	CacheDir string         // ALMA_DATA_DIR/ov-cache/<scopeKey>，快照目录
}

type OVLoadResult struct {
	Context  *Context
	Degraded bool // 仅用于日志/状态，不写进 Context 任何 prompt 字段
}

var ErrNotFound = errors.New("persona: openviking file not found")

const (
	defaultOVPersonaTimeout = 800 * time.Millisecond
	ovSnapshotManifestName  = "ov-snapshot.json"
)

type ovSnapEntry struct {
	Content string `json:"content"`
	Found   bool   `json:"found"`
}

type ovCandidate struct {
	key   string
	scope memscope.Scope
	rel   string
	uri   string
	ok    bool
}

func ovSnapKey(s memscope.Scope, rel string) string {
	return strconv.Itoa(int(s.Kind)) + "|" + s.BotID + "|" + s.WorkspacePath + "|" + rel
}

type errorBatchReader struct{ err error }

func (e errorBatchReader) ReadBatch(_ context.Context, uris []string) map[string]FileResult {
	out := make(map[string]FileResult, len(uris))
	for _, u := range uris {
		out[u] = FileResult{Err: e.err}
	}
	return out
}

type ovClientBatchReader struct {
	client *openviking.Client
}

func NewOVBatchReader(c *openviking.Client) BatchReader {
	return ovClientBatchReader{client: c}
}

func (r ovClientBatchReader) ReadBatch(ctx context.Context, uris []string) map[string]FileResult {
	var wg sync.WaitGroup
	var mu sync.Mutex
	out := make(map[string]FileResult, len(uris))
	sem := make(chan struct{}, 16)
	for _, u := range uris {
		wg.Add(1)
		go func(uri string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			fc, found, err := r.client.ReadFile(ctx, uri)
			var fr FileResult
			switch {
			case err != nil:
				fr = FileResult{Err: err}
			case !found:
				fr = FileResult{Err: ErrNotFound}
			default:
				fr = FileResult{Content: fc.Content}
			}
			mu.Lock()
			out[uri] = fr
			mu.Unlock()
		}(u)
	}
	wg.Wait()
	return out
}

func resolvePersonaBotID(req Request) string {
	if b := strings.TrimSpace(req.BotID); b != "" && b != "alma" {
		return b
	}
	if md := strings.TrimSpace(req.MemoryDir); md != "" {
		clean := filepath.Clean(md)
		if filepath.Base(filepath.Dir(clean)) == "bots" {
			return filepath.Base(clean)
		}
	}
	if sp := strings.TrimSpace(req.SoulPath); sp != "" {
		dir := filepath.Dir(sp)
		if filepath.Base(filepath.Dir(dir)) == "bots" {
			return filepath.Base(dir)
		}
	}
	return ""
}

func memoryScopeForReq(req Request) memscope.Scope {
	if b := resolvePersonaBotID(req); b != "" {
		return memscope.Scope{Kind: memscope.ScopeBot, BotID: b}
	}
	return memscope.Scope{Kind: memscope.ScopeDefault}
}

func CacheDirForRequest(dataDir string, req Request) string {
	return ArchiveScopeCacheDir(dataDir, memoryScopeForReq(req))
}

func LoadOV(ctx context.Context, req Request, deps OVDeps) (OVLoadResult, error) {
	home, err := homeDir()
	if err != nil {
		return OVLoadResult{}, err
	}
	cfg := filepath.Join(home, ".config", "alma")
	if req.Isolated {
		c := &Context{OwnerName: "the owner"}
		c.loadSecurity(cfg)
		return OVLoadResult{Context: c, Degraded: false}, nil
	}

	memScope := memoryScopeForReq(req)
	cacheDir := deps.CacheDir
	if cacheDir == "" {
		cacheDir = ArchiveScopeCacheDir(ResolveDataDir(), memScope)
	}
	dataDir := DataDirFromCacheDir(cacheDir)

	var userCands []ovCandidate
	addCand := func(s memscope.Scope, rel string) ovCandidate {
		u, uerr := deps.Paths.ArchiveFileURI(s, rel)
		return ovCandidate{key: ovSnapKey(s, rel), scope: s, rel: rel, uri: u, ok: uerr == nil}
	}
	if memScope.Kind == memscope.ScopeBot {
		userCands = append(userCands, addCand(memScope, "USER.md"))
	}
	if req.WorkspacePath != "" {
		userCands = append(userCands, addCand(memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: req.WorkspacePath}, "USER.md"))
	}
	userCands = append(userCands, addCand(memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md"))

	cands := append([]ovCandidate(nil), userCands...)
	cands = append(cands, addCand(memScope, "MEMORY.md"))
	if req.Today != "" {
		cands = append(cands, addCand(memScope, "memory/"+req.Today+".md"))
	}
	if req.Yesterday != "" {
		cands = append(cands, addCand(memScope, "memory/"+req.Yesterday+".md"))
	}

	budget := deps.Timeout
	if budget <= 0 {
		budget = defaultOVPersonaTimeout
	}

	vals := map[string]FileResult{}
	degraded := false
	allOK := deps.Reader != nil
	var uris []string
	for _, c := range cands {
		if !c.ok {
			allOK = false
			break
		}
		uris = append(uris, c.uri)
	}

	if !allOK {
		degraded = true
	} else {
		bctx, cancel := context.WithTimeout(ctx, budget)
		ch := make(chan map[string]FileResult, 1)
		go func() { ch <- deps.Reader.ReadBatch(bctx, uris) }()
		select {
		case got := <-ch:
			if bctx.Err() != nil {
				degraded = true
			}
			for _, c := range cands {
				fr, found := got[c.uri]
				if !found {
					fr = FileResult{Err: errors.New("openviking batch omitted uri")}
				}
				if fr.Err != nil {
					if errors.Is(fr.Err, ErrNotFound) || errors.Is(fr.Err, fs.ErrNotExist) {
						fr = FileResult{Err: ErrNotFound}
					} else {
						degraded = true
					}
				}
				vals[c.key] = fr
			}
		case <-bctx.Done():
			degraded = true
		}
		cancel()
	}

	if degraded {
		vals = snapshotValsFromDisk(cacheDir, cands)
	} else {
		if perr := persistHealthyOVSnapshot(home, dataDir, cacheDir, cands, vals); perr != nil {
			log.Printf("[persona] OV snapshot persist warning: %v", perr)
		}
	}

	c := &Context{}
	if err := assembleOVInto(c, cfg, req, memScope, cacheDir, userCands, vals); err != nil {
		return OVLoadResult{}, err
	}
	return OVLoadResult{Context: c, Degraded: degraded}, nil
}

func assembleOVInto(c *Context, cfg string, req Request, memScope memscope.Scope, cacheDir string, userCands []ovCandidate, vals map[string]FileResult) error {
	owner := map[string]string{}
	botSelected := false
	for _, uc := range userCands {
		fr, ok := vals[uc.key]
		if !ok || fr.Err != nil {
			continue
		}
		content := jsonx.TrimJS(fr.Content)
		if content == "" {
			continue
		}
		head := userText
		if uc.scope.Kind == memscope.ScopeBot {
			head = botUserText
			botSelected = true
		}
		c.UserContext = fill(head, "${userContent}", content)
		if m := frontRE.FindStringSubmatch(content); m != nil {
			for _, line := range strings.Split(m[1], "\n") {
				if lm := ownerLineRE.FindStringSubmatch(line); lm != nil && lm[1] != "__proto__" {
					owner[lm[1]] = lm[2]
				}
			}
		}
		break
	}
	c.OwnerName = "the owner"
	if n := owner["name"]; n != "" {
		c.OwnerName = n
	}
	c.UserMdMissing = len(owner) == 0 && !botSelected

	var parts []string
	memSnap := filepath.Join(cacheDir, "MEMORY.md")
	if fr, ok := vals[ovSnapKey(memScope, "MEMORY.md")]; ok && fr.Err == nil {
		content := jsonx.TrimJS(fr.Content)
		if (content != "" && !strings.HasPrefix(content, "# MEMORY.md")) || strings.Count(content, "\n")+1 > 4 {
			parts = append(parts, "## Long-term Memory ("+memSnap+")\n"+content)
		}
	}
	for _, d := range [][2]string{{"Today", req.Today}, {"Yesterday", req.Yesterday}} {
		if d[1] == "" {
			continue
		}
		fr, ok := vals[ovSnapKey(memScope, "memory/"+d[1]+".md")]
		if !ok || fr.Err != nil {
			continue
		}
		if content := jsonx.TrimJS(fr.Content); content != "" {
			p := filepath.Join(cacheDir, "memory", d[1]+".md")
			tail, err := tailOfDailyNote(content, dailyMax[d[0]], p)
			if err != nil {
				tail = tailDailyNoteSafe(content, dailyMax[d[0]], p)
			}
			parts = append(parts, "## "+d[0]+"'s Notes ("+d[1]+")\n"+tail)
		}
	}
	if len(parts) > 0 {
		head := fileMemoryOVText
		if memScope.Kind == memscope.ScopeBot {
			head = botFileMemoryOVText
		}
		c.FileMemoryContext = fill(head, "${today}", req.Today, "${parts}", strings.Join(parts, "\n\n"))
	}

	if err := c.loadSoul(cfg, req.SoulPath); err != nil {
		return err
	}
	c.loadSecurity(cfg)
	c.loadSelfies(cfg)
	if err := c.loadTasks(cfg); err != nil {
		return err
	}
	return c.loadTravel(cfg)
}

func tailDailyNoteSafe(content string, max int, path string) string {
	if max <= 0 {
		max = 1
	}
	u := utf16.Encode([]rune(content))
	if len(u) <= max {
		return content
	}
	start := len(u) - max
	tail := u[start:]
	for i, x := range tail {
		if x == '\n' {
			if i < len(tail)-1 {
				start += i + 1
			}
			break
		}
	}
	for start < len(u) && u[start] >= 0xdc00 && u[start] <= 0xdfff {
		start++
	}
	tail = u[start:]
	dropped := len(u) - len(tail)
	return "[Earlier entries (" + strconv.Itoa(dropped) + " characters) are left out; read " + path +
		" if you need them, and move anything worth keeping into MEMORY.md.]\n" + string(utf16.Decode(tail))
}

func persistHealthyOVSnapshot(home, dataDir, cacheDir string, cands []ovCandidate, vals map[string]FileResult) error {
	manifestMu.Lock()
	defer manifestMu.Unlock()
	entries := readOVSnapManifest(cacheDir)
	for _, c := range cands {
		fr := vals[c.key]
		found := fr.Err == nil
		entries[c.key] = ovSnapEntry{Content: fr.Content, Found: found}
		if c.rel == "MEMORY.md" || strings.HasPrefix(c.rel, "memory/") {
			p := filepath.Join(cacheDir, filepath.FromSlash(c.rel))
			if found {
				if err := writeFileAtomic(p, []byte(fr.Content), 0o644); err != nil {
					return err
				}
			} else {
				if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
		}
	}
	if err := writeOVSnapManifest(cacheDir, entries); err != nil {
		return err
	}
	var firstErr error
	for _, c := range cands {
		if c.rel != "USER.md" {
			continue
		}
		fr := vals[c.key]
		if err := syncUserMirrorSidecar(home, dataDir, c.scope, c.rel, fr.Content, fr.Err == nil, c.uri, 0); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func snapshotValsFromDisk(cacheDir string, cands []ovCandidate) map[string]FileResult {
	manifestMu.Lock()
	entries := readOVSnapManifest(cacheDir)
	manifestMu.Unlock()
	vals := make(map[string]FileResult, len(cands))
	for _, c := range cands {
		if e, ok := entries[c.key]; ok {
			if e.Found {
				vals[c.key] = FileResult{Content: e.Content}
			} else {
				vals[c.key] = FileResult{Err: ErrNotFound}
			}
			continue
		}
		if c.rel == "MEMORY.md" || strings.HasPrefix(c.rel, "memory/") {
			if b, err := os.ReadFile(filepath.Join(cacheDir, filepath.FromSlash(c.rel))); err == nil {
				vals[c.key] = FileResult{Content: string(b)}
				continue
			}
		}
		vals[c.key] = FileResult{Err: ErrNotFound}
	}
	return vals
}

func readOVSnapManifest(cacheDir string) map[string]ovSnapEntry {
	out := map[string]ovSnapEntry{}
	b, err := os.ReadFile(filepath.Join(cacheDir, ovSnapshotManifestName))
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = map[string]ovSnapEntry{}
	}
	return out
}

func writeOVSnapManifest(cacheDir string, m map[string]ovSnapEntry) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(cacheDir, ovSnapshotManifestName), b, 0o644)
}

func DataDirFromCacheDir(cacheDir string) string {
	if cacheDir != "" && filepath.Base(filepath.Dir(cacheDir)) == "ov-cache" {
		return filepath.Dir(filepath.Dir(cacheDir))
	}
	return ResolveDataDir()
}

func ResolveDataDir() string {
	if d := strings.TrimSpace(os.Getenv("ALMA_DATA_DIR")); d != "" {
		return d
	}
	return store.DesktopDataDir()
}

var (
	sharedDBMu sync.RWMutex
	sharedDBFn func() *sql.DB
	envRODBMu  sync.Mutex
	envRODB    = map[string]*sql.DB{}
)

func SetDBFunc(fn func() *sql.DB) {
	sharedDBMu.Lock()
	sharedDBFn = fn
	sharedDBMu.Unlock()
}

func AppDB() *sql.DB {
	sharedDBMu.RLock()
	fn := sharedDBFn
	sharedDBMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// OpenAppDB returns the server's live DB, else dataDir's SQLite read-only when dataDir/ALMA_DATA_DIR is set.
func OpenAppDB(dataDir string) *sql.DB {
	if db := AppDB(); db != nil {
		return db
	}
	d := strings.TrimSpace(dataDir)
	if d == "" {
		d = strings.TrimSpace(os.Getenv("ALMA_DATA_DIR"))
	}
	if d == "" {
		return nil
	}
	p := filepath.Join(d, store.DBFile)
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	envRODBMu.Lock()
	defer envRODBMu.Unlock()
	if db := envRODB[p]; db != nil {
		return db
	}
	db, err := store.OpenReadOnly(p)
	if err != nil {
		return nil
	}
	envRODB[p] = db
	return db
}

func readMemorySettingsObj(db *sql.DB) map[string]any {
	out := map[string]any{}
	if db == nil {
		return out
	}
	var raw string
	if err := db.QueryRow(`SELECT settings_data FROM app_settings WHERE id = 'default'`).Scan(&raw); err != nil {
		return out
	}
	var root map[string]any
	if json.Unmarshal([]byte(raw), &root) != nil || root == nil {
		return out
	}
	m, _ := root["memory"].(map[string]any)
	if m != nil {
		return m
	}
	return out
}

func MemorySourceFromDB(db *sql.DB) string {
	s, _ := readMemorySettingsObj(db)["source"].(string)
	return s
}

type ovSettingsValues struct {
	baseURL, apiKey, account, user string
	personaTimeout                 time.Duration
}

func ovSettingsFromDB(db *sql.DB) ovSettingsValues {
	v := ovSettingsValues{baseURL: "http://127.0.0.1:1933", personaTimeout: defaultOVPersonaTimeout}
	ov, _ := readMemorySettingsObj(db)["openviking"].(map[string]any)
	if ov != nil {
		if s, ok := ov["baseUrl"].(string); ok && strings.TrimSpace(s) != "" {
			v.baseURL = strings.TrimRight(strings.TrimSpace(s), "/")
		}
		if s, ok := ov["apiKey"].(string); ok {
			v.apiKey = s
		}
		if s, ok := ov["account"].(string); ok {
			v.account = s
		}
		if s, ok := ov["user"].(string); ok {
			v.user = s
		}
		if n, ok := ov["personaTimeoutMs"].(float64); ok && n > 0 && n <= 60000 {
			v.personaTimeout = time.Duration(n) * time.Millisecond
		}
	}
	return v
}

type ovResolvedClient struct {
	client   *openviking.Client
	identity bool
	paths    memscope.Paths
	scopeKey string
}

var (
	ovClientMu    sync.Mutex
	ovClientCache = map[ovSettingsValues]*ovResolvedClient{}
)

func ovClientFor(cfg ovSettingsValues) (*openviking.Client, *ovResolvedClient, error) {
	ovClientMu.Lock()
	defer ovClientMu.Unlock()
	if e := ovClientCache[cfg]; e != nil {
		return e.client, e, nil
	}
	c, err := openviking.New(openviking.Config{
		BaseURL: cfg.baseURL,
		APIKey:  cfg.apiKey,
		Account: cfg.account,
		User:    cfg.user,
	})
	if err != nil {
		return nil, nil, err
	}
	if len(ovClientCache) >= 32 {
		for k := range ovClientCache {
			delete(ovClientCache, k)
			break
		}
	}
	e := &ovResolvedClient{client: c}
	ovClientCache[cfg] = e
	return c, e, nil
}

// ResolveOVClient returns a shared OV client and resolved user paths for writes.
func ResolveOVClient(ctx context.Context, db *sql.DB) (*openviking.Client, memscope.Paths, string, error) {
	cfg := ovSettingsFromDB(db)
	c, e, err := ovClientFor(cfg)
	if err != nil {
		return nil, memscope.Paths{}, "", err
	}
	ovClientMu.Lock()
	cached := e.identity
	p := e.paths
	sk := e.scopeKey
	ovClientMu.Unlock()
	if cached {
		return c, p, sk, nil
	}
	id, err := c.Identity(ctx)
	if err != nil {
		return nil, memscope.Paths{}, "", err
	}
	ovClientMu.Lock()
	e.identity = true
	e.paths = memscope.Paths{UserID: id.UserID}
	e.scopeKey = cfg.baseURL + "\n" + id.AccountID + "\n" + id.UserID
	p, sk = e.paths, e.scopeKey
	ovClientMu.Unlock()
	return c, p, sk, nil
}

func OVDepsForDB(ctx context.Context, db *sql.DB, cacheDir string) (OVDeps, error) {
	if db == nil {
		return OVDeps{}, errors.New("persona: database is nil")
	}
	cfg := ovSettingsFromDB(db)
	c, e, err := ovClientFor(cfg)
	if err != nil {
		return OVDeps{}, err
	}
	start := time.Now()
	deadline := start.Add(cfg.personaTimeout)
	ovClientMu.Lock()
	known := e.identity
	p := e.paths
	ovClientMu.Unlock()
	if known {
		return OVDeps{
			Reader:   NewOVBatchReader(c),
			Paths:    p,
			Timeout:  cfg.personaTimeout,
			CacheDir: cacheDir,
		}, nil
	}
	idCtx, cancel := context.WithDeadline(ctx, deadline)
	id, ierr := c.Identity(idCtx)
	cancel()
	if ierr == nil {
		ovClientMu.Lock()
		e.identity = true
		e.paths = memscope.Paths{UserID: id.UserID}
		e.scopeKey = cfg.baseURL + "\n" + id.AccountID + "\n" + id.UserID
		ovClientMu.Unlock()
		p = e.paths
		rem := time.Until(deadline)
		if rem < 20*time.Millisecond {
			rem = 20 * time.Millisecond
		}
		return OVDeps{Reader: NewOVBatchReader(c), Paths: p, Timeout: rem, CacheDir: cacheDir}, nil
	}
	rem := time.Until(deadline)
	if rem < 10*time.Millisecond {
		rem = 10 * time.Millisecond
	}
	return OVDeps{
		Reader:   errorBatchReader{err: ierr},
		Paths:    memscope.Paths{UserID: "unknown"},
		Timeout:  rem,
		CacheDir: cacheDir,
	}, nil
}

func serveOVHTTP(w http.ResponseWriter, r *http.Request, req Request) {
	db := OpenAppDB(os.Getenv("ALMA_DATA_DIR"))
	if db == nil || MemorySourceFromDB(db) != "openviking" {
		c, err := Load(req)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]string{"fallback": err.Error()})
			return
		}
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(map[string]any{"result": c})
		return
	}
	cacheDir := CacheDirForRequest(ResolveDataDir(), req)
	deps, err := OVDepsForDB(r.Context(), db, cacheDir)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"fallback": err.Error()})
		return
	}
	res, err := LoadOV(r.Context(), req, deps)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		_ = json.NewEncoder(w).Encode(map[string]string{"fallback": err.Error()})
		return
	}
	if res.Degraded {
		log.Printf("[persona] OV persona context degraded (using local snapshots)")
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"result": res.Context})
}
