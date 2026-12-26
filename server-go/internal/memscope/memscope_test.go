package memscope_test

import (
	"encoding/base64"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/memscope"
)

func TestExplicitURIs(t *testing.T) {
	p := memscope.Paths{UserID: "u1"}
	if got, want := p.ExplicitDirURI(), "viking://user/u1/memories/alma-explicit/"; got != want {
		t.Fatalf("ExplicitDirURI = %q, want %q", got, want)
	}
	for _, slug := range []string{"pref-abc123", "pref-abc123.md"} {
		if got, want := p.ExplicitMemoryURI(slug), "viking://user/u1/memories/alma-explicit/pref-abc123.md"; got != want {
			t.Fatalf("ExplicitMemoryURI(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestRootURIs(t *testing.T) {
	p := memscope.Paths{UserID: "alice"}
	if got, want := p.PeersRootURI(), "viking://user/alice/peers"; got != want {
		t.Fatalf("PeersRootURI = %q, want %q", got, want)
	}
	if got, want := p.MemoriesRootURI(), "viking://user/alice/memories"; got != want {
		t.Fatalf("MemoriesRootURI = %q, want %q", got, want)
	}
}

func TestSessionID(t *testing.T) {
	p := memscope.Paths{UserID: "ignored"}
	const want = "3abd7139c666b933c40fc07d868911b6ee6845add3ced688e6bfdb7b0621cfce"
	if got := p.SessionID("bot1", "thread1"); got != want {
		t.Fatalf("SessionID(bot1, thread1) = %q, want %q (sha256 hex of literal 'almabot1thread1')", got, want)
	}
	if got := p.SessionID("", ""); len(got) != 64 {
		t.Fatalf("SessionID 64-hex length check failed: %q", got)
	}
}

func TestArchiveFileURIValid(t *testing.T) {
	const ws = "/home/georgefu/Projects/alma"
	const wsB64 = "L2hvbWUvZ2VvcmdlZnUvUHJvamVjdHMvYWxtYQ"
	if got := base64.RawURLEncoding.EncodeToString([]byte(ws)); got != wsB64 {
		t.Fatalf("test fixture base64 mismatch: %q", got)
	}
	cases := []struct {
		name string
		s    memscope.Scope
		rel  string
		want string
	}{
		{"default memory", memscope.Scope{Kind: memscope.ScopeDefault}, "MEMORY.md", "viking://user/u1/resources/alma/default/MEMORY.md"},
		{"default user", memscope.Scope{Kind: memscope.ScopeDefault}, "USER.md", "viking://user/u1/resources/alma/default/USER.md"},
		{"daily note", memscope.Scope{Kind: memscope.ScopeDefault}, "memory/2026-02-28.md", "viking://user/u1/resources/alma/default/memory/2026-02-28.md"},
		{"leap day valid", memscope.Scope{Kind: memscope.ScopeDefault}, "memory/2028-02-29.md", "viking://user/u1/resources/alma/default/memory/2028-02-29.md"},
		{"person file", memscope.Scope{Kind: memscope.ScopeDefault}, "people/alice.md", "viking://user/u1/resources/alma/default/people/alice.md"},
		{"person unicode", memscope.Scope{Kind: memscope.ScopeDefault}, "people/张三.md", "viking://user/u1/resources/alma/default/people/张三.md"},
		{"bot memory", memscope.Scope{Kind: memscope.ScopeBot, BotID: "bot-7"}, "MEMORY.md", "viking://user/u1/resources/alma/bots/bot-7/MEMORY.md"},
		{"bot user", memscope.Scope{Kind: memscope.ScopeBot, BotID: "bot-7"}, "USER.md", "viking://user/u1/resources/alma/bots/bot-7/USER.md"},
		{"workspace user", memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: ws}, "USER.md", "viking://user/u1/resources/alma/workspaces/" + wsB64 + "/USER.md"},
		{"workspace people", memscope.Scope{Kind: memscope.ScopeWorkspace, WorkspacePath: ws}, "people/bob.md", "viking://user/u1/resources/alma/workspaces/" + wsB64 + "/people/bob.md"},
	}
	p := memscope.Paths{UserID: "u1"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.ArchiveFileURI(tc.s, tc.rel)
			if err != nil || got != tc.want {
				t.Fatalf("ArchiveFileURI(%+v, %q) = (%q, %v), want (%q, nil)", tc.s, tc.rel, got, err, tc.want)
			}
		})
	}
}

func TestArchiveFileURIRejects(t *testing.T) {
	badRels := []string{
		"", "../../x", "../MEMORY.md", "/MEMORY.md", "foo.md", "MEMORY.md.bak",
		"memory/2026-99-99.md", "memory/2026-02-30.md", "memory/2026-13-01.md", "memory/2026-00-10.md",
		"memory/2026-2-03.md", "memory/2026-02-3.md", "memory/2026-02-28.txt", "memory/2026-02-28.md/extra",
		"memory/../USER.md", "memory/2026-02-28.md/",
		"people/a/b.md", "people/../x.md", "people/.md", "people/a..b.md", "people/foo.txt",
		`people/a\b.md`, "people/sub\\x.md", "USER.md/", "MEMORY.md\n",
	}
	p := memscope.Paths{UserID: "u1"}
	for _, rel := range badRels {
		if got, err := p.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, rel); err == nil || got != "" {
			t.Fatalf("ArchiveFileURI(default, %q) = (%q, %v), want non-nil error and empty uri", rel, got, err)
		}
	}

	badScopes := []memscope.Scope{
		{Kind: memscope.ScopeBot, BotID: ""},
		{Kind: memscope.ScopeBot, BotID: "."},
		{Kind: memscope.ScopeBot, BotID: ".."},
		{Kind: memscope.ScopeBot, BotID: "../evil"},
		{Kind: memscope.ScopeBot, BotID: "a/b"},
		{Kind: memscope.ScopeWorkspace, WorkspacePath: ""},
		{Kind: memscope.ScopeKind(99)},
		{Kind: memscope.ScopeKind(-1)},
	}
	for _, s := range badScopes {
		if got, err := p.ArchiveFileURI(s, "MEMORY.md"); err == nil || got != "" {
			t.Fatalf("ArchiveFileURI(bad scope %+v, MEMORY.md) = (%q, %v), want non-nil error", s, got, err)
		}
	}
	for _, badUID := range []string{"", ".", "..", "a/b", `a\b`, "../u1", "u1/..", "u1\n"} {
		badP := memscope.Paths{UserID: badUID}
		if got, err := badP.ArchiveFileURI(memscope.Scope{Kind: memscope.ScopeDefault}, "MEMORY.md"); err == nil || got != "" {
			t.Fatalf("ArchiveFileURI with unsafe UserID %q = (%q, %v), want non-nil error and empty uri", badUID, got, err)
		}
	}
}

func TestEncodeDecodeMemoryID(t *testing.T) {
	p := memscope.Paths{UserID: "u1"}
	valid := []string{
		"viking://user/u1/memories/alma-explicit/foo-abc.md",
		"viking://user/u1/memories/profile.md",
		"viking://user/u1/memories/preferences/alice/topic.md",
	}
	for _, uri := range valid {
		id := memscope.EncodeMemoryID(uri)
		if len(id) <= 3 || id[:3] != "ov_" {
			t.Fatalf("EncodeMemoryID(%q) = %q, want ov_ prefix", uri, id)
		}
		for _, r := range id {
			if r == '/' || r == '+' || r == '=' {
				t.Fatalf("EncodeMemoryID(%q) contains non-RawURL character %q in %q", uri, r, id)
			}
		}
		got, err := p.DecodeAllowedMemoryID(id)
		if err != nil || got != uri {
			t.Fatalf("DecodeAllowedMemoryID(%q) = (%q, %v), want (%q, nil)", id, got, err, uri)
		}
	}

	encode := func(s string) string { return "ov_" + base64.RawURLEncoding.EncodeToString([]byte(s)) }
	badIDs := []string{
		"",
		"ov_",
		"not-an-ov-prefix",
		"ov_!!!notbase64",
		base64.RawURLEncoding.EncodeToString([]byte("viking://user/u1/memories/alma-explicit/foo.md")),
		encode("viking://user/u1/resources/alma/default/MEMORY.md"),
		encode("viking://user/u1/resources/alma-explicit/foo.md"),
		encode("viking://user/u2/memories/alma-explicit/x.md"),
		encode("viking://user/u10/memories/alma-explicit/x.md"),
		encode("viking://user/u1/memoriesx/foo.md"),
		encode("viking://user/u1/memories/"),
		encode("viking://user/u1/memories/alma-explicit/x.md/"),
		encode("viking://user/u1/memories/preferences/"),
		encode("viking://user/u1/memories/preferences"),
		encode("viking://user/u1/memories/alma-explicit"),
		encode("viking://user/u1/memories/../resources/x.md"),
		encode("viking://user/u1/memories/./x.md"),
		encode("viking://user/u1/memories//x.md"),
		encode("viking://user/u1/peers/peer1/memories/x.md"),
	}
	for _, id := range badIDs {
		if got, err := p.DecodeAllowedMemoryID(id); err == nil || got != "" {
			t.Fatalf("DecodeAllowedMemoryID(%q) = (%q, %v), want non-nil error and empty uri", id, got, err)
		}
	}

	rests := []string{
		"alma-explicit/%2e%2e/x.md",
		"alma-explicit/%2E%2E/x.md",
		"%2e%2e/x.md",
		"alma-explicit/a%2fb.md",
		"alma-explicit/a%2Fb.md",
		"alma-explicit/a\tb.md",
		"alma-explicit/a\x7fb.md",
		"alma-explicit/a\x01b.md",
		"alma-explicit/%25.md",
	}
	for _, rest := range rests {
		rawURI := "viking://user/u1/memories/" + rest
		id := memscope.EncodeMemoryID(rawURI)
		if got, err := p.DecodeAllowedMemoryID(id); err == nil || got != "" {
			t.Fatalf("DecodeAllowedMemoryID for rest %q = (%q, %v), want non-nil error and empty uri", rest, got, err)
		}
	}
}

func TestExplicitMemoryURISanitizesSlugs(t *testing.T) {
	p := memscope.Paths{UserID: "u1"}
	dir := p.ExplicitDirURI()
	inputs := []string{
		"../../peers/evil",
		"a/b/c",
		"..",
		"...",
		"",
		"foo.md.md",
		"my memory",
		"foo.md",
		"foo.MD",
		`..\evil\path`,
		".hidden",
		".",
		"a\x00\x1f\x7fb",
		"pref-abc123",
	}
	for _, slug := range inputs {
		got := p.ExplicitMemoryURI(slug)
		if !strings.HasPrefix(got, dir) {
			t.Errorf("ExplicitMemoryURI(%q) = %q, want prefix %q", slug, got, dir)
			continue
		}
		name := strings.TrimPrefix(got, dir)
		if name == "" || strings.Contains(name, "/") || strings.Contains(name, `\`) || strings.Contains(name, "..") {
			t.Errorf("ExplicitMemoryURI(%q) remainder %q is not a single safe filename", slug, name)
		}
		if !strings.HasSuffix(name, ".md") || len(name) <= len(".md") {
			t.Errorf("ExplicitMemoryURI(%q) remainder %q must end in non-empty .md filename", slug, name)
		}
		for _, r := range name {
			ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
			if !ok {
				t.Errorf("ExplicitMemoryURI(%q) remainder %q has disallowed rune %q", slug, name, r)
			}
		}
	}
	if got := p.ExplicitMemoryURI("my memory"); got != dir+"my_memory.md" {
		t.Fatalf("ExplicitMemoryURI(my memory) = %q, want %q", got, dir+"my_memory.md")
	}
	for _, emptyish := range []string{"", ".", "..", "..."} {
		if got := p.ExplicitMemoryURI(emptyish); got != dir+"memory.md" {
			t.Fatalf("ExplicitMemoryURI(%q) = %q, want fallback %q", emptyish, got, dir+"memory.md")
		}
	}
}

func TestMemscopePackagePurity(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir package dir: %v", err)
	}
	banned := map[string]bool{
		"net":          true,
		"net/http":     true,
		"os":           true,
		"os/exec":      true,
		"syscall":      true,
		"database/sql": true,
	}
	fset := token.NewFileSet()
	parsedFiles := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse imports of %s: %v", name, err)
		}
		parsedFiles++
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, name, err)
			}
			if banned[path] {
				t.Errorf("memscope non-test file %s imports forbidden package %q", name, path)
			}
		}
	}
	if parsedFiles == 0 {
		t.Fatal("purity test parsed 0 non-test Go files, check test working directory")
	}
}
