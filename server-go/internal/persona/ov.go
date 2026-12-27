package persona

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	"github.com/yetone/alma/server-go/internal/turnauth"
)

type FileResult struct {
	Content string
	// Err is nil on success (including empty files) or ErrNotFound on 404.
	Err error
}

type BatchReader interface {
	ReadBatch(ctx context.Context, uris []string) map[string]FileResult
}

type OVDeps struct {
	Reader   BatchReader
	Paths    memscope.Paths
	Timeout  time.Duration
	CacheDir string
}

type OVLoadResult struct {
	Context *Context
	// Degraded reports snapshot fallback; never encoded into prompt fields.
	Degraded bool
}

var ErrNotFound = errors.New("persona: openviking file not found")

const (
	defaultOVPersonaTimeout = 800 * time.Millisecond
	ovSnapshotManifestName  = "snapshots.json"
	ovLastPathsFileName     = "last_paths.json"
)

type ovSnapEntry struct {
	Content string `json:"content"`
	Found   bool   `json:"found"`
	Version int64  `json:"version,omitempty"`
}

type ovLastPaths struct {
	UserID  string `json:"userId"`
	CfgHash string `json:"cfgHash"`
}

type ovCandidate struct {
	id    string
	scope memscope.Scope
	rel   string
	uri   string
	ok    bool
}

func ovCandID(s memscope.Scope, rel string) string {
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

type offlineBatchReader struct{}

func (offlineBatchReader) ReadBatch(_ context.Context, uris []string) map[string]FileResult {
	out := make(map[string]FileResult, len(uris))
	for _, u := range uris {
		out[u] = FileResult{Err: ErrNotFound}
	}
	return out
}

func IsolatedOVDeps(cacheDir string) OVDeps {
	if cacheDir == "" {
		cacheDir = ResolveDataDir()
	}
	return OVDeps{
		Reader:   offlineBatchReader{},
		Paths:    memscope.Paths{UserID: "isolated"},
		Timeout:  defaultOVPersonaTimeout,
		CacheDir: cacheDir,
	}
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
	if b := strings.TrimSpace(req.BotID); b != "" && b != "alma" && turnauth.ValidateBotID(b) {
		return b
	}
	if md := strings.TrimSpace(req.MemoryDir); md != "" {
		clean := filepath.Clean(md)
		if filepath.Base(filepath.Dir(clean)) == "bots" {
			b := filepath.Base(clean)
			if b != "alma" && turnauth.ValidateBotID(b) {
				return b
			}
		}
	}
	if sp := strings.TrimSpace(req.SoulPath); sp != "" {
		dir := filepath.Dir(sp)
		if filepath.Base(filepath.Dir(dir)) == "bots" {
			b := filepath.Base(dir)
			if b != "alma" && turnauth.ValidateBotID(b) {
				return b
			}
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

func ConfigHashForSettings(baseURL, account, user, apiKey string) string {
	keySum := sha256.Sum256([]byte(apiKey))
	payload := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "\n" + account + "\n" + user + "\n" + hex.EncodeToString(keySum[:])
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func ConfigHash(baseURL, account, user string) string {
	return ConfigHashForSettings(baseURL, account, user, "")
}

func ConfigHashForDB(db *sql.DB) string {
	v := ovSettingsFromDB(db)
	return ConfigHashForSettings(v.baseURL, v.account, v.user, v.apiKey)
}

func SnapshotCacheDirForConfig(dataDir, baseURL, account, user string, apiKey ...string) string {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = ResolveDataDir()
	}
	k := ""
	if len(apiKey) > 0 {
		k = apiKey[0]
	}
	return filepath.Join(dataDir, "ov-cache", ConfigHashForSettings(baseURL, account, user, k)[:16])
}

func ConfigCacheDirForDB(dataDir string, db *sql.DB) string {
	v := ovSettingsFromDB(db)
	return SnapshotCacheDirForConfig(dataDir, v.baseURL, v.account, v.user, v.apiKey)
}

type OVSettingsSnapshot struct {
	BaseURL, APIKey, Account, User string
	PersonaTimeout                 time.Duration
}

func OVSettingsSnapshotFromDB(db *sql.DB) OVSettingsSnapshot {
	v := ovSettingsFromDB(db)
	return OVSettingsSnapshot{BaseURL: v.baseURL, APIKey: v.apiKey, Account: v.account, User: v.user, PersonaTimeout: v.personaTimeout}
}

func (s OVSettingsSnapshot) values() ovSettingsValues {
	return ovSettingsValues{baseURL: s.BaseURL, apiKey: s.APIKey, account: s.Account, user: s.User, personaTimeout: s.PersonaTimeout}
}

func CacheDirForSettingsSnapshot(dataDir string, s OVSettingsSnapshot) string {
	return SnapshotCacheDirForConfig(dataDir, s.BaseURL, s.Account, s.User, s.APIKey)
}

// SnapshotFilePath keys full snapshot hint files by full URI so bots sharing a config never share MEMORY.md or daily files.
func SnapshotFilePath(cacheDir, uri, rel string) string {
	sum := sha256.Sum256([]byte(uri))
	base := filepath.Base(filepath.FromSlash(rel))
	if base == "" || base == "." || strings.ContainsAny(base, `/\`) {
		base = "snapshot.md"
	}
	return filepath.Join(cacheDir, "uri-files", hex.EncodeToString(sum[:])[:16], base)
}

var (
	snapGenMu sync.Mutex
	snapGens  = map[string]uint64{}
)

func snapGenKey(cacheDir, uri string) string { return cacheDir + "\n" + uri }

func captureSnapshotGens(cacheDir string, cands []ovCandidate) map[string]uint64 {
	snapGenMu.Lock()
	defer snapGenMu.Unlock()
	out := make(map[string]uint64, len(cands))
	for _, c := range cands {
		if c.ok {
			out[c.uri] = snapGens[snapGenKey(cacheDir, c.uri)]
		}
	}
	return out
}

func snapshotGenUnchanged(cacheDir, uri string, want uint64) bool {
	snapGenMu.Lock()
	defer snapGenMu.Unlock()
	return snapGens[snapGenKey(cacheDir, uri)] == want
}

func bumpSnapshotGenLocked(cacheDir, uri string) {
	snapGenMu.Lock()
	snapGens[snapGenKey(cacheDir, uri)]++
	snapGenMu.Unlock()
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

	var userCands []ovCandidate
	addCand := func(s memscope.Scope, rel string) ovCandidate {
		u, uerr := deps.Paths.ArchiveFileURI(s, rel)
		return ovCandidate{id: ovCandID(s, rel), scope: s, rel: rel, uri: u, ok: uerr == nil && u != ""}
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

	var gens map[string]uint64
	if !allOK {
		degraded = true
	} else {
		gens = captureSnapshotGens(cacheDir, cands)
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
				vals[c.id] = fr
			}
		case <-bctx.Done():
			degraded = true
		}
		cancel()
	}

	if degraded {
		vals, err = snapshotValsFromDisk(cacheDir, deps.Paths, cands)
		if err != nil {
			return OVLoadResult{}, err
		}
	} else if perr := persistHealthyOVSnapshot(cacheDir, deps.Paths, cands, vals, gens); perr != nil {
		log.Printf("[persona] OV snapshot persist warning: %v", perr)
	}

	c := &Context{}
	if err := assembleOVInto(c, cfg, req, memScope, deps.Paths, cacheDir, userCands, vals); err != nil {
		return OVLoadResult{}, err
	}
	return OVLoadResult{Context: c, Degraded: degraded}, nil
}

func assembleOVInto(c *Context, cfg string, req Request, memScope memscope.Scope, paths memscope.Paths, cacheDir string, userCands []ovCandidate, vals map[string]FileResult) error {
	owner := map[string]string{}
	botSelected := false
	for _, uc := range userCands {
		fr, ok := vals[uc.id]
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
	memURI, _ := paths.ArchiveFileURI(memScope, "MEMORY.md")
	memSnap := SnapshotFilePath(cacheDir, memURI, "MEMORY.md")
	if fr, ok := vals[ovCandID(memScope, "MEMORY.md")]; ok && fr.Err == nil {
		content := jsonx.TrimJS(fr.Content)
		if (content != "" && !strings.HasPrefix(content, "# MEMORY.md")) || strings.Count(content, "\n")+1 > 4 {
			parts = append(parts, "## Long-term Memory ("+memSnap+")\n"+content)
		}
	}
	for _, d := range [][2]string{{"Today", req.Today}, {"Yesterday", req.Yesterday}} {
		if d[1] == "" {
			continue
		}
		rel := "memory/" + d[1] + ".md"
		fr, ok := vals[ovCandID(memScope, rel)]
		if !ok || fr.Err != nil {
			continue
		}
		if content := jsonx.TrimJS(fr.Content); content != "" {
			dayURI, _ := paths.ArchiveFileURI(memScope, rel)
			p := SnapshotFilePath(cacheDir, dayURI, rel)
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

func persistHealthyOVSnapshot(cacheDir string, paths memscope.Paths, cands []ovCandidate, vals map[string]FileResult, gens map[string]uint64) error {
	manifestMu.Lock()
	defer manifestMu.Unlock()
	entries, err := readOVSnapManifestUnlocked(cacheDir)
	if err != nil {
		return err
	}
	publish := make([]ovCandidate, 0, len(cands))
	for _, c := range cands {
		if !c.ok {
			continue
		}
		fr := vals[c.id]
		if fr.Err != nil {
			continue
		}
		if !snapshotGenUnchanged(cacheDir, c.uri, gens[c.uri]) {
			continue
		}
		publish = append(publish, c)
		if c.rel == "MEMORY.md" || strings.HasPrefix(c.rel, "memory/") {
			p := SnapshotFilePath(cacheDir, c.uri, c.rel)
			if err := writeFileAtomic(p, []byte(fr.Content), 0o644); err != nil {
				return err
			}
		}
	}
	for _, c := range publish {
		fr := vals[c.id]
		entries[c.uri] = ovSnapEntry{Content: fr.Content, Found: true}
	}
	if err := writeOVSnapManifest(cacheDir, entries); err != nil {
		return err
	}
	if paths.UserID != "" && paths.UserID != "unknown" {
		lastPathsMu.Lock()
		err := writeLastPathsUserIDUnlocked(cacheDir, paths.UserID)
		lastPathsMu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func scopeArchiveRootRel(s memscope.Scope) string {
	switch s.Kind {
	case memscope.ScopeBot:
		return "bots/" + s.BotID
	case memscope.ScopeWorkspace:
		u, err := (memscope.Paths{UserID: "u"}).ArchiveFileURI(s, "MEMORY.md")
		if err == nil {
			idx := strings.Index(u, "/resources/alma/")
			if idx >= 0 {
				return strings.TrimSuffix(u[idx+len("/resources/alma/"):], "/MEMORY.md")
			}
		}
	}
	return "default"
}

func snapshotValsFromDisk(cacheDir string, paths memscope.Paths, cands []ovCandidate) (map[string]FileResult, error) {
	manifestMu.Lock()
	entries, err := readOVSnapManifestUnlocked(cacheDir)
	manifestMu.Unlock()
	if err != nil {
		return nil, err
	}
	unknownUser := paths.UserID == "" || paths.UserID == "unknown"
	vals := make(map[string]FileResult, len(cands))
	for _, c := range cands {
		if c.ok {
			if e, ok := entries[c.uri]; ok {
				if e.Found {
					vals[c.id] = FileResult{Content: e.Content}
				} else {
					vals[c.id] = FileResult{Err: ErrNotFound}
				}
				continue
			}
		}
		if unknownUser || !c.ok {
			suffix := "/resources/alma/" + scopeArchiveRootRel(c.scope) + "/" + c.rel
			found := false
			for k, e := range entries {
				if strings.HasSuffix(k, suffix) {
					if e.Found {
						vals[c.id] = FileResult{Content: e.Content}
					} else {
						vals[c.id] = FileResult{Err: ErrNotFound}
					}
					found = true
					break
				}
			}
			if found {
				continue
			}
		}
		vals[c.id] = FileResult{Err: ErrNotFound}
	}
	return vals, nil
}

func readOVSnapManifestUnlocked(cacheDir string) (map[string]ovSnapEntry, error) {
	out := map[string]ovSnapEntry{}
	b, err := os.ReadFile(filepath.Join(cacheDir, ovSnapshotManifestName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return out, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("persona: snapshot manifest is not a JSON object")
	}
	return out, nil
}

func writeOVSnapManifest(cacheDir string, m map[string]ovSnapEntry) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(cacheDir, ovSnapshotManifestName), b, 0o644)
}

var lastPathsMu sync.Mutex

func readLastPathsUnlocked(cacheDir string) (ovLastPaths, error) {
	var p ovLastPaths
	b, err := os.ReadFile(filepath.Join(cacheDir, ovLastPathsFileName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return p, nil
		}
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return ovLastPaths{}, err
	}
	return p, nil
}

func writeLastPathsUnlocked(cacheDir string, next ovLastPaths) error {
	cur, err := readLastPathsUnlocked(cacheDir)
	if err == nil && cur == next {
		return nil
	}
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(cacheDir, ovLastPathsFileName), b, 0o644)
}

func writeLastPathsUserIDUnlocked(cacheDir, userID string) error {
	cur, err := readLastPathsUnlocked(cacheDir)
	if err != nil {
		cur = ovLastPaths{}
	}
	cur.UserID = userID
	return writeLastPathsUnlocked(cacheDir, cur)
}

func saveLastPathsForConfig(cacheDir, userID, cfgHash string) {
	if cacheDir == "" || userID == "" || userID == "unknown" {
		return
	}
	lastPathsMu.Lock()
	err := writeLastPathsUnlocked(cacheDir, ovLastPaths{UserID: userID, CfgHash: cfgHash})
	lastPathsMu.Unlock()
	if err != nil {
		log.Printf("[persona] OV last_paths cache write warning: %v", err)
	}
}

func loadLastPathsUserID(cacheDir string) string {
	lastPathsMu.Lock()
	p, err := readLastPathsUnlocked(cacheDir)
	lastPathsMu.Unlock()
	if err != nil {
		return ""
	}
	return p.UserID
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

func openRODBCached(p string) *sql.DB {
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
	return openRODBCached(filepath.Join(d, store.DBFile))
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

func MemorySourceFromDBE(db *sql.DB) (string, error) {
	if db == nil {
		return "", errors.New("persona: database is nil")
	}
	var raw string
	err := db.QueryRow(`SELECT settings_data FROM app_settings WHERE id = 'default'`).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return "", err
	}
	if root == nil {
		return "", nil
	}
	mv, has := root["memory"]
	if !has || mv == nil {
		return "", nil
	}
	m, ok := mv.(map[string]any)
	if !ok {
		return "", errors.New("persona: memory settings value is not an object")
	}
	s, _ := m["source"].(string)
	return s, nil
}

func MemorySourceFromDB(db *sql.DB) string {
	s, _ := MemorySourceFromDBE(db)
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

func ovConfigCacheDir(cfg ovSettingsValues) string {
	return SnapshotCacheDirForConfig(ResolveDataDir(), cfg.baseURL, cfg.account, cfg.user, cfg.apiKey)
}

func cfgHashOf(cfg ovSettingsValues) string {
	return ConfigHashForSettings(cfg.baseURL, cfg.account, cfg.user, cfg.apiKey)
}

func recordIdentityOnEntry(e *ovResolvedClient, cacheDir string, id openviking.Identity, cfg ovSettingsValues) memscope.Paths {
	p := memscope.Paths{UserID: id.UserID}
	ovClientMu.Lock()
	e.identity = true
	e.paths = p
	e.scopeKey = cfg.baseURL + "\n" + id.AccountID + "\n" + id.UserID
	ovClientMu.Unlock()
	saveLastPathsForConfig(cacheDir, id.UserID, cfgHashOf(cfg))
	return p
}

func resolveOVClientForValues(ctx context.Context, cfg ovSettingsValues) (*openviking.Client, memscope.Paths, string, error) {
	c, e, err := ovClientFor(cfg)
	if err != nil {
		return nil, memscope.Paths{}, "", err
	}
	cacheDir := ovConfigCacheDir(cfg)
	ovClientMu.Lock()
	cached := e.identity
	p := e.paths
	sk := e.scopeKey
	ovClientMu.Unlock()
	if cached {
		saveLastPathsForConfig(cacheDir, p.UserID, cfgHashOf(cfg))
		return c, p, sk, nil
	}
	id, err := c.Identity(ctx)
	if err != nil {
		return nil, memscope.Paths{}, "", err
	}
	p = recordIdentityOnEntry(e, cacheDir, id, cfg)
	ovClientMu.Lock()
	sk = e.scopeKey
	ovClientMu.Unlock()
	return c, p, sk, nil
}

// ResolveOVClient returns a shared OV client and resolved user paths for writes.
func ResolveOVClient(ctx context.Context, db *sql.DB) (*openviking.Client, memscope.Paths, string, error) {
	return resolveOVClientForValues(ctx, ovSettingsFromDB(db))
}

func ResolveOVClientForValues(ctx context.Context, baseURL, account, user, apiKey string) (*openviking.Client, memscope.Paths, string, error) {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		b = "http://127.0.0.1:1933"
	}
	return resolveOVClientForValues(ctx, ovSettingsValues{baseURL: b, account: account, user: user, apiKey: apiKey, personaTimeout: defaultOVPersonaTimeout})
}

// NewArchiveStoreForDB binds client, paths, cache dir, and cfgHash to one settings snapshot so a
// mid-request settings change cannot publish client A bytes under config B's cache identity.
func NewArchiveStoreForDB(ctx context.Context, db *sql.DB, dataDir, home string) (*ArchiveStore, error) {
	cfg := ovSettingsFromDB(db)
	if strings.TrimSpace(dataDir) == "" {
		dataDir = ResolveDataDir()
	}
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	c, paths, ns, err := resolveOVClientForValues(ctx, cfg)
	if err != nil {
		return nil, err
	}
	cacheDir := SnapshotCacheDirForConfig(dataDir, cfg.baseURL, cfg.account, cfg.user, cfg.apiKey)
	return &ArchiveStore{
		Client:    c,
		Paths:     paths,
		Namespace: ns,
		DataDir:   dataDir,
		Home:      home,
		CacheDir:  cacheDir,
		CfgHash:   cfgHashOf(cfg),
	}, nil
}

func OVDepsForDB(ctx context.Context, db *sql.DB, cacheDir string) (OVDeps, error) {
	cfg := ovSettingsFromDB(db)
	if cacheDir == "" {
		cacheDir = SnapshotCacheDirForConfig(ResolveDataDir(), cfg.baseURL, cfg.account, cfg.user, cfg.apiKey)
	}
	lastUID := loadLastPathsUserID(cacheDir)
	lastPaths := memscope.Paths{UserID: lastUID}
	if lastPaths.UserID == "" {
		lastPaths = memscope.Paths{UserID: "unknown"}
	}
	if db == nil {
		return OVDeps{Reader: errorBatchReader{err: errors.New("persona: database is nil")}, Paths: lastPaths, Timeout: cfg.personaTimeout, CacheDir: cacheDir}, nil
	}

	budget := cfg.personaTimeout
	if budget <= 0 {
		budget = defaultOVPersonaTimeout
	}
	start := time.Now()
	deadline := start.Add(budget)

	c, e, derr := ovClientFor(cfg)
	if derr != nil {
		return OVDeps{Reader: errorBatchReader{err: derr}, Paths: lastPaths, Timeout: budget, CacheDir: cacheDir}, nil
	}
	ovClientMu.Lock()
	known := e.identity
	p := e.paths
	ovClientMu.Unlock()
	if known {
		if p.UserID != "" {
			saveLastPathsForConfig(cacheDir, p.UserID, cfgHashOf(cfg))
		}
		rem := time.Until(deadline)
		if rem < time.Millisecond {
			return OVDeps{Reader: errorBatchReader{err: context.DeadlineExceeded}, Paths: p, Timeout: time.Millisecond, CacheDir: cacheDir}, nil
		}
		return OVDeps{Reader: NewOVBatchReader(c), Paths: p, Timeout: rem, CacheDir: cacheDir}, nil
	}

	idCtx, cancel := context.WithDeadline(ctx, deadline)
	id, ierr := c.Identity(idCtx)
	cancel()
	if ierr == nil {
		p = recordIdentityOnEntry(e, cacheDir, id, cfg)
		rem := time.Until(deadline)
		if rem < time.Millisecond {
			return OVDeps{Reader: errorBatchReader{err: context.DeadlineExceeded}, Paths: p, Timeout: time.Millisecond, CacheDir: cacheDir}, nil
		}
		return OVDeps{Reader: NewOVBatchReader(c), Paths: p, Timeout: rem, CacheDir: cacheDir}, nil
	}
	rem := time.Until(deadline)
	if rem < time.Millisecond {
		rem = time.Millisecond
	}
	return OVDeps{
		Reader:   errorBatchReader{err: ierr},
		Paths:    lastPaths,
		Timeout:  rem,
		CacheDir: cacheDir,
	}, nil
}

func serveOVHTTP(w http.ResponseWriter, r *http.Request, req Request) {
	if req.Isolated {
		w.Header().Set("Content-Type", "application/json")
		res, err := LoadOV(r.Context(), req, IsolatedOVDeps(""))
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]string{"fallback": err.Error()})
			return
		}
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(map[string]any{"result": res.Context})
		return
	}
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
	w.Header().Set("Content-Type", "application/json")
	deps, derr := OVDepsForDB(r.Context(), db, "")
	if derr != nil {
		deps = OVDeps{Reader: errorBatchReader{err: derr}, Paths: memscope.Paths{UserID: "unknown"}, Timeout: defaultOVPersonaTimeout, CacheDir: deps.CacheDir}
	}
	res, err := LoadOV(r.Context(), req, deps)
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
