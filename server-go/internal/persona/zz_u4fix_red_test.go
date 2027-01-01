package persona

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

type u4fixBatchReaderFunc func(ctx context.Context, uris []string) map[string]FileResult

func (f u4fixBatchReaderFunc) ReadBatch(ctx context.Context, uris []string) map[string]FileResult {
	return f(ctx, uris)
}

func TestU4FixLoadOVHealthyNeverTouchesLocalUserMirror(t *testing.T) {
	c, _, _, paths := personaTestOV(t)
	home, dataDir := setupOVIsolatedHome(t)

	t.Run("OV 404 on bot USER.md never deletes local bot mirror or forges sidecar", func(t *testing.T) {
		botID := "u4fixm404" + ovTestSuffix()
		scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
		uri, err := paths.ArchiveFileURI(scope, "USER.md")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		_ = c.DeleteFile(ctx, uri, false)
		t.Cleanup(func() {
			_ = c.DeleteFile(context.Background(), strings.TrimSuffix(uri, "/USER.md"), true)
		})

		mirror := filepath.Join(home, ".config", "alma", "bots", botID, "USER.md")
		localOrig := "---\nname: LocalPartner\n---\nLOCAL_BOT_USER_UNSYNCED_ORIGINAL\n"
		if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mirror, []byte(localOrig), 0o644); err != nil {
			t.Fatal(err)
		}

		deps := OVDeps{
			Reader:   NewOVBatchReader(c),
			Paths:    paths,
			Timeout:  3 * time.Second,
			CacheDir: filepath.Join(dataDir, "ov-cache", "u4fix-b404"),
		}
		res, lerr := LoadOV(ctx, Request{BotID: botID, Today: "2026-12-27", Yesterday: "2026-12-26"}, deps)
		if lerr != nil || res.Degraded {
			t.Fatalf("LoadOV healthy read with OV 404 must not fail or mark degraded: err=%v degraded=%v", lerr, res.Degraded)
		}
		b, rerr := os.ReadFile(mirror)
		if rerr != nil || string(b) != localOrig {
			t.Fatalf("LoadOV healthy OV 404 deleted or changed local bot USER.md mirror: bytes=%q err=%v", b, rerr)
		}
		if OwnerMirrorValid(mirror, dataDir) {
			t.Fatal("unsynced local mirror on OV 404 must not pass OwnerMirrorValid")
		}
	})

	t.Run("OV 200 divergent USER.md never overwrites unsynced local global mirror on turn", func(t *testing.T) {
		scopeDef := memscope.Scope{Kind: memscope.ScopeDefault}
		uri, err := paths.ArchiveFileURI(scopeDef, "USER.md")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		prev, prevFound, rerr := c.ReadFile(ctx, uri)
		if rerr != nil {
			t.Fatal(rerr)
		}
		t.Cleanup(func() {
			if prevFound {
				writeOVArchiveTestFile(t, c, uri, prev.Content)
			} else {
				deleteOVTestURIs(t, c, uri)
			}
		})

		localOrig := "---\nname: LegacyLocalOwner\n---\nLOCAL_DIVERGENT_USER_PRESERVE_BYTES\n"
		mirror := filepath.Join(home, ".config", "alma", "USER.md")
		if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mirror, []byte(localOrig), 0o644); err != nil {
			t.Fatal(err)
		}
		ovOther := "---\nname: OVRemoteOwner\n---\nOV_REMOTE_DIVERGENT_USER_MARKER\n"
		writeOVArchiveTestFile(t, c, uri, ovOther)

		cacheDir := filepath.Join(dataDir, "ov-cache", "u4fix-b200")
		deps := OVDeps{Reader: NewOVBatchReader(c), Paths: paths, Timeout: 3 * time.Second, CacheDir: cacheDir}
		res, lerr := LoadOV(ctx, Request{Today: "2026-12-27", Yesterday: "2026-12-26"}, deps)
		if lerr != nil || res.Degraded {
			t.Fatalf("LoadOV healthy divergent read failed: err=%v degraded=%v", lerr, res.Degraded)
		}
		if !strings.Contains(res.Context.UserContext, "OV_REMOTE_DIVERGENT_USER_MARKER") {
			t.Fatalf("healthy LoadOV prompt context should use OV content: %q", res.Context.UserContext)
		}
		b, ferr := os.ReadFile(mirror)
		if ferr != nil || string(b) != localOrig {
			t.Fatalf("healthy LoadOV overwrote local unsynced USER.md mirror: got=%q err=%v want=%q", string(b), ferr, localOrig)
		}
		if OwnerMirrorValid(mirror, dataDir) {
			t.Fatal("LoadOV turn refresh must not mark unsynced local USER.md as OV-synced owner mirror")
		}
	})
}

func TestU4FixLoadOVCorruptSnapshotManifestError(t *testing.T) {
	_, _, _, paths := personaTestOV(t)
	_, dataDir := setupOVIsolatedHome(t)
	cacheDir := filepath.Join(dataDir, "ov-cache", "corruptmanifest")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ov-snapshot.json", "snapshots.json"} {
		if err := os.WriteFile(filepath.Join(cacheDir, name), []byte("{corrupt-not-json"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reader := u4fixBatchReaderFunc(func(_ context.Context, uris []string) map[string]FileResult {
		out := make(map[string]FileResult, len(uris))
		for _, u := range uris {
			out[u] = FileResult{Err: errors.New("injected OV read outage")}
		}
		return out
	})
	res, err := LoadOV(context.Background(), Request{Today: "2026-12-27", Yesterday: "2026-12-26"}, OVDeps{
		Reader: reader, Paths: paths, Timeout: 200 * time.Millisecond, CacheDir: cacheDir,
	})
	if err == nil {
		t.Fatalf("LoadOV with corrupt snapshot manifest and OV outage must return explicit error, got nil err and Context=%+v", res.Context)
	}
}

func TestU4FixOwnerMirrorSidecarBindingLocalChecks(t *testing.T) {
	home, dataDir := setupOVIsolatedHome(t)
	mirror := filepath.Join(home, ".config", "alma", "USER.md")
	if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: SidecarTest\n---\nsidecar body bytes\n"
	if err := os.WriteFile(mirror, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])

	writeSidecar := func(entry map[string]any) {
		t.Helper()
		sf := map[string]any{"entries": map[string]any{filepath.Clean(mirror): entry}}
		p := filepath.Join(dataDir, "ov-cache", "user_md_sync.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(sf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeSidecar(map[string]any{
		"sha256":  sha,
		"uri":     "viking://user/u/resources/alma/default/USER.md",
		"rel":     "USER.md",
		"cfgHash": "cfg-bind-1",
	})
	createOwnerTestDB(t, dataDir)
	if !OwnerMirrorValid(mirror, dataDir) {
		t.Fatal("control: well-formed sidecar with cfgHash and matching scope/URI/hash must be valid when DB source has no OV override")
	}

	writeSidecar(map[string]any{
		"sha256": sha,
		"uri":    "viking://user/u/resources/alma/default/USER.md",
	})
	if OwnerMirrorValid(mirror, dataDir) {
		t.Error("sidecar without cfgHash (pre-upgrade format) must fail closed")
	}

	writeSidecar(map[string]any{
		"sha256":  sha,
		"uri":     "viking://user/u/resources/alma/bots/otherBot/USER.md",
		"rel":     "USER.md",
		"cfgHash": "cfg-bind-1",
	})
	if OwnerMirrorValid(mirror, dataDir) {
		t.Error("global USER.md mirror with bot-scoped sidecar URI must fail closed")
	}

	writeSidecar(map[string]any{
		"sha256":  sha,
		"uri":     "viking://user/u/resources/alma/default/USER.md",
		"rel":     "USER.md",
		"cfgHash": "cfg-bind-1",
	})
	otherFile := filepath.Join(home, "elsewhere.txt")
	if err := os.WriteFile(otherFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(mirror); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherFile, mirror); err != nil {
		t.Fatal(err)
	}
	if OwnerMirrorValid(mirror, dataDir) {
		t.Error("symlink local USER.md mirror must fail closed")
	}
}

func TestU4FixArchiveAppendExactReadbackReconcile(t *testing.T) {
	c, rawURL, key, paths := personaTestOV(t)
	home, dataDir := setupOVIsolatedHome(t)
	_ = home
	botID := "u4fixrb" + ovTestSuffix()
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	uri, err := paths.ArchiveFileURI(scope, "MEMORY.md")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), strings.TrimSuffix(uri, "/MEMORY.md"), true) })

	if _, err := c.WriteFile(ctx, uri, "prefix alpha\n", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}

	var failNextRead atomic.Int32
	proxy := newPersonaNarrowProxy(t, rawURL, func(r *http.Request, body []byte) (int, string) {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/api/v1/content/write") {
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			if m["mode"] == "append" {
				failNextRead.Store(1)
				return 200, `{"status":"ok","result":{"uri":"` + uri + `","mode":"append","written_bytes":6,"content_updated":true}}`
			}
		}
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/api/v1/content/read") {
			if failNextRead.CompareAndSwap(1, 0) {
				return 502, `{"status":"error","error":{"code":"INJECTED_READBACK_502"}}`
			}
		}
		return 0, ""
	})
	pc, err := openviking.New(openviking.Config{BaseURL: proxy.URL(), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	st := &ArchiveStore{Client: pc, Paths: paths, Namespace: "u4fix-rb-" + botID, DataDir: dataDir}
	_, werr := st.Append(ctx, scope, "MEMORY.md", "alpha", nil)
	var rbErr *ArchiveReadbackError
	if !errors.As(werr, &rbErr) {
		t.Fatalf("append reconcile with stale non-exact content (substring match only) must return ArchiveReadbackError, got err=%v", werr)
	}
	got, found, rerr := c.ReadFile(ctx, uri)
	if rerr != nil || !found || got.Content != "prefix alpha\n" {
		t.Fatalf("reconcile must never blindly re-append to OV: found=%v content=%q err=%v", found, got.Content, rerr)
	}
}

func TestU4FixArchiveAppendVersionPreconditionSeparatorAndIfAbsent(t *testing.T) {
	c, rawURL, key, paths := personaTestOV(t)
	home, dataDir := setupOVIsolatedHome(t)
	botID := "u4fixav" + ovTestSuffix()
	scope := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID}
	uri, err := paths.ArchiveFileURI(scope, "MEMORY.md")
	if err != nil {
		t.Fatal(err)
	}
	rootURI := strings.TrimSuffix(uri, "/MEMORY.md")
	t.Cleanup(func() { _ = c.DeleteFile(context.Background(), rootURI, true) })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	if _, err := c.WriteFile(ctx, uri, "start", "replace", nil, true, nil); err != nil {
		t.Fatal(err)
	}

	var sawAppendExpectedVersion atomic.Bool
	var injected atomic.Int32
	proxy := newPersonaNarrowProxy(t, rawURL, func(r *http.Request, body []byte) (int, string) {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/api/v1/content/write") {
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			if m["mode"] == "append" {
				if _, ok := m["expected_timestamp_version"]; ok {
					sawAppendExpectedVersion.Store(true)
				}
				if injected.CompareAndSwap(0, 1) {
					wctx, wc := context.WithTimeout(context.Background(), 10*time.Second)
					_, werr := c.WriteFile(wctx, uri, "start\n", "replace", nil, true, nil)
					wc()
					if werr != nil {
						t.Errorf("injected external write failed: %v", werr)
					}
				}
			}
		}
		return 0, ""
	})
	pc, err := openviking.New(openviking.Config{BaseURL: proxy.URL(), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	st := &ArchiveStore{Client: pc, Paths: paths, Namespace: "u4fix-av-" + botID, DataDir: dataDir, Home: home}
	if _, werr := st.Append(ctx, scope, "MEMORY.md", "note", nil); werr != nil {
		t.Errorf("versioned append with conflict retry should succeed after concurrent external edit, got err=%v", werr)
	}
	if !sawAppendExpectedVersion.Load() {
		t.Error("Append mode=append request must carry expected_timestamp_version precondition")
	}
	fc, found, rerr := c.ReadFile(ctx, uri)
	if rerr != nil || !found || fc.Content != "start\nnote\n" {
		t.Errorf("separator must be recomputed on retry after external newline edit: got=%q want=%q err=%v", fc.Content, "start\nnote\n", rerr)
	}

	t.Run("missing file Append uses atomic if_absent create", func(t *testing.T) {
		scope2 := memscope.Scope{Kind: memscope.ScopeBot, BotID: botID + "b"}
		uri2, _ := paths.ArchiveFileURI(scope2, "MEMORY.md")
		root2 := strings.TrimSuffix(uri2, "/MEMORY.md")
		_ = c.DeleteFile(ctx, root2, true)
		t.Cleanup(func() { _ = c.DeleteFile(context.Background(), root2, true) })

		var sawIfAbsent atomic.Bool
		proxy2 := newPersonaNarrowProxy(t, rawURL, func(r *http.Request, body []byte) (int, string) {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/api/v1/content/batch-write") {
				var m map[string]any
				if json.Unmarshal(body, &m) == nil {
					if ops, ok := m["operations"].([]any); ok && len(ops) > 0 {
						if op, ok := ops[0].(map[string]any); ok && op["if_absent"] == true {
							sawIfAbsent.Store(true)
						}
					}
				}
			}
			return 0, ""
		})
		pc2, err := openviking.New(openviking.Config{BaseURL: proxy2.URL(), APIKey: key})
		if err != nil {
			t.Fatal(err)
		}
		st2 := &ArchiveStore{Client: pc2, Paths: paths, Namespace: "u4fix-av2-" + botID, DataDir: dataDir, Home: home}
		if _, werr := st2.Append(ctx, scope2, "MEMORY.md", "fresh line", nil); werr != nil {
			t.Fatalf("Append on missing file failed: %v", werr)
		}
		if !sawIfAbsent.Load() {
			t.Fatal("Append on missing file must create atomically via batch-write if_absent=true")
		}
		got, found, rerr := c.ReadFile(ctx, uri2)
		if rerr != nil || !found || !strings.Contains(got.Content, "fresh line") {
			t.Fatalf("missing file append content not in OV: found=%v got=%q err=%v", found, got.Content, rerr)
		}
	})
}

func ovTestSuffix() string {
	return strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "") + hexRand4()
}

func hexRand4() string {
	var b [2]byte
	s := sha256.Sum256([]byte(time.Now().String()))
	copy(b[:], s[:2])
	return hex.EncodeToString(b[:])
}
