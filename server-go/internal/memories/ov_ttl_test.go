package memories

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
)

func TestIsExpiredTemporaryEntryPure(t *testing.T) {
	now := time.Unix(1000, 0)
	cases := []struct {
		name string
		tags []string
		want bool
	}{
		{"expired past", []string{"durability=temporary", "expires_at=900"}, true},
		{"expires at exact now", []string{"durability=temporary", "expires_at=1000"}, true},
		{"future not expired", []string{"durability=temporary", "expires_at=1001"}, false},
		{"permanent with stale expires_at never expires", []string{"durability=permanent", "expires_at=1"}, false},
		{"expires_at without durability tag", []string{"expires_at=1"}, false},
		{"temporary without expires_at", []string{"durability=temporary"}, false},
		{"temporary with unparseable expires_at", []string{"durability=temporary", "expires_at=soon"}, false},
		{"nil tags", nil, false},
		{"other tags only", []string{"source=alma", "bot=b1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isExpiredTemporaryEntry(tc.tags, now); got != tc.want {
				t.Fatalf("isExpiredTemporaryEntry(%v, now=1000) = %v, want %v", tc.tags, got, tc.want)
			}
		})
	}
}

func TestOVTemporaryTTLFilterAndSweepRealOV(t *testing.T) {
	c, rawURL, key, paths := liveOVTestEnv(t)
	cl := newOVCleaner(t, c, rawURL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	now := time.Now()
	tok := "ovttl" + ovRandHex(5)
	past := strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)
	future := strconv.FormatInt(now.Add(time.Hour).Unix(), 10)

	expURI := cl.trackFile(paths.ExplicitDirURI() + "ttl-exp-" + ovRandHex(4) + ".md")
	freshURI := cl.trackFile(paths.ExplicitDirURI() + "ttl-fresh-" + ovRandHex(4) + ".md")
	permURI := cl.trackFile(paths.ExplicitDirURI() + "ttl-perm-" + ovRandHex(4) + ".md")

	if _, err := c.WriteFile(ctx, expURI, "Temporary expired TTL note "+tok+" markerTTLExpired\n", "replace", []string{"source=alma", "durability=temporary", "expires_at=" + past}, true, nil); err != nil {
		t.Fatalf("write expired temp: %v", err)
	}
	if _, err := c.WriteFile(ctx, freshURI, "Temporary fresh TTL note "+tok+" markerTTLFresh\n", "replace", []string{"source=alma", "durability=temporary", "expires_at=" + future}, true, nil); err != nil {
		t.Fatalf("write fresh temp: %v", err)
	}
	if _, err := c.WriteFile(ctx, permURI, "Permanent TTL note "+tok+" markerTTLPerm\n", "replace", []string{"source=alma", "durability=permanent", "expires_at=" + past}, true, nil); err != nil {
		t.Fatalf("write permanent with stale expires_at: %v", err)
	}

	s, _, reg, embedCalls, _ := ovNewTestService(t, rawURL, key, func(m map[string]any) {
		m["maxRetrievedMemories"] = float64(20)
	}, ovServiceOpts{})
	srv := httptest.NewServer(ovHTTPHandler(reg))
	defer srv.Close()

	st, raw, _ := ovDoHTTP(t, srv, http.MethodGet, "/api/memories?limit=1000&offset=0", nil)
	if st != http.StatusOK {
		t.Fatalf("OV list status = %d body=%s", st, raw)
	}
	listedIDs := ovRowIDs(ovDecodeRows(t, raw))
	expID := memscope.EncodeMemoryID(expURI)
	freshID := memscope.EncodeMemoryID(freshURI)
	permID := memscope.EncodeMemoryID(permURI)
	if containsStr(listedIDs, expID) {
		t.Fatal("expired temporary memory still present in list results before physical sweep")
	}
	if !containsStr(listedIDs, freshID) || !containsStr(listedIDs, permID) {
		t.Fatalf("list dropped non-expired temporary or permanent memory: fresh=%v perm=%v", containsStr(listedIDs, freshID), containsStr(listedIDs, permID))
	}

	res, err := s.retrieve(ctx, retrieveRequest{Message: tok + " TTL note", ThreadID: "ttl-thread"}, func(string, string, []Memory, ...any) {})
	if err != nil {
		t.Fatalf("recall err: %v", err)
	}
	if strings.Contains(res.context, "markerTTLExpired") {
		t.Fatalf("recall included expired temporary note:\n%s", res.context)
	}
	if !strings.Contains(res.context, "markerTTLFresh") || !strings.Contains(res.context, "markerTTLPerm") {
		t.Fatalf("recall missing fresh temporary or permanent note:\n%s", res.context)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("TTL recall called local Embed %d times", embedCalls.Load())
	}

	// Write a fresh expired file after recall (which may itself trigger the hourly sweep)
	// so the direct sweep assertion is independent of hourly sweep timing.
	expSweepURI := cl.trackFile(paths.ExplicitDirURI() + "ttl-exp-direct-" + ovRandHex(4) + ".md")
	if _, err := c.WriteFile(ctx, expSweepURI, "Direct sweep expired temp note "+tok+" directMarker", "replace", []string{"durability=temporary", "expires_at=" + past}, true, nil); err != nil {
		t.Fatalf("write direct sweep expired file: %v", err)
	}
	deleted, err := s.sweepOVTemporaryMemories(ctx, now)
	if err != nil {
		t.Fatalf("sweepOVTemporaryMemories error = %v, want nil", err)
	}
	if deleted < 1 {
		t.Fatalf("sweepOVTemporaryMemories deleted count = %d, want at least 1", deleted)
	}
	if _, found, err := c.StatFile(ctx, expSweepURI); err != nil || found {
		t.Fatalf("expired file still exists on OV after direct sweep: found=%v err=%v", found, err)
	}
	if _, found, err := c.StatFile(ctx, expURI); err != nil || found {
		t.Fatalf("earlier expired file still exists on OV after sweep: found=%v err=%v", found, err)
	}
	for _, keep := range []string{freshURI, permURI} {
		if _, found, err := c.StatFile(ctx, keep); err != nil || !found {
			t.Fatalf("non-expired file deleted by sweep (%s): found=%v err=%v", keep, found, err)
		}
	}
}
