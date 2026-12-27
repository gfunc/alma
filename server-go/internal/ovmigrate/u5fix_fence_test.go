package ovmigrate_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
	"github.com/yetone/alma/server-go/internal/ovmigrate"
)

type u5fixMemStore struct {
	mu    sync.Mutex
	files map[string]string
	ver   map[string]int64
}

func newU5fixMemStore() *u5fixMemStore {
	return &u5fixMemStore{files: map[string]string{}, ver: map[string]int64{}}
}

func (s *u5fixMemStore) ReadFile(ctx context.Context, uri string) (openviking.FileContent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.files[uri]
	if !ok {
		return openviking.FileContent{}, false, nil
	}
	return openviking.FileContent{Content: c, TimestampVersion: s.ver[uri]}, true, nil
}

func (s *u5fixMemStore) WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[uri] = content
	s.ver[uri]++
	return openviking.FileContent{Content: content, TimestampVersion: s.ver[uri]}, nil
}

func (s *u5fixMemStore) StatFile(ctx context.Context, uri string) (openviking.FileStat, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.files[uri]
	return openviking.FileStat{URI: uri, Size: int64(len(v)), TimestampVersion: s.ver[uri]}, ok, nil
}

func (s *u5fixMemStore) DeleteFile(ctx context.Context, uri string, recursive bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, uri)
	return nil
}

func u5fixLocalTree(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	dataDir := t.TempDir()
	localDir := filepath.Join(home, ".config", "alma")
	if err := os.MkdirAll(filepath.Join(localDir, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "MEMORY.md"), []byte("# memory\nu5fix movable fact\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "memory", "2026-12-26.md"), []byte("daily u5fix entry\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return localDir, dataDir
}

func TestU5FixMigrationBeforeFinalizeFenceBlocksMoveAndDone(t *testing.T) {
	t.Run("first_fence_before_move", func(t *testing.T) {
		localDir, dataDir := u5fixLocalTree(t)
		var currentHash atomic.Value
		origHash := "hashA"
		currentHash.Store(origHash)
		store := &hookStore{mem: newU5fixMemStore(), afterWrite: func(uri string) { currentHash.Store("hashB-superseded") }}
		opts := ovmigrate.Options{
			Store:          store,
			Paths:          memscope.Paths{UserID: "u5fix"},
			Scope:          memscope.Scope{Kind: memscope.ScopeDefault},
			LocalDir:       localDir,
			DataDir:        dataDir,
			DestinationKey: "dest-first-fence",
			BaseURL:        "http://127.0.0.1:19999",
			APIKey:         "k",
			ListLocalMemories: func() ([]ovmigrate.MemoryRow, error) {
				return nil, nil
			},
			BeforeFinalize: func() error {
				if currentHash.Load().(string) != origHash {
					return errors.New("superseded destination")
				}
				return nil
			},
		}
		_, err := ovmigrate.Migrate(context.Background(), opts)
		if err == nil {
			t.Fatal("superseded migration returned nil error")
		}
		if _, statErr := os.Stat(filepath.Join(localDir, "MEMORY.md")); statErr != nil {
			t.Fatalf("local MEMORY.md moved on superseded first fence: %v", statErr)
		}
		if _, statErr := os.Stat(ovmigrate.DonePath(opts)); !os.IsNotExist(statErr) {
			t.Fatalf(".done file exists after superseded fence: %v", statErr)
		}
	})

	t.Run("second_fence_rolls_back_moves", func(t *testing.T) {
		localDir, dataDir := u5fixLocalTree(t)
		var calls atomic.Int32
		opts := ovmigrate.Options{
			Store:          newU5fixMemStore(),
			Paths:          memscope.Paths{UserID: "u5fix"},
			Scope:          memscope.Scope{Kind: memscope.ScopeDefault},
			LocalDir:       localDir,
			DataDir:        dataDir,
			DestinationKey: "dest-second-fence",
			BaseURL:        "http://127.0.0.1:19999",
			APIKey:         "k",
			ListLocalMemories: func() ([]ovmigrate.MemoryRow, error) {
				return nil, nil
			},
			BeforeFinalize: func() error {
				if calls.Add(1) >= 2 {
					return errors.New("superseded right before done")
				}
				return nil
			},
		}
		_, err := ovmigrate.Migrate(context.Background(), opts)
		if err == nil {
			t.Fatal("second fence failure returned nil error")
		}
		if _, statErr := os.Stat(filepath.Join(localDir, "MEMORY.md")); statErr != nil {
			t.Fatalf("local MEMORY.md not rolled back to LocalDir after second fence: %v", statErr)
		}
		if _, statErr := os.Stat(ovmigrate.DonePath(opts)); !os.IsNotExist(statErr) {
			t.Fatalf(".done exists after second fence failure: %v", statErr)
		}
	})
}

type hookStore struct {
	mem        *u5fixMemStore
	afterWrite func(uri string)
}

func (h *hookStore) ReadFile(ctx context.Context, uri string) (openviking.FileContent, bool, error) {
	return h.mem.ReadFile(ctx, uri)
}

func (h *hookStore) WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error) {
	fc, err := h.mem.WriteFile(ctx, uri, content, mode, tags, vectorsOnly, expectedVersion)
	if h.afterWrite != nil {
		h.afterWrite(uri)
	}
	return fc, err
}

func (h *hookStore) StatFile(ctx context.Context, uri string) (openviking.FileStat, bool, error) {
	return h.mem.StatFile(ctx, uri)
}

func (h *hookStore) DeleteFile(ctx context.Context, uri string, recursive bool) error {
	return h.mem.DeleteFile(ctx, uri, recursive)
}

type barrierStore struct {
	mem          *u5fixMemStore
	mu           *sync.Mutex
	inFlight     *int
	maxInFlight  *int
	isA          bool
	isB          bool
	enteredA     chan struct{}
	releaseA     chan struct{}
	enteredCount int
}

func (b *barrierStore) ReadFile(ctx context.Context, uri string) (openviking.FileContent, bool, error) {
	return b.mem.ReadFile(ctx, uri)
}

func (b *barrierStore) StatFile(ctx context.Context, uri string) (openviking.FileStat, bool, error) {
	return b.mem.StatFile(ctx, uri)
}

func (b *barrierStore) DeleteFile(ctx context.Context, uri string, recursive bool) error {
	return b.mem.DeleteFile(ctx, uri, recursive)
}

func (b *barrierStore) WriteFile(ctx context.Context, uri, content, mode string, tags []string, vectorsOnly bool, expectedVersion *int64) (openviking.FileContent, error) {
	b.mu.Lock()
	*b.inFlight++
	if *b.inFlight > *b.maxInFlight {
		*b.maxInFlight = *b.inFlight
	}
	if b.isB {
		b.enteredCount++
	}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		*b.inFlight--
		b.mu.Unlock()
	}()

	if b.isA && b.releaseA != nil {
		select {
		case b.enteredA <- struct{}{}:
		default:
		}
		select {
		case <-b.releaseA:
		case <-time.After(10 * time.Second):
		}
		b.isA = false
	}
	return b.mem.WriteFile(ctx, uri, content, mode, tags, vectorsOnly, expectedVersion)
}

func TestU5FixMigrationSourceScopeSerialization(t *testing.T) {
	localDir, dataDir := u5fixLocalTree(t)

	var mu sync.Mutex
	inFlight := 0
	maxInFlight := 0
	enteredA := make(chan struct{}, 1)
	releaseA := make(chan struct{})

	wrap := &barrierStore{mem: newU5fixMemStore(), mu: &mu, inFlight: &inFlight, maxInFlight: &maxInFlight, isA: true, enteredA: enteredA, releaseA: releaseA}
	optsA := ovmigrate.Options{
		Store: wrap, Paths: memscope.Paths{UserID: "u5fix"}, Scope: memscope.Scope{Kind: memscope.ScopeDefault},
		LocalDir: localDir, DataDir: dataDir, DestinationKey: "src-lock-A", BaseURL: "http://127.0.0.1:1", APIKey: "k",
		ListLocalMemories: func() ([]ovmigrate.MemoryRow, error) { return nil, nil },
	}
	doneA := make(chan error, 1)
	go func() {
		_, err := ovmigrate.Migrate(context.Background(), optsA)
		doneA <- err
	}()

	select {
	case <-enteredA:
	case <-time.After(10 * time.Second):
		t.Fatal("run A never reached barrier WriteFile")
	}

	wrapB := &barrierStore{mem: newU5fixMemStore(), mu: &mu, inFlight: &inFlight, maxInFlight: &maxInFlight, isB: true}
	optsB := optsA
	optsB.Store = wrapB
	optsB.DestinationKey = "src-lock-B"
	doneB := make(chan error, 1)
	go func() {
		_, err := ovmigrate.Migrate(context.Background(), optsB)
		doneB <- err
	}()

	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	enteredBBeforeRelease := wrapB.enteredCount
	mu.Unlock()
	if enteredBBeforeRelease != 0 {
		t.Errorf("run B entered store writes while run A held same LocalDir source lock (enteredB=%d)", enteredBBeforeRelease)
	}

	close(releaseA)
	select {
	case err := <-doneA:
		if err != nil {
			t.Fatalf("run A migrate err: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run A timed out")
	}
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("run B migrate err: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run B timed out")
	}
	mu.Lock()
	defer mu.Unlock()
	if maxInFlight > 1 {
		t.Errorf("max concurrent store uploads across destinations sharing source = %d, want 1", maxInFlight)
	}
}
