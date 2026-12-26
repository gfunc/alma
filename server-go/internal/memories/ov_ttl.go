package memories

import (
	"context"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/openviking"
)

const (
	ovTTLDefaultTimeout  = 5 * time.Second
	ovTTLTagTemporary    = "durability=temporary"
	ovFetchListPageLimit = 1000
	ovFetchListHardCap   = 100000
)

var (
	ovSweepFirstDelay = time.Hour
	ovSweepInterval   = 24 * time.Hour
)

func isExpiredTemporaryEntry(tags []string, now time.Time) bool {
	durability := ""
	expiresAt := ""
	hasExpires := false
	for _, t := range tags {
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			continue
		}
		switch k {
		case "durability":
			durability = v
		case "expires_at":
			expiresAt = v
			hasExpires = true
		}
	}
	if durability != "temporary" || !hasExpires {
		return false
	}
	sec, err := strconv.ParseInt(expiresAt, 10, 64)
	if err != nil {
		return false
	}
	return sec <= now.Unix()
}

func ovTagValue(tags []string, key string) string {
	val := ""
	for _, t := range tags {
		if k, v, ok := strings.Cut(t, "="); ok && k == key {
			val = v
		}
	}
	return val
}

func ovUnexpiredEntries(entries []openviking.SearchEntry, now time.Time) []openviking.SearchEntry {
	out := make([]openviking.SearchEntry, 0, len(entries))
	for _, e := range entries {
		if !strings.HasSuffix(e.URI, ".md") || isExpiredTemporaryEntry(e.Tags, now) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func ovFetchMemoriesList(ctx context.Context, client *openviking.Client, memoriesRoot, query string) ([]openviking.SearchEntry, error) {
	return ovFetchListFiltered(ctx, client, memoriesRoot, query, nil)
}

func ovFetchTemporaryList(ctx context.Context, client *openviking.Client, memoriesRoot string) ([]openviking.SearchEntry, error) {
	return ovFetchListFiltered(ctx, client, memoriesRoot, "*", []string{ovTTLTagTemporary})
}

func ovFetchListFiltered(ctx context.Context, client *openviking.Client, memoriesRoot, query string, tags []string) ([]openviking.SearchEntry, error) {
	limit := ovFetchListPageLimit
	var out []openviking.SearchEntry
	for {
		res, err := client.Search(ctx, openviking.SearchContextRequest{
			Mode:        "list",
			ContextType: "memory",
			Query:       query,
			TargetURIs:  []string{memoriesRoot},
			Tags:        tags,
			Level:       []int{2},
			Limit:       limit,
		})
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, len(out))
		for _, e := range out {
			seen[e.URI] = true
		}
		for _, e := range res.Entries {
			if strings.HasPrefix(e.URI, memoriesRoot+"/") && strings.HasSuffix(e.URI, ".md") && !seen[e.URI] {
				seen[e.URI] = true
				out = append(out, e)
			}
		}
		if len(res.Entries) < limit || limit >= ovFetchListHardCap {
			return out, nil
		}
		limit *= 2
		if limit > ovFetchListHardCap {
			limit = ovFetchListHardCap
		}
	}
}

func (s *Service) sweepOVTemporaryMemories(ctx context.Context, now time.Time) (int, error) {
	s.ovSweepMu.Lock()
	if s.ovSweepInFlight {
		s.ovSweepMu.Unlock()
		return 0, nil
	}
	s.ovSweepInFlight = true
	s.ovSweepMu.Unlock()
	defer func() {
		s.ovSweepMu.Lock()
		s.ovSweepInFlight = false
		s.ovSweepMu.Unlock()
	}()

	db := s.ovRawDB()
	if !ovMemorySource(db) {
		return 0, nil
	}
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		return 0, err
	}
	entries, err := ovFetchTemporaryList(ctx, b.client, b.paths.MemoriesRootURI())
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, e := range entries {
		if ctx.Err() != nil {
			return deleted, ctx.Err()
		}
		if !isExpiredTemporaryEntry(e.Tags, now) {
			continue
		}
		unlockURI := s.lockOVURI(b.scopeKey + "\n" + e.URI)
		stillExpired, checkErr := ovURIStillTemporaryExpired(ctx, b.client, e.URI, now)
		if checkErr == nil && stillExpired {
			if derr := b.client.DeleteFile(ctx, e.URI, false); derr != nil {
				checkErr = derr
			} else {
				deleted++
			}
		}
		unlockURI()
		if checkErr != nil {
			return deleted, checkErr
		}
	}
	return deleted, nil
}

func ovURIStillTemporaryExpired(ctx context.Context, client *openviking.Client, uri string, now time.Time) (bool, error) {
	res, err := client.Search(ctx, openviking.SearchContextRequest{
		Mode:        "list",
		ContextType: "memory",
		Query:       "*",
		TargetURIs:  []string{uri},
		Tags:        []string{ovTTLTagTemporary},
		Level:       []int{2},
		Limit:       5,
	})
	if err != nil {
		return false, err
	}
	for _, e := range res.Entries {
		if e.URI == uri {
			return isExpiredTemporaryEntry(e.Tags, now), nil
		}
	}
	return false, nil
}

func (s *Service) ensureOVSweepScheduler() {
	s.ovSweepMu.Lock()
	if s.ovSweepScheduled {
		s.ovSweepMu.Unlock()
		return
	}
	s.ovSweepScheduled = true
	delay := ovSweepFirstDelay
	s.ovSweepMu.Unlock()
	time.AfterFunc(delay, s.ovSweepBackgroundTick)
}

func (s *Service) ovSweepBackgroundTick() {
	if !s.ovActive() {
		s.ovSweepMu.Lock()
		s.ovSweepScheduled = false
		s.ovSweepMu.Unlock()
		return
	}
	s.runOVSweepOnce()
	active := s.ovActive()
	s.ovSweepMu.Lock()
	if !active {
		s.ovSweepScheduled = false
		s.ovSweepMu.Unlock()
		return
	}
	time.AfterFunc(ovSweepInterval, s.ovSweepBackgroundTick)
	s.ovSweepMu.Unlock()
}

func (s *Service) runOVSweepOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), ovTTLDefaultTimeout)
	defer cancel()
	if n, err := s.sweepOVTemporaryMemories(ctx, time.Now()); err != nil {
		log.Printf("[Memory] OpenViking TTL background sweep stopped early: %v", err)
	} else if n > 0 {
		log.Printf("[Memory] OpenViking TTL background sweep removed %d expired temporary memories", n)
	}
}
