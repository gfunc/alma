package people

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/lazyre"
	"github.com/yetone/alma/server-go/internal/persona"
)

// TeamReadFunc is nodebridge.Client.TeamRead (readTeamForGo in Node).
type TeamReadFunc func(ctx context.Context, what string, args map[string]string) (*jsonx.Object, error)

// GravatarBase is where a member's avatar hash is fetched (a variable for
// tests).
var GravatarBase = "https://gravatar.com/avatar/"

var avatarHash = lazyre.New(`^[a-f0-9]{64}$`)

// badNameChars is /[\\/:*?"<>|]/g.
const badNameChars = `\/:*?"<>|`

// cleanName is the record's file name: the reserved characters become a
// space, then every run of JS whitespace becomes one space and the ends are
// trimmed.
func cleanName(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if strings.ContainsRune(badNameChars, r) || jsonx.IsJSSpace(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// member is one entry of TeamCore.membersView(): {id, name, avatar}.
type member struct {
	id, name, avatar string
	hasAvatar        bool
}

func readMember(v any) (member, bool) {
	o, ok := jsonx.AsObject(v)
	if !ok {
		return member{}, false
	}
	id, ok1 := o.Val("id").(string)
	name, ok2 := o.Val("name").(string)
	m := member{id: id, name: name}
	switch a := o.Val("avatar").(type) {
	case nil:
	case string:
		m.avatar, m.hasAvatar = a, true
	default:
		return member{}, false
	}
	return m, ok1 && ok2
}

// fromTeam is createPersonFromTeamMember: POST /api/people/from-team. The
// team state is Node's (one TeamRead); a member whose instance joined
// someone else's host asks that host for the list, which stays in Node.
func (s *Service) fromTeam(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	ov := s.ovActive()
	if s.Team == nil {
		if ov {
			httpx.Error(w, r, 503, "Team backend unavailable")
			return nil
		}
		return httpx.ErrDefer
	}
	in, ok := httpx.JSONBody(r, body, over)
	if !ok {
		if ov {
			httpx.Error(w, r, 400, "Invalid JSON body")
			return nil
		}
		return httpx.ErrDefer
	}
	memberID, _ := in.Val("memberId").(string)
	if memberID == "" {
		httpx.Error(w, r, 400, "memberId required")
		return nil
	}
	o, err := s.Team(r.Context(), "members", nil)
	if err != nil || o.Has("error") {
		if ov {
			httpx.Error(w, r, 502, "Failed to read team state")
			return nil
		}
		return httpx.ErrDefer
	}
	if o.Val("hosting") != true {
		if o.Val("member") != false {
			if ov {
				httpx.Error(w, r, 409, "Team profile creation must run on team host in OpenViking mode")
				return nil
			}
			return httpx.ErrDefer // the member relays to its host
		}
		httpx.Error(w, r, 409, "Not in a team")
		return nil
	}
	view, ok := jsonx.AsObject(o.Val("value"))
	if !ok {
		if ov {
			httpx.Error(w, r, 500, "Invalid team member view")
			return nil
		}
		return httpx.ErrDefer
	}
	org, ok := readMember(view.Val("organizer"))
	if !ok {
		if ov {
			httpx.Error(w, r, 500, "Invalid team organizer view")
			return nil
		}
		return httpx.ErrDefer
	}
	// teamName is core.teamName(), which membersView() carries; an older
	// view without it is the organizer's name.
	teamName := org.name
	if t, ok := view.Val("teamName").(string); ok {
		teamName = t
	}
	var entry *member
	if memberID == org.id {
		entry = &org
	} else {
		list, ok := view.Val("members").([]any)
		if !ok {
			if ov {
				httpx.Error(w, r, 500, "Invalid team members view")
				return nil
			}
			return httpx.ErrDefer
		}
		for _, v := range list {
			m, ok := readMember(v)
			if !ok {
				if ov {
					httpx.Error(w, r, 500, "Invalid team member entry")
					return nil
				}
				return httpx.ErrDefer
			}
			if m.id == memberID {
				entry = &m
				break
			}
		}
	}
	if entry == nil {
		httpx.Error(w, r, 404, "No such member")
		return nil
	}
	raw := entry.name
	if v, ok := in.Val("name").(string); ok && jsonx.TrimJS(v) != "" {
		raw = v
	}
	name := cleanName(raw)
	if name == "" || name == "." || name == ".." {
		httpx.Error(w, r, 400, "The member has no usable name")
		return nil
	}
	if strings.ContainsRune(name, 0) {
		if ov {
			httpx.Error(w, r, 400, "The member has no usable name")
			return nil
		}
		return httpx.ErrDefer // fs refuses the path: Node's 500
	}
	if ov {
		return s.fromTeamOV(w, r, in, *entry, teamName, name)
	}
	dir, err := s.Dir()
	if err != nil {
		return httpx.ErrDefer
	}
	if !exists(dir) {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			return httpx.ErrDefer
		}
	}
	existing, err := readPerson(dir, name)
	if err != nil {
		return httpx.ErrDefer
	}
	fm := jsonx.NewObject()
	content := "Team member.\n"
	if teamName != "" {
		content = `Member of the "` + teamName + `" team.` + "\n"
	}
	if existing != nil {
		if prev, ok := jsonx.AsObject(existing.Val("frontmatter")); ok {
			fm = prev.Clone()
		}
		content, _ = existing.Val("content").(string)
	}
	fm.Set("team_member_id", entry.id)
	if teamName != "" {
		fm.Set("team", teamName)
	}
	fmStr, ok := BuildFrontmatter(fm)
	if !ok {
		return httpx.ErrDefer
	}
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(fmStr+content), 0o666); err != nil {
		return httpx.ErrDefer // nothing written: Node's 500
	}
	if entry.hasAvatar && avatarHash.MatchString(entry.avatar) && avatarPath(dir, name) == "" {
		s.fetchAvatar(r.Context(), entry.avatar, filepath.Join(dir, name+".avatar.team.jpg"))
	}
	person, err := readPerson(dir, name)
	if err != nil {
		httpx.Error(w, r, 500, "Failed to create person: "+err.Error())
		return nil
	}
	out := jsonx.NewObject()
	if person != nil {
		out.Set("person", person)
	} else {
		out.Set("person", nil)
	}
	out.Set("created", existing == nil)
	httpx.JSON(w, r, 200, out)
	return nil
}

func (s *Service) fromTeamOV(w http.ResponseWriter, r *http.Request, in *jsonx.Object, entry member, teamName, name string) error {
	rel := "people/" + name + ".md"
	if !persona.ValidateArchiveRel(rel) {
		httpx.Error(w, r, 400, "The member has no usable name")
		return nil
	}
	scope, dir, ok := s.resolvePeopleScope(w, r, in)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.ovArchiveStore(ctx, scope, dir)
	if err != nil {
		httpx.Error(w, r, 502, safePeopleOVError(err))
		return nil
	}

	defaultContent := "Team member.\n"
	if teamName != "" {
		defaultContent = `Member of the "` + teamName + `" team.` + "\n"
	}
	foundInOV := false
	res, uerr := st.Update(ctx, scope, rel, nil, func(cur string, found bool) (string, error) {
		foundInOV = found
		fm := jsonx.NewObject()
		content := defaultContent
		if found && strings.TrimSpace(cur) != "" {
			prevFm, body := ParseFrontmatter(cur)
			fm = prevFm.Clone()
			content = body
		}
		fm.Set("team_member_id", entry.id)
		if teamName != "" {
			fm.Set("team", teamName)
		}
		fmStr, ok := BuildFrontmatter(fm)
		if !ok {
			return "", errors.New("invalid frontmatter values")
		}
		return fmStr + content, nil
	})
	if uerr != nil {
		ovPeopleWriteError(w, r, uerr)
		return nil
	}
	if entry.hasAvatar && avatarHash.MatchString(entry.avatar) && avatarPath(dir, name) == "" {
		s.fetchAvatar(r.Context(), entry.avatar, filepath.Join(dir, name+".avatar.team.jpg"))
	}
	out := jsonx.NewObject()
	out.Set("person", personJSONFromRaw(dir, name, res.Content, res.Synced))
	out.Set("created", !foundInOV)
	httpx.JSON(w, r, 200, out)
	return nil
}

// fetchAvatar is the Gravatar copy: any failure leaves the record without
// one, as Node's catch does.
func (s *Service) fetchAvatar(ctx context.Context, hash, dest string) {
	if s.Fetch == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	if b, ok := s.Fetch(ctx, GravatarBase+hash+"?s=256&d=404"); ok {
		os.WriteFile(dest, b, 0o666)
	}
}
