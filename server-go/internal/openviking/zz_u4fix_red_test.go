package openviking_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/openviking"
)

func u4fixIfAbsentClient(t *testing.T) (*openviking.Client, string, string, string) {
	t.Helper()
	rawURL := os.Getenv("ALMA_TEST_OV_URL")
	key := os.Getenv("ALMA_TEST_OV_API_KEY")
	if rawURL == "" || key == "" {
		t.Skip("ALMA_TEST_OV_URL and ALMA_TEST_OV_API_KEY required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Port() == "" || u.Port() == "1933" {
		t.Fatalf("unsafe OV test URL %q", rawURL)
	}
	c, err := openviking.New(openviking.Config{BaseURL: strings.TrimRight(rawURL, "/"), APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, err := c.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return c, strings.TrimRight(rawURL, "/"), key, id.UserID
}

func u4fixReadAttrsTags(t *testing.T, baseURL, key, uri string) []string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/fs/attrs?uri="+url.QueryEscape(uri), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", key)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("fs/attrs status=%d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Result struct {
			Attrs struct {
				Tags []string `json:"tags"`
			} `json:"attrs"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Result.Attrs.Tags
}

func u4fixHasTag(tags []string, want string) bool {
	for _, s := range tags {
		if s == want {
			return true
		}
	}
	return false
}

func TestU4FixWriteIfAbsentRealOV(t *testing.T) {
	c, rawURL, key, uid := u4fixIfAbsentClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	botID := fmt.Sprintf("u4ifabs%d", time.Now().UnixNano()%100000000)
	rootURI := fmt.Sprintf("viking://user/%s/resources/alma/bots/%s", uid, botID)
	t.Cleanup(func() {
		cctx, cc := context.WithTimeout(context.Background(), 30*time.Second)
		defer cc()
		_ = c.DeleteFile(cctx, rootURI, true)
	})

	t.Run("existing never overwritten and tags stored", func(t *testing.T) {
		uri := rootURI + "/MEMORY.md"
		created, fc, err := c.WriteIfAbsent(ctx, rootURI, uri, "FIRST_WIN_BYTES", []string{"source=alma", "bot=" + botID}, true)
		if err != nil || !created || fc.Content != "FIRST_WIN_BYTES" {
			t.Fatalf("first WriteIfAbsent must create file: created=%v err=%v content=%q", created, err, fc.Content)
		}
		tags := u4fixReadAttrsTags(t, rawURL, key, uri)
		if !u4fixHasTag(tags, "source=alma") || !u4fixHasTag(tags, "bot="+botID) {
			t.Fatalf("WriteIfAbsent tags not stored in OV: got %v", tags)
		}

		created2, fc2, err2 := c.WriteIfAbsent(ctx, rootURI, uri, "SECOND_LOSER_BYTES", []string{"source=alma"}, true)
		if err2 != nil {
			t.Fatalf("second WriteIfAbsent on existing URI must not error on 409 conflict, got err=%v", err2)
		}
		if created2 {
			t.Fatalf("second WriteIfAbsent reported created=true on existing URI")
		}
		if fc2.Content != "FIRST_WIN_BYTES" {
			t.Fatalf("second WriteIfAbsent returned content %q, want existing FIRST_WIN_BYTES", fc2.Content)
		}
		got, found, rerr := c.ReadFile(ctx, uri)
		if rerr != nil || !found || got.Content != "FIRST_WIN_BYTES" {
			t.Fatalf("existing OV content overwritten: found=%v err=%v content=%q", found, rerr, got.Content)
		}
	})

	t.Run("concurrent N=8 create same URI exactly one winner", func(t *testing.T) {
		root2 := rootURI + "-race"
		t.Cleanup(func() {
			cctx, cc := context.WithTimeout(context.Background(), 30*time.Second)
			defer cc()
			_ = c.DeleteFile(cctx, root2, true)
		})
		uri := root2 + "/people/race.md"
		const n = 8
		type res struct {
			idx     int
			created bool
			fc      openviking.FileContent
			err     error
		}
		ch := make(chan res, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				created, fc, err := c.WriteIfAbsent(ctx, root2, uri, fmt.Sprintf("CONTESTANT_%d", i), nil, true)
				ch <- res{idx: i, created: created, fc: fc, err: err}
			}(i)
		}
		close(start)
		go func() { wg.Wait(); close(ch) }()

		results := make([]res, 0, n)
		timeout := time.After(60 * time.Second)
		for len(results) < n {
			select {
			case r, ok := <-ch:
				if !ok {
					t.Fatalf("result channel closed early after %d results", len(results))
				}
				results = append(results, r)
			case <-timeout:
				t.Fatalf("timed out waiting for concurrent WriteIfAbsent results: got %d of %d", len(results), n)
			}
		}
		winners := 0
		winnerContent := ""
		errCount := 0
		for _, r := range results {
			if r.err != nil {
				errCount++
				t.Errorf("goroutine %d WriteIfAbsent error: %v", r.idx, r.err)
			}
			if r.created {
				winners++
				winnerContent = fmt.Sprintf("CONTESTANT_%d", r.idx)
			}
		}
		if errCount != 0 || winners != 1 {
			t.Fatalf("concurrent WriteIfAbsent expected 0 errors and exactly 1 winner, got winners=%d errCount=%d", winners, errCount)
		}
		finalFC, found, rerr := c.ReadFile(ctx, uri)
		if rerr != nil || !found || finalFC.Content != winnerContent {
			t.Fatalf("final OV content != winner content: found=%v err=%v got=%q want=%q", found, rerr, finalFC.Content, winnerContent)
		}
		for _, r := range results {
			if !r.created && r.err == nil && r.fc.Content != winnerContent {
				t.Errorf("loser goroutine %d returned content %q, want winner %q", r.idx, r.fc.Content, winnerContent)
			}
		}
	})
}
