package memories

import (
	"context"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/openviking"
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
		if isExpiredTemporaryEntry(e.Tags, now) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func ovFetchMemoriesList(ctx context.Context, client *openviking.Client, memoriesRoot, query string) ([]openviking.SearchEntry, error) {
	const hardCap = 100000
	limit := 1000
	var out []openviking.SearchEntry
	for {
		res, err := client.Search(ctx, openviking.SearchContextRequest{
			Mode:        "list",
			ContextType: "memory",
			Query:       query,
			TargetURIs:  []string{memoriesRoot},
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
			if strings.HasPrefix(e.URI, memoriesRoot+"/") && !seen[e.URI] {
				seen[e.URI] = true
				out = append(out, e)
			}
		}
		if len(res.Entries) < limit || limit >= hardCap {
			return out, nil
		}
		limit *= 2
		if limit > hardCap {
			limit = hardCap
		}
	}
}

func (s *Service) sweepOVTemporaryMemories(ctx context.Context, now time.Time) (int, error) {
	db := s.ovRawDB()
	if !ovMemorySource(db) {
		return 0, nil
	}
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		return 0, err
	}
	entries, err := ovFetchMemoriesList(ctx, b.client, b.paths.MemoriesRootURI(), "*")
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, e := range entries {
		if !isExpiredTemporaryEntry(e.Tags, now) {
			continue
		}
		if err := b.client.DeleteFile(ctx, e.URI, false); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

func (s *Service) maybeSweepOVTemporary() {
	s.ovSweepMu.Lock()
	if time.Since(s.ovLastSweep) < time.Hour {
		s.ovSweepMu.Unlock()
		return
	}
	s.ovLastSweep = time.Now()
	s.ovSweepMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if n, err := s.sweepOVTemporaryMemories(ctx, time.Now()); err != nil {
		log.Printf("[Memory] OpenViking TTL sweep stopped early: %v", err)
	} else if n > 0 {
		log.Printf("[Memory] OpenViking TTL sweep removed %d expired temporary memories", n)
	}
}
