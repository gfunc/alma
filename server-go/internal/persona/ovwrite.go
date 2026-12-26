package persona

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

type OVFileStore interface {
	ReadFile(ctx context.Context, uri string) (openviking.FileContent, bool, error)
	WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error)
	StatFile(ctx context.Context, uri string) (openviking.FileStat, bool, error)
	DeleteFile(ctx context.Context, uri string, recursive bool) error
}

type ArchiveStore struct {
	Client    OVFileStore
	Paths     memscope.Paths
	Namespace string
	DataDir   string
	Home      string
	CacheDir  string
}

type ArchiveWriteResult struct {
	Rel       string
	URI       string
	Content   string
	Version   int64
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

func UpdateLocalFile(path string, fn func(cur string, found bool) (string, error)) (string, error) {
	unlock := lockArchiveKey("local\n" + filepath.Clean(path))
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

func archiveMirrorPath(home string, scope memscope.Scope, rel string) (string, bool) {
	switch rel {
	case "USER.md":
		switch scope.Kind {
		case memscope.ScopeDefault:
			return filepath.Join(home, ".config", "alma", "USER.md"), true
		case memscope.ScopeBot:
			return filepath.Join(home, ".config", "alma", "bots", scope.BotID, "USER.md"), true
		default:
			return "", false
		}
	}
	if strings.HasPrefix(rel, "people/") && strings.HasSuffix(rel, ".md") {
		name := strings.TrimSuffix(strings.TrimPrefix(rel, "people/"), ".md")
		if name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\") {
			switch scope.Kind {
			case memscope.ScopeDefault:
				return filepath.Join(home, ".config", "alma", "people", name+".md"), true
			case memscope.ScopeBot:
				return filepath.Join(home, ".config", "alma", "bots", scope.BotID, "people", name+".md"), true
			}
		}
	}
	return "", false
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

func (s *ArchiveStore) cacheDirFor(scope memscope.Scope) string {
	if s.CacheDir != "" {
		return s.CacheDir
	}
	return ArchiveScopeCacheDir(s.dataDir(), scope)
}

func (s *ArchiveStore) lockNamespace() string {
	if s.Namespace != "" {
		return s.Namespace
	}
	return s.Paths.UserID
}

func (s *ArchiveStore) uriFor(scope memscope.Scope, rel string) (string, error) {
	uri, err := s.Paths.ArchiveFileURI(scope, rel)
	if err != nil {
		return "", &ArchiveBadRequestError{Msg: err.Error()}
	}
	return uri, nil
}

func (s *ArchiveStore) ConfirmLocal(scope memscope.Scope, rel, content string, version int64, uri string) error {
	return s.persistConfirmed(scope, rel, content, version, uri)
}

func (s *ArchiveStore) persistConfirmed(scope memscope.Scope, rel, content string, version int64, uri string) error {
	cacheDir := s.cacheDirFor(scope)
	manifestMu.Lock()
	entries := readOVSnapManifest(cacheDir)
	entries[ovSnapKey(scope, rel)] = ovSnapEntry{Content: content, Found: true}
	err := writeOVSnapManifest(cacheDir, entries)
	manifestMu.Unlock()
	if err != nil {
		return err
	}
	if rel == "MEMORY.md" || strings.HasPrefix(rel, "memory/") {
		if err := writeFileAtomic(filepath.Join(cacheDir, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return syncUserMirrorSidecar(s.homeDir(), s.dataDir(), scope, rel, content, true, uri, version)
}

func syncUserMirrorSidecar(home, dataDir string, scope memscope.Scope, rel, content string, found bool, uri string, version int64) error {
	mp, ok := archiveMirrorPath(home, scope, rel)
	if !ok {
		return nil
	}
	sidecarMu.Lock()
	defer sidecarMu.Unlock()
	if found {
		if err := writeFileAtomic(mp, []byte(content), 0o644); err != nil {
			return err
		}
	} else {
		if err := os.Remove(mp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	sf := readUserMirrorSyncFile(dataDir)
	key := filepath.Clean(mp)
	if found {
		sum := sha256.Sum256([]byte(content))
		sf.Entries[key] = userMirrorSyncEntry{
			SHA256:   hex.EncodeToString(sum[:]),
			URI:      uri,
			SyncedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
			Version:  version,
		}
	} else {
		delete(sf.Entries, key)
	}
	return writeUserMirrorSyncFile(dataDir, sf)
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
	b, err := json.Marshal(sf)
	if err != nil {
		return err
	}
	return writeFileAtomic(userMirrorSyncPath(dataDir), b, 0o644)
}

func OwnerMirrorValid(mirrorPath, dataDir string) bool {
	if mirrorPath == "" || dataDir == "" {
		return false
	}
	sidecarMu.Lock()
	defer sidecarMu.Unlock()
	sf := readUserMirrorSyncFile(dataDir)
	entry, ok := sf.Entries[filepath.Clean(mirrorPath)]
	if !ok || entry.SHA256 == "" || entry.URI == "" {
		return false
	}
	b, err := os.ReadFile(mirrorPath)
	if err != nil || len(b) == 0 {
		return false
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return false
	}
	sum := sha256.Sum256(b)
	got := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(entry.SHA256)) == 1
}

func versionTimestamp(ms int64) string {
	if ms > 0 {
		return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func (s *ArchiveStore) Write(ctx context.Context, scope memscope.Scope, rel, content string, tags []string) (ArchiveWriteResult, error) {
	return s.Update(ctx, scope, rel, tags, func(string, bool) (string, error) { return content, nil })
}

func (s *ArchiveStore) Update(ctx context.Context, scope memscope.Scope, rel string, tags []string, fn func(cur string, found bool) (string, error)) (ArchiveWriteResult, error) {
	if s.Client == nil || fn == nil {
		return ArchiveWriteResult{}, errors.New("archive store client and update function are required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return ArchiveWriteResult{}, err
	}
	unlock := lockArchiveKey("ov-uri\n" + s.lockNamespace() + "\n" + uri)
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
		}
		next, ferr := fn(base, found)
		if ferr != nil {
			return ArchiveWriteResult{}, &ArchiveBadRequestError{Msg: ferr.Error()}
		}
		var exp *int64
		if found {
			v := cur.TimestampVersion
			exp = &v
		}
		wfc, werr := s.Client.WriteFile(ctx, uri, next, "replace", tags, true, exp)
		if werr == nil {
			perr := s.persistConfirmed(scope, rel, wfc.Content, wfc.TimestampVersion, uri)
			return ArchiveWriteResult{
				Rel: rel, URI: uri, Content: wfc.Content, Version: wfc.TimestampVersion,
				Synced: perr == nil, UpdatedAt: versionTimestamp(wfc.TimestampVersion),
			}, perr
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
			rfc, rfound, rerr := s.Client.ReadFile(ctx, uri)
			if rerr == nil && rfound && rfc.Content == next {
				perr := s.persistConfirmed(scope, rel, rfc.Content, rfc.TimestampVersion, uri)
				return ArchiveWriteResult{
					Rel: rel, URI: uri, Content: rfc.Content, Version: rfc.TimestampVersion,
					Synced: perr == nil, UpdatedAt: versionTimestamp(rfc.TimestampVersion),
				}, perr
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
	unlock := lockArchiveKey("ov-uri\n" + s.lockNamespace() + "\n" + uri)
	defer unlock()

	cur, found, rerr := s.Client.ReadFile(ctx, uri)
	if rerr != nil {
		return ArchiveWriteResult{}, rerr
	}
	base := ""
	if found {
		base = cur.Content
	}
	chunk := text
	if !strings.HasSuffix(chunk, "\n") {
		chunk += "\n"
	}
	if base != "" && !strings.HasSuffix(base, "\n") {
		chunk = "\n" + chunk
	}

	wfc, werr := s.Client.WriteFile(ctx, uri, chunk, "append", tags, true, nil)
	if werr == nil {
		perr := s.persistConfirmed(scope, rel, wfc.Content, wfc.TimestampVersion, uri)
		return ArchiveWriteResult{
			Rel: rel, URI: uri, Content: wfc.Content, Version: wfc.TimestampVersion,
			Synced: perr == nil, UpdatedAt: versionTimestamp(wfc.TimestampVersion),
		}, perr
	}
	var rb *openviking.WriteReadbackError
	if errors.As(werr, &rb) {
		rfc, rfound, rerr := s.Client.ReadFile(ctx, uri)
		probe := strings.TrimSuffix(chunk, "\n")
		if rerr == nil && rfound && probe != "" && strings.Contains(rfc.Content, probe) {
			perr := s.persistConfirmed(scope, rel, rfc.Content, rfc.TimestampVersion, uri)
			return ArchiveWriteResult{
				Rel: rel, URI: uri, Content: rfc.Content, Version: rfc.TimestampVersion,
				Synced: perr == nil, UpdatedAt: versionTimestamp(rfc.TimestampVersion),
			}, perr
		}
		return ArchiveWriteResult{}, &ArchiveReadbackError{Err: werr}
	}
	return ArchiveWriteResult{}, werr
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
	res, err := s.Read(ctx, scope, rel)
	if err != nil {
		return ArchiveReadResult{}, err
	}
	if res.Found {
		return res, s.persistConfirmed(scope, rel, res.Content, res.Version, res.URI)
	}
	return res, s.markLocalAbsent(scope, rel, res.URI)
}

func (s *ArchiveStore) markLocalAbsent(scope memscope.Scope, rel, uri string) error {
	cacheDir := s.cacheDirFor(scope)
	manifestMu.Lock()
	entries := readOVSnapManifest(cacheDir)
	entries[ovSnapKey(scope, rel)] = ovSnapEntry{Found: false}
	err := writeOVSnapManifest(cacheDir, entries)
	manifestMu.Unlock()
	if err != nil {
		return err
	}
	if rel == "MEMORY.md" || strings.HasPrefix(rel, "memory/") {
		if rerr := os.Remove(filepath.Join(cacheDir, filepath.FromSlash(rel))); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return rerr
		}
	}
	return syncUserMirrorSidecar(s.homeDir(), s.dataDir(), scope, rel, "", false, uri, 0)
}

func (s *ArchiveStore) Delete(ctx context.Context, scope memscope.Scope, rel string) error {
	if s.Client == nil {
		return errors.New("archive store client is required")
	}
	uri, err := s.uriFor(scope, rel)
	if err != nil {
		return err
	}
	unlock := lockArchiveKey("ov-uri\n" + s.lockNamespace() + "\n" + uri)
	defer unlock()
	if err := s.Client.DeleteFile(ctx, uri, false); err != nil {
		return err
	}
	return s.markLocalAbsent(scope, rel, uri)
}

func OwnerMirrorAllowed(db *sql.DB, mirrorPath, dataDir string) bool {
	if MemorySourceFromDB(db) != "openviking" {
		return true
	}
	return OwnerMirrorValid(mirrorPath, dataDir)
}
