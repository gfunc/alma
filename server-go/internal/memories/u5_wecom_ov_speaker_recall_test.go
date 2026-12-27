package memories

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestU5WecomDistinctSpeakerFactsRecallRealOV(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	u1Tok := "u1honey" + ovRandHex(4)
	u2Tok := "u2astro" + ovRandHex(4)
	u1Text := "Speaker u1 keeps bees and prefers lavender honey " + u1Tok + "\n"
	u2Text := "Speaker u2 images nebulae with a Schmidt-Cassegrain telescope " + u2Tok + "\n"

	u1URI := cl.trackFile(paths.ExplicitDirURI() + "u5-spk-u1-" + ovRandHex(4) + ".md")
	u2URI := cl.trackFile(paths.ExplicitDirURI() + "u5-spk-u2-" + ovRandHex(4) + ".md")
	if u1URI == u2URI {
		t.Fatal("distinct speaker URIs collided")
	}
	if _, err := c.WriteFile(ctx, u1URI, u1Text, "replace", []string{"source=alma", "speaker=wecom:u1"}, true, nil); err != nil {
		t.Fatalf("write u1 fact: %v", err)
	}
	if _, err := c.WriteFile(ctx, u2URI, u2Text, "replace", []string{"source=alma", "speaker=wecom:u2"}, true, nil); err != nil {
		t.Fatalf("write u2 fact: %v", err)
	}

	fc1, found1, err := c.ReadFile(ctx, u1URI)
	if err != nil || !found1 {
		t.Fatalf("read u1 URI back: found=%v err=%v", found1, err)
	}
	fc2, found2, err := c.ReadFile(ctx, u2URI)
	if err != nil || !found2 {
		t.Fatalf("read u2 URI back: found=%v err=%v", found2, err)
	}
	if fc1.Content == fc2.Content || !strings.Contains(fc1.Content, u1Tok) || !strings.Contains(fc2.Content, u2Tok) {
		t.Fatalf("speaker facts must be distinct texts in OV (dedup must not merge them): u1=%q u2=%q", fc1.Content, fc2.Content)
	}

	tagMap, err := ovFetchTagsForURIs(ctx, c, []string{u1URI, u2URI})
	if err != nil {
		t.Fatalf("fetch tags: %v", err)
	}
	hasTag := func(tags []string, want string) bool {
		for _, t := range tags {
			if t == want {
				return true
			}
		}
		return false
	}
	if !hasTag(tagMap[u1URI], "speaker=wecom:u1") || !hasTag(tagMap[u2URI], "speaker=wecom:u2") {
		t.Errorf("namespace tags missing: u1=%v u2=%v", tagMap[u1URI], tagMap[u2URI])
	}

	s, _, _, _, _ := ovNewTestService(t, rawURL, key, func(m map[string]any) {
		m["maxRetrievedMemories"] = float64(1)
	}, ovServiceOpts{})

	progress := func(string, string, []Memory, ...any) {}

	decodeURI := func(id string) string {
		if !strings.HasPrefix(id, "ov_") {
			return ""
		}
		b, err := base64.RawURLEncoding.DecodeString(id[3:])
		if err != nil {
			return ""
		}
		return string(b)
	}

	// U1 recall via real U1 retrieve path for speaker u1 query, then speaker u2 query.
	var r1, r2 retrieval
	for attempt := 0; attempt < 30; attempt++ {
		r1, err = s.retrieve(ctx, retrieveRequest{Message: "lavender honey u1 " + u1Tok, ThreadID: "thr-u5-ov-spk", UserID: "wecom:u1"}, progress)
		if err != nil {
			t.Fatalf("u1 retrieve error: %v", err)
		}
		if strings.Contains(r1.context, u1Tok) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !strings.Contains(r1.context, u1Tok) || strings.Contains(r1.context, u2Tok) {
		t.Errorf("u1 recall context should contain u1 distinct fact token only: %s", r1.context)
	}
	u1TopURIOK := false
	for _, m := range r1.used {
		if decodeURI(m.ID) == u1URI {
			u1TopURIOK = true
		}
	}
	if !u1TopURIOK {
		t.Errorf("u1 recall used entries %v did not include u1 URI", r1.used)
	}

	for attempt := 0; attempt < 30; attempt++ {
		r2, err = s.retrieve(ctx, retrieveRequest{Message: "Schmidt-Cassegrain nebula telescope u2 " + u2Tok, ThreadID: "thr-u5-ov-spk", UserID: "wecom:u2"}, progress)
		if err != nil {
			t.Fatalf("u2 retrieve error: %v", err)
		}
		if strings.Contains(r2.context, u2Tok) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !strings.Contains(r2.context, u2Tok) || strings.Contains(r2.context, u1Tok) {
		t.Errorf("u2 recall context should contain u2 distinct fact token only: %s", r2.context)
	}
	u2TopURIOK := false
	for _, m := range r2.used {
		if decodeURI(m.ID) == u2URI {
			u2TopURIOK = true
		}
	}
	if !u2TopURIOK {
		t.Errorf("u2 recall used entries %v did not include u2 URI", r2.used)
	}
}
