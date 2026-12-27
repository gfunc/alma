package memories

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/persona"
	"github.com/yetone/alma/server-go/internal/threadshttp"
	"github.com/yetone/alma/server-go/internal/turnprep"
)

func TestU5WecomDistinctSpeakerFactsRecallRealOV(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	t.Run("turnprep_userid_from_persisted_turn_rows", func(t *testing.T) {
		db := u5fixSpeakerDB(t)
		eff, err := threadshttp.EffectiveMessages(ctx, db, "t1", "UTC")
		if err != nil {
			t.Fatalf("EffectiveMessages: %v", err)
		}
		prompt := make([]*jsonx.Object, 0, len(eff))
		for _, m := range eff {
			o := jsonx.NewObject()
			o.Set("id", m.ID)
			o.Set("role", m.Role)
			o.Set("parts", m.Parts)
			o.Set("metadata", jsonx.NewObject())
			prompt = append(prompt, o)
		}
		for _, tc := range []struct{ anchor, want string }{
			{"ui-asst-a1", "wecom:u1"},
			{"ui-asst-a2", "wecom:u2"},
		} {
			ext, found, err := persona.TurnUserRowMetadataExt(ctx, db, "t1", tc.anchor)
			if err != nil || !found {
				t.Fatalf("TurnUserRowMetadataExt(%s): found=%v ext=%q err=%v", tc.anchor, found, ext, err)
			}
			got, why := turnprep.AnalysesSections(turnprep.AnalysesInputs{
				ThreadID:           "t1",
				Messages:           prompt,
				Mapping:            &turnprep.ChannelMapping{Platform: "wecom", ExternalUserID: "u2"},
				TurnExternalUserID: ext,
			})
			if why != "" {
				t.Fatalf("AnalysesSections why=%q", why)
			}
			mem, _ := jsonx.AsObject(got.Val("memory"))
			if mem == nil || mem.Val("userId") != tc.want {
				t.Fatalf("anchor %s turnprep memory userId = %v, want %s", tc.anchor, mem.Val("userId"), tc.want)
			}
		}
	})

	t.Run("per_person_ov_people_uris_isolated", func(t *testing.T) {
		home, dataDir := t.TempDir(), t.TempDir()
		st := &persona.ArchiveStore{
			Client:  c,
			Paths:   paths,
			Home:    home,
			DataDir: dataDir,
			CfgHash: persona.ConfigHashForSettings(rawURL, "", "", key),
		}
		scope := memscope.Scope{Kind: memscope.ScopeDefault}
		name1 := "U5SpeakerOne" + ovRandHex(3)
		name2 := "U5SpeakerTwo" + ovRandHex(3)
		rel1 := "people/" + name1 + ".md"
		rel2 := "people/" + name2 + ".md"
		uri1, err := paths.ArchiveFileURI(scope, rel1)
		if err != nil {
			t.Fatal(err)
		}
		uri2, err := paths.ArchiveFileURI(scope, rel2)
		if err != nil {
			t.Fatal(err)
		}
		if uri1 == uri2 {
			t.Fatal("distinct person names produced identical OV people URIs")
		}
		cl.trackFile(uri1)
		cl.trackFile(uri2)

		tok1 := "personfactA" + ovRandHex(4)
		tok2 := "personfactB" + ovRandHex(4)
		if _, err := st.Append(ctx, scope, rel1, "Person one profile fact token "+tok1+" prefers oolong\n", nil); err != nil {
			t.Fatalf("append people 1: %v", err)
		}
		if _, err := st.Append(ctx, scope, rel2, "Person two profile fact token "+tok2+" prefers espresso\n", nil); err != nil {
			t.Fatalf("append people 2: %v", err)
		}

		fc1, found1, err := c.ReadFile(ctx, uri1)
		if err != nil || !found1 {
			t.Fatalf("read people 1 URI: found=%v err=%v", found1, err)
		}
		fc2, found2, err := c.ReadFile(ctx, uri2)
		if err != nil || !found2 {
			t.Fatalf("read people 2 URI: found=%v err=%v", found2, err)
		}
		if !strings.Contains(fc1.Content, tok1) || strings.Contains(fc1.Content, tok2) {
			t.Errorf("people 1 URI content cross-contaminated: %q", fc1.Content)
		}
		if !strings.Contains(fc2.Content, tok2) || strings.Contains(fc2.Content, tok1) {
			t.Errorf("people 2 URI content cross-contaminated: %q", fc2.Content)
		}
	})

	t.Run("shared_thread_recall_and_other_peer_exclusion", func(t *testing.T) {
		sharedTok := "sharedpool" + ovRandHex(5)
		peerTok := "peercanary" + ovRandHex(5)
		sharedURI := cl.trackFile(paths.ExplicitDirURI() + "u5-shared-" + ovRandHex(4) + ".md")
		if _, err := c.WriteFile(ctx, sharedURI, "Shared group tea fact "+sharedTok+" Oolong shared by group\n", "replace", []string{"source=alma"}, true, nil); err != nil {
			t.Fatalf("write shared explicit memory: %v", err)
		}
		peerRoot := cl.trackFile(paths.PeersRootURI() + "/u5-peer-" + ovRandHex(4))
		peerURI := cl.trackFile(peerRoot + "/memories/secret.md")
		if _, err := c.WriteFile(ctx, peerURI, "Other peer secret "+peerTok+" peer private passphrase\n", "replace", nil, true, nil); err != nil {
			t.Fatalf("write peer memory: %v", err)
		}

		s, _, _, _, _ := ovNewTestService(t, rawURL, key, func(m map[string]any) {
			m["maxRetrievedMemories"] = float64(20)
		}, ovServiceOpts{})

		query := "Shared group tea fact " + sharedTok
		for _, uid := range []string{"wecom:u1", "wecom:u2"} {
			found := false
			var lastCtx string
			deadline := time.Now().Add(25 * time.Second)
			for time.Now().Before(deadline) {
				r, err := s.retrieve(ctx, retrieveRequest{Message: query, ThreadID: "thr-u5-shared-spk", UserID: uid}, func(string, string, []Memory, ...any) {})
				if err != nil {
					t.Fatalf("retrieve %s: %v", uid, err)
				}
				lastCtx = r.context
				if strings.Contains(lastCtx, peerTok) {
					t.Fatalf("speaker %s recall leaked other_peer canary %s: %s", uid, peerTok, lastCtx)
				}
				if strings.Contains(lastCtx, sharedTok) {
					found = true
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !found {
				t.Fatalf("speaker %s did not recall shared thread/bot memory within budget; last=%s", uid, lastCtx)
			}
		}
	})
}
