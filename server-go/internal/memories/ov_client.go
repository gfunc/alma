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

type ovCacheKey struct {
	baseURL, apiKey, account, user string
}

type ovBackend struct {
	client *openviking.Client
	paths  memscope.Paths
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

func (s *Service) ovBackendFor(ctx context.Context, db *sql.DB) (*ovBackend, error) {
	if db == nil {
		return nil, errors.New("openviking memory: database is not available")
	}
	cfg := OpenVikingSettingsFromDB(db)
	if strings.TrimSpace(cfg.BaseURL) == "" || cfg.APIKey == "" {
		return nil, errors.New("openviking memory: memory.openviking baseUrl and apiKey must be configured")
	}
	key := ovCacheKey{baseURL: cfg.BaseURL, apiKey: cfg.APIKey, account: cfg.Account, user: cfg.User}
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
	b := &ovBackend{client: c, paths: memscope.Paths{UserID: id.UserID}}

	s.ovMu.Lock()
	defer s.ovMu.Unlock()
	if s.ovClients == nil {
		s.ovClients = make(map[ovCacheKey]*ovBackend)
	}
	if existing := s.ovClients[key]; existing != nil {
		return existing, nil
	}
	s.ovClients[key] = b
	return b, nil
}

func (s *Service) lockOVSession(sessionID string) func() {
	s.ovSessMu.Lock()
	if s.ovSessLocks == nil {
		s.ovSessLocks = make(map[string]*sync.Mutex)
	}
	mu := s.ovSessLocks[sessionID]
	if mu == nil {
		mu = new(sync.Mutex)
		s.ovSessLocks[sessionID] = mu
	}
	s.ovSessMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func ovRandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
