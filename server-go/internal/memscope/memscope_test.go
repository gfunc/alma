package memscope_test

import (
	"encoding/base64"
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
}
