package memscope

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

type ScopeKind int

const (
	ScopeDefault ScopeKind = iota
	ScopeBot
	ScopeWorkspace
)

type Scope struct {
	Kind          ScopeKind
	BotID         string
	WorkspacePath string
}

type Paths struct{ UserID string }

func (p Paths) ExplicitMemoryURI(fileSlug string) string {
	stem := fileSlug
	for len(stem) >= 3 && strings.EqualFold(stem[len(stem)-3:], ".md") {
		stem = stem[:len(stem)-3]
	}
	var b strings.Builder
	b.Grow(len(stem))
	prevDot := false
	for _, r := range stem {
		switch {
		case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteByte(byte(r))
			prevDot = false
		case r == '.':
			if !prevDot {
				b.WriteByte('.')
				prevDot = true
			}
		default:
			b.WriteByte('_')
			prevDot = false
		}
	}
	clean := strings.Trim(b.String(), ".")
	if clean == "" {
		clean = "memory"
	}
	return p.ExplicitDirURI() + clean + ".md"
}

func (p Paths) ExplicitDirURI() string {
	return "viking://user/" + p.UserID + "/memories/alma-explicit/"
}

// ArchiveFileURI maps a whitelisted archive file name (MEMORY.md, USER.md,
// memory/YYYY-MM-DD.md, people/<safeName>.md) under the scope's resources root.
func (p Paths) ArchiveFileURI(s Scope, rel string) (string, error) {
	if !safeSegment(p.UserID) {
		return "", errors.New("memscope: Paths.UserID must be a safe non-empty segment")
	}
	var root string
	switch s.Kind {
	case ScopeDefault:
		root = "viking://user/" + p.UserID + "/resources/alma/default"
	case ScopeBot:
		if !safeSegment(s.BotID) {
			return "", errors.New("memscope: ScopeBot requires a safe non-empty BotID")
		}
		root = "viking://user/" + p.UserID + "/resources/alma/bots/" + s.BotID
	case ScopeWorkspace:
		if s.WorkspacePath == "" {
			return "", errors.New("memscope: ScopeWorkspace requires non-empty WorkspacePath")
		}
		root = "viking://user/" + p.UserID + "/resources/alma/workspaces/" + base64.RawURLEncoding.EncodeToString([]byte(s.WorkspacePath))
	default:
		return "", fmt.Errorf("memscope: unknown ScopeKind %d", int(s.Kind))
	}
	if !validArchiveRel(rel) {
		return "", errors.New("memscope: rel is not in the archive file whitelist")
	}
	return root + "/" + rel, nil
}

func (p Paths) SessionID(botID, threadID string) string {
	sum := sha256.Sum256([]byte("alma" + botID + threadID))
	return hex.EncodeToString(sum[:])
}

func (p Paths) PeersRootURI() string {
	return "viking://user/" + p.UserID + "/peers"
}

func (p Paths) MemoriesRootURI() string {
	return "viking://user/" + p.UserID + "/memories"
}

func EncodeMemoryID(uri string) string {
	return "ov_" + base64.RawURLEncoding.EncodeToString([]byte(uri))
}

// DecodeAllowedMemoryID decodes an "ov_" ID and accepts only a single .md file
// directly or nested under this user's memories/ namespace.
func (p Paths) DecodeAllowedMemoryID(id string) (string, error) {
	if !safeSegment(p.UserID) || !strings.HasPrefix(id, "ov_") {
		return "", errors.New("memscope: invalid memory id")
	}
	raw, err := base64.RawURLEncoding.DecodeString(id[len("ov_"):])
	if err != nil {
		return "", errors.New("memscope: memory id is not raw base64url")
	}
	uri := string(raw)
	prefix := p.MemoriesRootURI() + "/"
	if !strings.HasPrefix(uri, prefix) {
		return "", errors.New("memscope: memory id outside user memories namespace")
	}
	rest := uri[len(prefix):]
	if rest == "" || strings.HasSuffix(rest, "/") || !strings.HasSuffix(rest, ".md") || strings.ContainsAny(rest, "\\%") || hasControlRune(rest) {
		return "", errors.New("memscope: memory id must name a single .md file")
	}
	parts := strings.Split(rest, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("memscope: memory id has invalid path segment")
		}
	}
	if len(parts[len(parts)-1]) <= len(".md") {
		return "", errors.New("memscope: memory id filename is empty")
	}
	return uri, nil
}

func safeSegment(s string) bool {
	return s != "" && s != "." && !strings.Contains(s, "/") && !strings.Contains(s, "\\") &&
		!strings.Contains(s, "..") && !hasControlRune(s)
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validArchiveRel(rel string) bool {
	switch rel {
	case "MEMORY.md", "USER.md":
		return true
	}
	if strings.HasPrefix(rel, "memory/") && strings.HasSuffix(rel, ".md") {
		d := rel[len("memory/") : len(rel)-len(".md")]
		if len(d) != 10 || d[4] != '-' || d[7] != '-' {
			return false
		}
		for i := 0; i < len(d); i++ {
			if i == 4 || i == 7 {
				continue
			}
			if d[i] < '0' || d[i] > '9' {
				return false
			}
		}
		t, err := time.Parse("2006-01-02", d)
		return err == nil && t.Format("2006-01-02") == d
	}
	if strings.HasPrefix(rel, "people/") && strings.HasSuffix(rel, ".md") {
		name := rel[len("people/") : len(rel)-len(".md")]
		return safeSegment(name)
	}
	return false
}
