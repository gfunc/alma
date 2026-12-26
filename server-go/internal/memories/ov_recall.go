package memories

import (
	"context"
	"database/sql"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

func filterOpenVikingRecallEntries(entries []openviking.SearchEntry) []openviking.SearchEntry {
	out := make([]openviking.SearchEntry, 0, len(entries))
	for _, e := range entries {
		if e.Origin == "other_peer" {
			continue
		}
		out = append(out, e)
	}
	return out
}

func ovIsMemoryFileEntry(e openviking.SearchEntry) bool {
	if e.Detail == "overview" {
		return false
	}
	if !strings.HasSuffix(e.URI, ".md") {
		return false
	}
	return !strings.HasSuffix(e.URI, ".overview.md") && !strings.HasSuffix(e.URI, ".abstract.md")
}

func formatOpenVikingRecallBlock(lines []string) string {
	return "## Relevant Memories\nThe following are relevant memories from your long-term memory:\n\n" +
		strings.Join(lines, "\n") +
		"\n\nThese are a small relevant slice of memory, not everything stored. For more run `alma memory search \"<query>\"`; to remember something run `alma memory add \"<fact>\"`."
}

func ovEntryBotID(tags []string) string {
	b := ovTagValue(tags, "bot")
	if b == "alma" {
		return ""
	}
	return b
}

func ovEntryMatchesBot(tags []string, botID string, botScoped bool) bool {
	if !botScoped {
		return true
	}
	return ovEntryBotID(tags) == botID
}

func (s *Service) retrieveOpenViking(ctx context.Context, db *sql.DB, req retrieveRequest, progress func(stage, message string, used []Memory, note ...any)) (retrieval, error) {
	none := retrieval{used: []Memory{}}
	ovCfg := OpenVikingSettingsFromDB(db)
	timeoutMs := ovCfg.RecallTimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 3000
	}
	tctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	b, err := s.ovBackendFor(tctx, db)
	if err != nil {
		log.Printf("[Memory] OpenViking recall unavailable: %v", err)
		progress("ready", "Memory retrieval failed", []Memory{})
		return none, nil
	}

	limit, ok := numericInt(memSetting(db, "maxRetrievedMemories", 5.0))
	if !ok || limit <= 0 {
		limit = 5
	}
	botID := ""
	botScoped := s.ThreadBot != nil
	if botScoped && req.ThreadID != "" {
		botID, _ = s.ThreadBot(tctx, req.ThreadID)
	}
	if botID == "alma" {
		botID = ""
	}
	progress("retrieving", "Retrieving memories...", nil)
	res, err := b.client.Search(tctx, openviking.SearchContextRequest{
		Mode:           "context",
		ContextType:    "memory",
		Query:          req.Message,
		QueryExpansion: "off",
		Limit:          limit,
		MaxTokens:      ovCfg.RecallTokenBudget,
		SessionID:      b.paths.SessionID(botID, req.ThreadID),
		ExcludeURIs:    []string{b.paths.PeersRootURI()},
	})
	if err != nil {
		log.Printf("[Memory] OpenViking recall failed: %v", err)
		progress("ready", "Memory retrieval failed", []Memory{})
		return none, nil
	}

	entries := filterOpenVikingRecallEntries(res.Entries)
	keptFiles := make([]openviking.SearchEntry, 0, len(entries))
	needTagsURIs := make([]string, 0, len(entries))
	for _, e := range entries {
		if !ovIsMemoryFileEntry(e) || strings.TrimSpace(e.Text) == "" {
			continue
		}
		keptFiles = append(keptFiles, e)
		if len(e.Tags) == 0 {
			needTagsURIs = append(needTagsURIs, e.URI)
		}
	}
	tagMap := make(map[string][]string, len(keptFiles))
	tagErr := error(nil)
	if len(needTagsURIs) > 0 {
		tagMap, tagErr = ovFetchTagsForURIs(tctx, b.client, needTagsURIs)
		if tagErr != nil {
			log.Printf("[Memory] OpenViking recall tag lookup failed: %v", tagErr)
		}
	}
	now := time.Now()
	used := make([]Memory, 0, len(keptFiles))
	lines := make([]string, 0, len(keptFiles))
	for _, e := range keptFiles {
		if len(used) >= limit {
			break
		}
		tags := e.Tags
		if len(tags) == 0 {
			if tagErr != nil {
				continue
			}
			gotTags, ok := tagMap[e.URI]
			if !ok {
				continue
			}
			tags = gotTags
		}
		if isExpiredTemporaryEntry(tags, now) || !ovEntryMatchesBot(tags, botID, botScoped) {
			continue
		}
		txt := strings.TrimSpace(e.Text)
		lines = append(lines, strconv.Itoa(len(lines)+1)+". "+txt)
		used = append(used, Memory{ID: memscope.EncodeMemoryID(e.URI), Content: txt})
	}

	if len(used) == 0 {
		progress("ready", "No memories found", []Memory{})
		return none, nil
	}
	log.Printf("Retrieved %d relevant memories for context from OpenViking", len(used))
	progress("ready", "Memories retrieved", used)
	return retrieval{context: formatOpenVikingRecallBlock(lines), used: used}, nil
}

func ovFetchTagsForURIs(ctx context.Context, c *openviking.Client, uris []string) (map[string][]string, error) {
	out := make(map[string][]string, len(uris))
	if len(uris) == 0 {
		return out, nil
	}
	res, err := c.Search(ctx, openviking.SearchContextRequest{
		Mode:        "list",
		ContextType: "memory",
		Query:       "*",
		TargetURIs:  uris,
		Level:       []int{2},
		Limit:       len(uris) * 2,
	})
	if err != nil {
		return nil, err
	}
	for _, e := range res.Entries {
		out[e.URI] = e.Tags
	}
	return out, nil
}
