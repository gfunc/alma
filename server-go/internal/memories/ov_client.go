package memories

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/internal/memscope"
	"github.com/yetone/alma/server-go/internal/openviking"
)

const ovMaxCachedClients = 256

type ovCacheKey struct {
	baseURL, apiKey, account, user string
}

type ovBackend struct {
	client   *openviking.Client
	paths    memscope.Paths
	scopeKey string
}

type ovRefLock struct {
	mu   sync.Mutex
	refs int
}

func ovMemorySource(db *sql.DB) bool {
	if db == nil {
		return false
	}
	src, _ := memSetting(db, "source", "").(string)
	return src == "openviking"
}

func (s *Service) ovRawDB() *sql.DB {
	if s.DB == nil {
		return nil
	}
	return s.DB()
}

func (s *Service) ovActive() bool {
	return ovMemorySource(s.ovRawDB())
}

// ovSessionFor is the backend and the OpenViking session a thread's messages
// belong to: the one after-turn appends to and commit archives. A bot's
// thread is its own session (ThreadBot's botID).
func (s *Service) ovSessionFor(ctx context.Context, db *sql.DB, threadID string) (*ovBackend, string, error) {
	b, err := s.ovBackendFor(ctx, db)
	if err != nil {
		return nil, "", err
	}
	botID := ""
	if s.ThreadBot != nil && threadID != "" {
		botID, _ = s.ThreadBot(ctx, threadID)
	}
	return b, b.paths.SessionID(botID, threadID), nil
}

func (s *Service) ovBackendFor(ctx context.Context, db *sql.DB) (*ovBackend, error) {
	if db == nil {
		return nil, errors.New("openviking memory: database is not available")
	}
	cfg := OpenVikingSettingsFromDB(db)
	if strings.TrimSpace(cfg.BaseURL) == "" || cfg.APIKey == "" {
		return nil, errors.New("openviking memory: memory.openviking baseUrl and apiKey must be configured")
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	key := ovCacheKey{baseURL: baseURL, apiKey: cfg.APIKey, account: cfg.Account, user: cfg.User}
	s.ovMu.Lock()
	if s.ovClients != nil {
		if b := s.ovClients[key]; b != nil {
			s.ovMu.Unlock()
			return b, nil
		}
	}
	s.ovMu.Unlock()

	c, err := openviking.New(openviking.Config{
		BaseURL: cfg.BaseURL,
		APIKey:  cfg.APIKey,
		Account: cfg.Account,
		User:    cfg.User,
	})
	if err != nil {
		return nil, err
	}
	id, err := c.Identity(ctx)
	if err != nil {
		return nil, fmt.Errorf("openviking identity: %w", err)
	}
	b := &ovBackend{
		client:   c,
		paths:    memscope.Paths{UserID: id.UserID},
		scopeKey: baseURL + "\n" + id.AccountID + "\n" + id.UserID,
	}

	s.ovMu.Lock()
	if existing := s.ovClients[key]; existing != nil {
		s.ovMu.Unlock()
		return existing, nil
	}
	s.ovClients = ovPutClientCache(s.ovClients, key, b)
	s.ovMu.Unlock()

	s.ensureOVSweepScheduler()
	return b, nil
}

func ovPutClientCache(m map[ovCacheKey]*ovBackend, key ovCacheKey, b *ovBackend) map[ovCacheKey]*ovBackend {
	if m == nil {
		m = make(map[ovCacheKey]*ovBackend)
	}
	if m[key] != nil {
		return m
	}
	if len(m) >= ovMaxCachedClients {
		for k := range m {
			delete(m, k)
			break
		}
	}
	m[key] = b
	return m
}

func lockInRefMap(mu *sync.Mutex, m *map[string]*ovRefLock, key string) func() {
	mu.Lock()
	if *m == nil {
		*m = make(map[string]*ovRefLock)
	}
	l := (*m)[key]
	if l == nil {
		l = &ovRefLock{}
		(*m)[key] = l
	}
	l.refs++
	mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(*m, key)
		}
		mu.Unlock()
	}
}

func (s *Service) lockOVSession(sessionLockKey string) func() {
	return lockInRefMap(&s.ovSessMu, &s.ovSessLocks, sessionLockKey)
}

func (s *Service) lockOVURI(uriLockKey string) func() {
	return lockInRefMap(&s.ovURIMu, &s.ovURILocks, uriLockKey)
}

func ovRandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
