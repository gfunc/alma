package persona

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/store"
	"github.com/yetone/alma/server-go/internal/turnauth"
)

type OVFileStore interface {
	ReadFile(ctx context.Context, uri string) (openviking.FileContent, bool, error)
	WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error)
	StatFile(ctx context.Context, uri string) (openviking.FileStat, bool, error)
	DeleteFile(ctx context.Context, uri string, recursive bool) error
}

type ovIfAbsentStore interface {
	WriteIfAbsent(ctx context.Context, rootURI, uri, content string, tags []string, vectorsOnly bool) (bool, openviking.FileContent, error)
}

type ArchiveStore struct {
	Client    OVFileStore
	Paths     memscope.Paths
	Namespace string
	DataDir   string
	Home      string
	CacheDir  string
	CfgHash   string
}

type ArchiveWriteResult struct {
	Rel       string
	URI       string
	Content   string
	Version   int64
	Committed bool
	Synced    bool
	UpdatedAt string
}

type ArchiveReadResult struct {
	Rel     string
	URI     string
	Content string
	Found   bool
	Version int64
}

type ArchiveBadRequestError struct{ Msg string }

func (e *ArchiveBadRequestError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return "invalid archive write request"
}

type ArchiveConflictError struct{ Err error }

func (e *ArchiveConflictError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "archive update conflicted"
}
func (e *ArchiveConflictError) Unwrap() error { return e.Err }

type ArchiveReadbackError struct{ Err error }

func (e *ArchiveReadbackError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "archive write acknowledged but readback failed"
}
func (e *ArchiveReadbackError) Unwrap() error { return e.Err }

const (
	archiveMaxConflictRetries = 3
	archiveConflictBackoff    = 100 * time.Millisecond
	userMirrorSyncFileName    = "user_md_sync.json"
)

type userMirrorSyncEntry struct {
	SHA256   string `json:"sha256"`
	URI      string `json:"uri"`
	CfgHash  string `json:"cfgHash"`
	Rel      string `json:"rel"`
	SyncedAt string `json:"syncedAt"`
	Version  int64  `json:"version,omitempty"`
}

type userMirrorSyncFile struct {
	Entries map[string]userMirrorSyncEntry `json:"entries"`
}

type archiveLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	archiveLocksMu sync.Mutex
	archiveLocks   = map[string]*archiveLockEntry{}
	manifestMu     sync.Mutex
	sidecarMu      sync.Mutex
)

func lockArchiveKey(key string) func() {
	archiveLocksMu.Lock()
	l := archiveLocks[key]
	if l == nil {
		l = &archiveLockEntry{}
		archiveLocks[key] = l
	}
	l.refs++
	archiveLocksMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		archiveLocksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(archiveLocks, key)
		}
		archiveLocksMu.Unlock()
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ov-atomic-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func AtomicWriteFile(path, content string) error {
	return writeFileAtomic(path, []byte(content), 0o644)
}

func LockLocalPath(path string) func() {
	return lockArchiveKey("local\n" + filepath.Clean(path))
}

func UpdateLocalFile(path string, fn func(cur string, found bool) (string, error)) (string, error) {
	unlock := LockLocalPath(path)
	defer unlock()
	b, err := os.ReadFile(path)
	found := true
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			found = false
		} else {
			return "", err
		}
	}
	next, err := fn(string(b), found)
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(path, []byte(next), 0o644); err != nil {
		return "", err
	}
	return next, nil
}

func ValidateArchiveRel(rel string) bool {
	_, err := (memscope.Paths{UserID: "local"}).ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, rel)
	return err == nil
}

func PathWithinRoot(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func PeopleMirrorDir(home, botID string) string {
	if botID != "" && botID != "alma" {
		return filepath.Join(home, ".config", "alma", "bots", botID, "people")
	}
	return filepath.Join(home, ".config", "alma", "people")
}

func archiveMirrorPath(home string, scope memscope.Scope, rel string) (string, bool) {
	if home == "" || !ValidateArchiveRel(rel) {
		return "", false
	}
	var root, target string
	switch rel {
	case "USER.md":
		switch scope.Kind {
		case memscope.ScopeDefault:
			root = filepath.Join(home, ".config", "alma")
			target = filepath.Join(root, "USER.md")
		case memscope.ScopeBot:
			if scope.BotID == "" || scope.BotID == "alma" || !turnauth.ValidateBotID(scope.BotID) {
				return "", false
			}
			root = filepath.Join(home, ".config", "alma", "bots", scope.BotID)
			target = filepath.Join(root, "USER.md")
		default:
			return "", false
		}
	default:
		if !strings.HasPrefix(rel, "people/") {
			return "", false
		}
		name := strings.TrimSuffix(strings.TrimPrefix(rel, "people/"), ".md")
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
			return "", false
		}
		switch scope.Kind {
		case memscope.ScopeDefault:
			root = PeopleMirrorDir(home, "")
			target = filepath.Join(root, name+".md")
		case memscope.ScopeBot:
			if scope.BotID == "" || scope.BotID == "alma" || !turnauth.ValidateBotID(scope.BotID) {
				return "", false
			}
			root = PeopleMirrorDir(home, scope.BotID)
			target = filepath.Join(root, name+".md")
		default:
			return "", false
		}
	}
	if !PathWithinRoot(root, target) {
		return "", false
	}
	return target, true
}

func ArchiveScopeCacheDir(dataDir string, scope memscope.Scope) string {
	name := "default"
	switch scope.Kind {
	case memscope.ScopeBot:
		name = "bot-" + scope.BotID
	case memscope.ScopeWorkspace:
		sum := sha256.Sum256([]byte(scope.WorkspacePath))
		name = "ws-" + hex.EncodeToString(sum[:])[:16]
	}
	return filepath.Join(dataDir, "ov-cache", name)
}

func (s *ArchiveStore) homeDir() string {
	if s.Home != "" {
		return s.Home
	}
	h, _ := os.UserHomeDir()
	return h
}

func (s *ArchiveStore) dataDir() string {
	if s.DataDir != "" {
		return s.DataDir
	}
	if s.CacheDir != "" {
		return DataDirFromCacheDir(s.CacheDir)
	}
	return ResolveDataDir()
}

func (s *ArchiveStore) cfgHashValue() string {
	if s.CfgHash != "" {
		return s.CfgHash
	}
	return ConfigHash(s.Namespace, "", s.Paths.UserID)
}

func (s *ArchiveStore) cacheDirFor(scope memscope.Scope) string {
	if s.CacheDir != "" {
		return s.CacheDir
	}
	if s.CfgHash != "" {
		h := s.CfgHash
		if len(h) > 16 {
			h = h[:16]
		}
		return filepath.Join(s.dataDir(), "ov-cache", h)
	}
	return ArchiveScopeCacheDir(s.dataDir(), scope)
}

func (s *ArchiveStore) uriFor(scope memscope.Scope, rel string) (string, error) {
	if scope.Kind == memscope.ScopeBot && (scope.BotID == "" || !turnauth.ValidateBotID(scope.BotID)) {
		return "", &ArchiveBadRequestError{Msg: "invalid botId"}
	}
	uri, err := s.Paths.ArchiveFileURI(scope, rel)
	if err != nil {
		return "", &ArchiveBadRequestError{Msg: err.Error()}
	}
	return uri, nil
}

func (s *ArchiveStore) uriLockKey(uri string) string {
	return "ov-uri\n" + uri
}

// LockArchiveURI shares ArchiveStore's process-local per-URI mutex so migration serializes with API writes on one key.
func LockArchiveURI(uri string) func() {
	return lockArchiveKey("ov-uri\n" + uri)
}

func (s *ArchiveStore) ConfirmLocal(scope memscope.Scope, rel, content string, version int64, uri string) error {
	u, err := s.uriFor(scope, rel)
	if err != nil {
		return err
	}
	if uri == "" {
		uri = u
	}
	unlock := lockArchiveKey(s.uriLockKey(u))
	defer unlock()
	return s.persistConfirmed(scope, rel, content, version, uri)
}

func (s *ArchiveStore) RecordSnapshot(scope memscope.Scope, rel, content string, version int64, uri string) error {
	u, err := s.uriFor(scope, rel)
	if err != nil {
		return err
	}
	if uri == "" {
		uri = u
	}
	unlock := lockArchiveKey(s.uriLockKey(u))
	defer unlock()
	return s.persistSnapshotOnly(scope, rel, content, version, uri)
}

// PublishConfirmedUnlocked persists a confirmed snapshot/mirror while caller holds LockArchiveURI(uri).
func (s *ArchiveStore) PublishConfirmedUnlocked(scope memscope.Scope, rel, content string, version int64, uri string, mirror bool) error {
	if mirror {
		return s.persistConfirmedWithPrefix(scope, rel, content, version, uri, "pre-preserve-")
	}
	return s.persistSnapshotOnly(scope, rel, content, version, uri)
}

func (s *ArchiveStore) persistSnapshotOnly(scope memscope.Scope, rel, content string, version int64, uri string) error {
	cacheDir := s.cacheDirFor(scope)
	manifestMu.Lock()
	defer manifestMu.Unlock()
	entries, err := readOVSnapManifestUnlocked(cacheDir)
	if err != nil {
		log.Printf("[persona] resetting unreadable OV snapshot manifest on confirmed write: %v", err)
		entries = map[string]ovSnapEntry{}
	}
	if rel == "MEMORY.md" || strings.HasPrefix(rel, "memory/") {
		if err := writeFileAtomic(SnapshotFilePath(cacheDir, uri, rel), []byte(content), 0o644); err != nil {
			return err
		}
	}
	bumpSnapshotGenLocked(cacheDir, uri)
	entries[uri] = ovSnapEntry{Content: content, Found: true, Version: version}
	return writeOVSnapManifest(cacheDir, entries)
}

func (s *ArchiveStore) persistConfirmed(scope memscope.Scope, rel, content string, version int64, uri string) error {
	return s.persistConfirmedWithPrefix(scope, rel, content, version, uri, "pre-preserve-")
}

func (s *ArchiveStore) persistConfirmedWithPrefix(scope memscope.Scope, rel, content string, version int64, uri, backupPrefix string) error {
	mp, isMirror := archiveMirrorPath(s.homeDir(), scope, rel)
	if isMirror {
		if err := checkMirrorManagedDirs(s.homeDir(), scope, mp); err != nil {
			return err
		}
	}
	if err := s.persistSnapshotOnly(scope, rel, content, version, uri); err != nil {
		return err
	}
	if s.Paths.UserID != "" && s.Paths.UserID != "unknown" {
		lastPathsMu.Lock()
		_ = writeLastPathsUserIDUnlocked(s.cacheDirFor(scope), s.Paths.UserID)
		lastPathsMu.Unlock()
	}
	if !isMirror {
		return nil
	}
	if localB, lerr := os.ReadFile(mp); lerr == nil {
		if entry, hasEntry := readSidecarEntry(s.dataDir(), mp); !hasEntry || entry.SHA256 != sha256HexBytes(localB) {
			if berr := backupLocalMirrorBeforeSync(s.dataDir(), rel, localB, backupPrefix); berr != nil {
				return berr
			}
		}
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return lerr
	}
	if err := writeFileAtomic(mp, []byte(content), 0o644); err != nil {
		return err
	}
	return writeSidecarEntry(s.dataDir(), mp, userMirrorSyncEntry{
		SHA256:   sha256HexBytes([]byte(content)),
		URI:      uri,
		CfgHash:  s.cfgHashValue(),
		Rel:      rel,
		SyncedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Version:  version,
	})
}

func (s *ArchiveStore) persistConfirmedRetry(scope memscope.Scope, rel, content string, version int64, uri string) error {
	perr := s.persistConfirmed(scope, rel, content, version, uri)
	if perr != nil {
		perr = s.persistConfirmed(scope, rel, content, version, uri)
	}
	return perr
}

func checkMirrorManagedDirs(home string, scope memscope.Scope, mp string) error {
	cfgRoot := filepath.Join(home, ".config", "alma")
	dirs := []string{}
	switch scope.Kind {
	case memscope.ScopeBot:
		botsDir := filepath.Join(cfgRoot, "bots")
		dirs = append(dirs, botsDir, filepath.Join(botsDir, scope.BotID))
		if filepath.Base(filepath.Dir(mp)) == "people" {
			dirs = append(dirs, filepath.Join(botsDir, scope.BotID, "people"))
		}
	default:
		if filepath.Base(filepath.Dir(mp)) == "people" {
			dirs = append(dirs, filepath.Join(cfgRoot, "people"))
		}
	}
	for _, d := range dirs {
		st, err := os.Lstat(d)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return errors.New("mirror managed directory is a symlink: " + d)
		}
		if !st.IsDir() {
			return errors.New("mirror managed directory is not a directory: " + d)
		}
	}
	return nil
}

func writeSidecarEntry(dataDir, mirrorPath string, entry userMirrorSyncEntry) error {
	sidecarMu.Lock()
	defer sidecarMu.Unlock()
	sf := readUserMirrorSyncFile(dataDir)
	sf.Entries[filepath.Clean(mirrorPath)] = entry
	return writeUserMirrorSyncFile(dataDir, sf)
}

func clearSidecarEntry(dataDir, mirrorPath string) error {
	sidecarMu.Lock()
	defer sidecarMu.Unlock()
	sf := readUserMirrorSyncFile(dataDir)
	delete(sf.Entries, filepath.Clean(mirrorPath))
	return writeUserMirrorSyncFile(dataDir, sf)
}

func readSidecarEntry(dataDir, mirrorPath string) (userMirrorSyncEntry, bool) {
	sidecarMu.Lock()
	defer sidecarMu.Unlock()
	sf := readUserMirrorSyncFile(dataDir)
	e, ok := sf.Entries[filepath.Clean(mirrorPath)]
	return e, ok
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func userMirrorSyncPath(dataDir string) string {
	return filepath.Join(dataDir, "ov-cache", userMirrorSyncFileName)
}

func readUserMirrorSyncFile(dataDir string) userMirrorSyncFile {
	sf := userMirrorSyncFile{Entries: map[string]userMirrorSyncEntry{}}
	b, err := os.ReadFile(userMirrorSyncPath(dataDir))
	if err == nil {
		_ = json.Unmarshal(b, &sf)
	}
	if sf.Entries == nil {
		sf.Entries = map[string]userMirrorSyncEntry{}
	}
	return sf
}

func writeUserMirrorSyncFile(dataDir string, sf userMirrorSyncFile) error {
	if sf.Entries == nil {
		sf.Entries = map[string]userMirrorSyncEntry{}
	}
	b, err := json.Marshal(sf)
	if err != nil {
		return err
	}
	return writeFileAtomic(userMirrorSyncPath(dataDir), b, 0o644)
}

func ownerMirrorLocalCheck(mirrorPath, dataDir string) (userMirrorSyncEntry, bool) {
	if mirrorPath == "" || dataDir == "" {
		return userMirrorSyncEntry{}, false
	}
	st, err := os.Lstat(mirrorPath)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return userMirrorSyncEntry{}, false
	}
	entry, ok := readSidecarEntry(dataDir, mirrorPath)
	if !ok || entry.SHA256 == "" || entry.URI == "" || entry.CfgHash == "" || entry.Rel == "" {
		return userMirrorSyncEntry{}, false
	}
	if !strings.Contains(entry.URI, "/resources/alma/") {
		return userMirrorSyncEntry{}, false
	}
	normSlash := filepath.ToSlash(filepath.Clean(mirrorPath))
	var rel string
	idx := strings.LastIndex(normSlash, "/.config/alma/")
	if idx >= 0 {
		tail := normSlash[idx+len("/.config/alma/"):]
		switch {
		case tail == "USER.md":
			rel = "USER.md"
		case strings.HasPrefix(tail, "people/") && strings.Count(tail, "/") == 1 && strings.HasSuffix(tail, ".md"):
			rel = tail
		case strings.HasPrefix(tail, "bots/") && strings.Count(tail, "/") == 2:
			parts := strings.Split(tail, "/")
			if turnauth.ValidateBotID(parts[1]) && parts[1] != "" && parts[1] != "alma" {
				rel = parts[2]
			}
		}
		rest := entry.URI[strings.LastIndex(entry.URI, "/resources/alma/")+len("/resources/alma/"):]
		expectedRest := "default/" + tail
		if strings.HasPrefix(tail, "bots/") {
			expectedRest = tail
		}
		if rel == "" || entry.Rel != rel || rest != expectedRest || !strings.HasSuffix(entry.URI, "/"+rel) {
			return userMirrorSyncEntry{}, false
		}
	} else {
		switch {
		case filepath.Base(mirrorPath) == "USER.md":
			rel = "USER.md"
		case filepath.Base(filepath.Dir(mirrorPath)) == "people" && strings.HasSuffix(filepath.Base(mirrorPath), ".md"):
			rel = "people/" + strings.TrimSuffix(filepath.Base(mirrorPath), ".md")
		default:
			return userMirrorSyncEntry{}, false
		}
		if entry.Rel != rel || !strings.HasSuffix(entry.URI, "/"+rel) {
			return userMirrorSyncEntry{}, false
		}
	}

	b, err := os.ReadFile(mirrorPath)
	if err != nil || len(b) == 0 || len(strings.TrimSpace(string(b))) == 0 {
		return userMirrorSyncEntry{}, false
	}
	got := sha256HexBytes(b)
	if subtle.ConstantTimeCompare([]byte(got), []byte(entry.SHA256)) != 1 {
		return userMirrorSyncEntry{}, false
	}
	return entry, true
}

func OwnerMirrorValid(mirrorPath, dataDir string) bool {
	entry, ok := ownerMirrorLocalCheck(mirrorPath, dataDir)
	if !ok {
		return false
	}
	db := openRODBCached(filepath.Join(dataDir, store.DBFile))
	if db == nil {
		return false
	}
	src, err := MemorySourceFromDBE(db)
	if err != nil {
		return false
	}
	if src == "openviking" {
		return entry.CfgHash == ConfigHashForDB(db)
	}
	return true
}

func OwnerMirrorAllowed(db *sql.DB, mirrorPath, dataDir string) bool {
	src, err := MemorySourceFromDBE(db)
	if err != nil {
		return false
	}
	if src != "openviking" {
		return true
	}
	entry, ok := ownerMirrorLocalCheck(mirrorPath, dataDir)
	if !ok {
		return false
	}
	return entry.CfgHash == ConfigHashForDB(db)
}

func versionTimestamp(ms int64) string {
	if ms > 0 {
		return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func archiveWriteResultFrom(rel, uri, content string, version int64, perr error) ArchiveWriteResult {
	if perr != nil {
		log.Printf("[persona] OV write confirmed but local mirror/snapshot sync failed: %v", perr)
	}
	return ArchiveWriteResult{
		Rel:       rel,
		URI:       uri,
		Content:   content,
		Version:   version,
		Committed: true,
		Synced:    perr == nil,
		UpdatedAt: versionTimestamp(version),
	}
}

func writeIfAbsentViaClient(ctx context.Context, client OVFileStore, uri, rel, content string, tags []string) (bool, openviking.FileContent, error) {
	if ia, ok := client.(ovIfAbsentStore); ok {
		rootURI := strings.TrimSuffix(uri, "/"+rel)
		return ia.WriteIfAbsent(ctx, rootURI, uri, content, tags, true)
	}
	fc, err := client.WriteFile(ctx, uri, content, "replace", tags, true, nil)
	return err == nil, fc, err
}

func (s *ArchiveStore) Write(ctx context.Context, scope memscope.Scope, rel, content string, tags []string) (ArchiveWriteResult, error) {
	return s.Update(ctx, scope, rel, tags, func(string, bool) (string, error) { return content, nil })
}

// WriteIfAbsent creates rel only when absent and publishes confirmed mirror,
// snapshot and sidecar inside the same per-URI lock so no concurrent archive
// write can interleave with publication. When already present, OV bytes are
// left untouched and the local mirror is synced to the confirmed OV content.
func (s *ArchiveStore) WriteIfAbsent(ctx context.Context, scope memscope.Scope, rel, content string, tags []string) (ArchiveWriteResult, bool, error) {
	if s.Client == nil {
		return ArchiveWriteResult{}, false, errors.New("archive store client is required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return ArchiveWriteResult{}, false, err
	}
	unlock := lockArchiveKey(s.uriLockKey(uri))
	defer unlock()

	created, fc, werr := writeIfAbsentViaClient(ctx, s.Client, uri, rel, content, tags)
	if werr != nil {
		var rb *openviking.WriteReadbackError
		if errors.As(werr, &rb) {
			rfc, rfound, rrerr := s.Client.ReadFile(ctx, uri)
			if rrerr == nil && rfound {
				perr := s.persistConfirmedRetry(scope, rel, rfc.Content, rfc.TimestampVersion, uri)
				return archiveWriteResultFrom(rel, uri, rfc.Content, rfc.TimestampVersion, perr), false, nil
			}
			return ArchiveWriteResult{}, false, &ArchiveReadbackError{Err: werr}
		}
		return ArchiveWriteResult{}, false, werr
	}
	perr := s.persistConfirmedRetry(scope, rel, fc.Content, fc.TimestampVersion, uri)
	return archiveWriteResultFrom(rel, uri, fc.Content, fc.TimestampVersion, perr), created, nil
}

func (s *ArchiveStore) PutIfVersion(ctx context.Context, scope memscope.Scope, rel, content string, tags []string, expectedVersion *int64) (ArchiveWriteResult, error) {
	if s.Client == nil {
		return ArchiveWriteResult{}, errors.New("archive store client is required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return ArchiveWriteResult{}, err
	}
	unlock := lockArchiveKey(s.uriLockKey(uri))
	defer unlock()

	_, found, rerr := s.Client.ReadFile(ctx, uri)
	if rerr != nil {
		return ArchiveWriteResult{}, rerr
	}
	if found {
		if expectedVersion == nil {
			return ArchiveWriteResult{}, &ArchiveConflictError{Err: errors.New("expectedVersion is required for an existing archive file")}
		}
		wfc, werr := s.Client.WriteFile(ctx, uri, content, "replace", tags, true, expectedVersion)
		if werr == nil {
			perr := s.persistConfirmedRetry(scope, rel, wfc.Content, wfc.TimestampVersion, uri)
			return archiveWriteResultFrom(rel, uri, wfc.Content, wfc.TimestampVersion, perr), nil
		}
		var vc *openviking.VersionConflictError
		if errors.As(werr, &vc) {
			return ArchiveWriteResult{}, &ArchiveConflictError{Err: werr}
		}
		var rb *openviking.WriteReadbackError
		if errors.As(werr, &rb) {
			// The write was acknowledged; only a single ReadFile reconcile is allowed.
			rfc, rfound, rrerr := s.Client.ReadFile(ctx, uri)
			if rrerr == nil && rfound && rfc.Content == content {
				perr := s.persistConfirmedRetry(scope, rel, rfc.Content, rfc.TimestampVersion, uri)
				return archiveWriteResultFrom(rel, uri, rfc.Content, rfc.TimestampVersion, perr), nil
			}
			return ArchiveWriteResult{}, &ArchiveReadbackError{Err: werr}
		}
		return ArchiveWriteResult{}, werr
	}

	if expectedVersion != nil && *expectedVersion != 0 {
		return ArchiveWriteResult{}, &ArchiveConflictError{Err: errors.New("archive file no longer exists at expected version")}
	}
	created, fc, werr := writeIfAbsentViaClient(ctx, s.Client, uri, rel, content, tags)
	if werr != nil {
		var rb *openviking.WriteReadbackError
		if errors.As(werr, &rb) {
			// The write was acknowledged; only a single ReadFile reconcile is allowed.
			rfc, rfound, rrerr := s.Client.ReadFile(ctx, uri)
			if rrerr == nil && rfound && rfc.Content == content {
				perr := s.persistConfirmedRetry(scope, rel, rfc.Content, rfc.TimestampVersion, uri)
				return archiveWriteResultFrom(rel, uri, rfc.Content, rfc.TimestampVersion, perr), nil
			}
			return ArchiveWriteResult{}, &ArchiveReadbackError{Err: werr}
		}
		return ArchiveWriteResult{}, werr
	}
	if !created {
		return ArchiveWriteResult{}, &ArchiveConflictError{Err: errors.New("archive file was created concurrently")}
	}
	perr := s.persistConfirmedRetry(scope, rel, fc.Content, fc.TimestampVersion, uri)
	return archiveWriteResultFrom(rel, uri, fc.Content, fc.TimestampVersion, perr), nil
}

func (s *ArchiveStore) unsyncedLocalBase(scope memscope.Scope, rel string) (string, bool) {
	mp, ok := archiveMirrorPath(s.homeDir(), scope, rel)
	if !ok {
		return "", false
	}
	st, err := os.Lstat(mp)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	b, err := os.ReadFile(mp)
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return "", false
	}
	if entry, hasEntry := readSidecarEntry(s.dataDir(), mp); hasEntry && entry.SHA256 == sha256HexBytes(b) {
		return "", false
	}
	return string(b), true
}

func archiveRetryWait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(archiveConflictBackoff):
		return nil
	}
}

func (s *ArchiveStore) Update(ctx context.Context, scope memscope.Scope, rel string, tags []string, fn func(cur string, found bool) (string, error)) (ArchiveWriteResult, error) {
	if s.Client == nil || fn == nil {
		return ArchiveWriteResult{}, errors.New("archive store client and update function are required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return ArchiveWriteResult{}, err
	}
	unlock := lockArchiveKey(s.uriLockKey(uri))
	defer unlock()

	var lastErr error
	for attempt := 0; attempt <= archiveMaxConflictRetries; attempt++ {
		cur, found, rerr := s.Client.ReadFile(ctx, uri)
		if rerr != nil {
			return ArchiveWriteResult{}, rerr
		}
		base := ""
		mergeFound := found
		if found {
			base = cur.Content
		} else if attempt == 0 {
			if lb, ok := s.unsyncedLocalBase(scope, rel); ok {
				base = lb
				mergeFound = true
			}
		}
		next, ferr := fn(base, mergeFound)
		if ferr != nil {
			return ArchiveWriteResult{}, &ArchiveBadRequestError{Msg: ferr.Error()}
		}
		if found && next == base {
			perr := s.persistConfirmedRetry(scope, rel, base, cur.TimestampVersion, uri)
			return archiveWriteResultFrom(rel, uri, base, cur.TimestampVersion, perr), nil
		}
		var wfc openviking.FileContent
		var werr error
		if found {
			v := cur.TimestampVersion
			wfc, werr = s.Client.WriteFile(ctx, uri, next, "replace", tags, true, &v)
		} else {
			var created bool
			created, wfc, werr = writeIfAbsentViaClient(ctx, s.Client, uri, rel, next, tags)
			if werr == nil && !created {
				lastErr = errors.New("archive file created concurrently during update")
				if attempt < archiveMaxConflictRetries {
					if werr := archiveRetryWait(ctx); werr != nil {
						return ArchiveWriteResult{}, werr
					}
					continue
				}
				return ArchiveWriteResult{}, &ArchiveConflictError{Err: lastErr}
			}
		}
		if werr == nil {
			perr := s.persistConfirmedRetry(scope, rel, wfc.Content, wfc.TimestampVersion, uri)
			return archiveWriteResultFrom(rel, uri, wfc.Content, wfc.TimestampVersion, perr), nil
		}
		lastErr = werr
		var vc *openviking.VersionConflictError
		if errors.As(werr, &vc) {
			if attempt < archiveMaxConflictRetries {
				if werr := archiveRetryWait(ctx); werr != nil {
					return ArchiveWriteResult{}, werr
				}
				continue
			}
			return ArchiveWriteResult{}, &ArchiveConflictError{Err: lastErr}
		}
		var rb *openviking.WriteReadbackError
		if errors.As(werr, &rb) {
			// The write was acknowledged; only a single ReadFile reconcile is allowed.
			rfc, rfound, rerr := s.Client.ReadFile(ctx, uri)
			if rerr == nil && rfound && rfc.Content == next {
				perr := s.persistConfirmedRetry(scope, rel, rfc.Content, rfc.TimestampVersion, uri)
				return archiveWriteResultFrom(rel, uri, rfc.Content, rfc.TimestampVersion, perr), nil
			}
			return ArchiveWriteResult{}, &ArchiveReadbackError{Err: werr}
		}
		return ArchiveWriteResult{}, werr
	}
	return ArchiveWriteResult{}, &ArchiveConflictError{Err: lastErr}
}

func (s *ArchiveStore) Append(ctx context.Context, scope memscope.Scope, rel, text string, tags []string) (ArchiveWriteResult, error) {
	if s.Client == nil {
		return ArchiveWriteResult{}, errors.New("archive store client is required")
	}
	if text == "" {
		return ArchiveWriteResult{}, &ArchiveBadRequestError{Msg: "append text must not be empty"}
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return ArchiveWriteResult{}, err
	}
	unlock := lockArchiveKey(s.uriLockKey(uri))
	defer unlock()

	var lastErr error
	for attempt := 0; attempt <= archiveMaxConflictRetries; attempt++ {
		cur, found, rerr := s.Client.ReadFile(ctx, uri)
		if rerr != nil {
			return ArchiveWriteResult{}, rerr
		}
		base := ""
		if found {
			base = cur.Content
		} else if attempt == 0 {
			if lb, ok := s.unsyncedLocalBase(scope, rel); ok {
				base = lb
			}
		}
		chunk := text
		if !strings.HasSuffix(chunk, "\n") {
			chunk += "\n"
		}
		if base != "" && !strings.HasSuffix(base, "\n") {
			chunk = "\n" + chunk
		}
		expectedNext := base + chunk

		var wfc openviking.FileContent
		var werr error
		if found {
			exp := cur.TimestampVersion
			wfc, werr = s.Client.WriteFile(ctx, uri, chunk, "append", tags, true, &exp)
		} else {
			createContent := expectedNext
			if createContent == "" {
				createContent = chunk
			}
			var created bool
			created, wfc, werr = writeIfAbsentViaClient(ctx, s.Client, uri, rel, createContent, tags)
			if werr == nil && !created {
				if attempt < archiveMaxConflictRetries {
					continue
				}
				return ArchiveWriteResult{}, &ArchiveConflictError{Err: errors.New("archive file created concurrently during append")}
			}
		}
		if werr == nil {
			perr := s.persistConfirmedRetry(scope, rel, wfc.Content, wfc.TimestampVersion, uri)
			return archiveWriteResultFrom(rel, uri, wfc.Content, wfc.TimestampVersion, perr), nil
		}
		lastErr = werr
		var vc *openviking.VersionConflictError
		if errors.As(werr, &vc) {
			if attempt < archiveMaxConflictRetries {
				select {
				case <-ctx.Done():
					return ArchiveWriteResult{}, ctx.Err()
				case <-time.After(archiveConflictBackoff):
				}
				continue
			}
			return ArchiveWriteResult{}, &ArchiveConflictError{Err: lastErr}
		}
		var rb *openviking.WriteReadbackError
		if errors.As(werr, &rb) {
			// The write was acknowledged; only a single ReadFile reconcile is allowed.
			rfc, rfound, rrerr := s.Client.ReadFile(ctx, uri)
			if rrerr == nil && rfound && rfc.Content == expectedNext {
				perr := s.persistConfirmedRetry(scope, rel, rfc.Content, rfc.TimestampVersion, uri)
				return archiveWriteResultFrom(rel, uri, rfc.Content, rfc.TimestampVersion, perr), nil
			}
			return ArchiveWriteResult{}, &ArchiveReadbackError{Err: werr}
		}
		return ArchiveWriteResult{}, werr
	}
	return ArchiveWriteResult{}, &ArchiveConflictError{Err: lastErr}
}

func (s *ArchiveStore) Read(ctx context.Context, scope memscope.Scope, rel string) (ArchiveReadResult, error) {
	if s.Client == nil {
		return ArchiveReadResult{}, errors.New("archive store client is required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return ArchiveReadResult{}, err
	}
	fc, found, rerr := s.Client.ReadFile(ctx, uri)
	if rerr != nil {
		return ArchiveReadResult{}, rerr
	}
	return ArchiveReadResult{Rel: rel, URI: uri, Content: fc.Content, Found: found, Version: fc.TimestampVersion}, nil
}

func (s *ArchiveStore) SyncMirror(ctx context.Context, scope memscope.Scope, rel string) (ArchiveReadResult, error) {
	if s.Client == nil {
		return ArchiveReadResult{}, errors.New("archive store client is required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return ArchiveReadResult{}, err
	}
	unlock := lockArchiveKey(s.uriLockKey(uri))
	defer unlock()

	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	fc, found, rerr := s.Client.ReadFile(rctx, uri)
	cancel()
	if rerr != nil {
		return ArchiveReadResult{}, rerr
	}

	if found {
		res := ArchiveReadResult{Rel: rel, URI: uri, Content: fc.Content, Found: true, Version: fc.TimestampVersion}
		perr := s.persistConfirmedWithPrefix(scope, rel, fc.Content, fc.TimestampVersion, uri, "pre-sync-preserve-")
		if perr != nil {
			perr = s.persistConfirmedWithPrefix(scope, rel, fc.Content, fc.TimestampVersion, uri, "pre-sync-preserve-")
		}
		return res, perr
	}

	if err := s.markLocalAbsent(scope, rel, uri, false); err != nil {
		return ArchiveReadResult{}, err
	}
	content := ""
	if mp, ok := archiveMirrorPath(s.homeDir(), scope, rel); ok {
		if b, rerr := os.ReadFile(mp); rerr == nil {
			content = string(b)
		}
	}
	return ArchiveReadResult{Rel: rel, URI: uri, Content: content, Found: false, Version: 0}, nil
}

func backupLocalMirrorBeforeSync(dataDir, rel string, localB []byte, prefix ...string) error {
	pfx := "pre-sync-preserve-"
	if len(prefix) > 0 && prefix[0] != "" {
		pfx = prefix[0]
	}
	backupRoot := filepath.Join(dataDir, "ov-backup")
	if err := os.MkdirAll(backupRoot, 0o755); err != nil {
		return fmt.Errorf("pre-sync local backup failed: %w", err)
	}
	baseName := pfx + time.Now().UTC().Format("20060102T150405.000000000Z")
	var backupDir string
	for n := 0; ; n++ {
		name := baseName
		if n > 0 {
			name = baseName + "-" + strconv.Itoa(n)
		}
		candidate := filepath.Join(backupRoot, name)
		err := os.Mkdir(candidate, 0o755)
		if err == nil {
			backupDir = candidate
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("pre-sync local backup failed: %w", err)
		}
	}
	dst := filepath.Join(backupDir, filepath.FromSlash(rel))
	if !PathWithinRoot(backupDir, dst) {
		return errors.New("pre-sync local backup path outside backup root")
	}
	if err := writeFileAtomic(dst, localB, 0o644); err != nil {
		return fmt.Errorf("pre-sync local backup write failed: %w", err)
	}
	back, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(back, localB) {
		return errors.New("pre-sync local backup verification failed")
	}
	return nil
}

func (s *ArchiveStore) markLocalAbsent(scope memscope.Scope, rel, uri string, removeMirror bool) error {
	if mp, ok := archiveMirrorPath(s.homeDir(), scope, rel); ok {
		if err := clearSidecarEntry(s.dataDir(), mp); err != nil {
			return err
		}
	}
	cacheDir := s.cacheDirFor(scope)
	manifestMu.Lock()
	entries, err := readOVSnapManifestUnlocked(cacheDir)
	if err != nil {
		log.Printf("[persona] resetting unreadable OV snapshot manifest on absent marker: %v", err)
		entries = map[string]ovSnapEntry{}
	}
	delete(entries, uri)
	bumpSnapshotGenLocked(cacheDir, uri)
	err = writeOVSnapManifest(cacheDir, entries)
	manifestMu.Unlock()
	if err != nil {
		return err
	}
	if rel == "MEMORY.md" || strings.HasPrefix(rel, "memory/") {
		if rerr := os.Remove(SnapshotFilePath(cacheDir, uri, rel)); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return rerr
		}
	}
	if removeMirror {
		if mp, ok := archiveMirrorPath(s.homeDir(), scope, rel); ok {
			if rerr := os.Remove(mp); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				return rerr
			}
		}
	}
	return nil
}

func (s *ArchiveStore) Delete(ctx context.Context, scope memscope.Scope, rel string) error {
	if s.Client == nil {
		return errors.New("archive store client is required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return err
	}
	unlock := lockArchiveKey(s.uriLockKey(uri))
	defer unlock()
	if err := s.Client.DeleteFile(ctx, uri, false); err != nil {
		return err
	}
	return s.markLocalAbsent(scope, rel, uri, true)
}
