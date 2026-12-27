package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/wecom"
)

func TestU5Fix2WecomReadinessTimeoutRetriesAndRecovers(t *testing.T) {
	gw := newU5FakeGW(t)
	s, _, _ := u5NewTCPWecomServer(t, gw.URL, `{"wecom":`+u5WecomSection(false)+`}`, "")

	prevBudget, prevRetry := wecomReadinessBudget, wecomReadinessRetryInterval
	wecomReadinessBudget = 200 * time.Millisecond
	wecomReadinessRetryInterval = 200 * time.Millisecond
	t.Cleanup(func() {
		wecomReadinessBudget = prevBudget
		wecomReadinessRetryInterval = prevRetry
	})

	s.stopWecomApplyWorker()
	s.wecomApplyMu.Lock()
	s.wecomApplyOnce = sync.Once{}
	s.wecomApplyTask = nil
	s.wecomApplyMu.Unlock()

	renamed := false
	t.Cleanup(func() {
		if renamed {
			_, _ = s.DB().Exec(`ALTER TABLE app_settings_hold RENAME TO app_settings`)
		}
	})
	if _, err := s.DB().Exec(`ALTER TABLE app_settings RENAME TO app_settings_hold`); err != nil {
		t.Fatal(err)
	}
	renamed = true

	beforeTimeouts := wecomReadinessTimeouts.Load()
	s.requestWecomApply()
	if !u5Poll(5*time.Second, func() bool { return wecomReadinessTimeouts.Load() > beforeTimeouts }) {
		t.Fatalf("worker never recorded initial readiness timeout within 5s")
	}
	if s.wecomApplyTask == nil || s.wecomApplyTask.stopped() {
		t.Fatalf("worker stopped on readiness timeout instead of staying alive for retry")
	}

	enSettings := `{"wecom":` + u5WecomSection(true) + `}`
	if _, err := s.DB().Exec(`UPDATE app_settings_hold SET settings_data = ? WHERE id = 'default'`, enSettings); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`ALTER TABLE app_settings_hold RENAME TO app_settings`); err != nil {
		t.Fatal(err)
	}
	renamed = false

	if !u5Poll(8*time.Second, func() bool { return s.Wecom.Status().State == wecom.StateConnected }) {
		t.Errorf("bot did not auto-connect after settings became readable following readiness timeout without new PUT (state=%s)", s.Wecom.Status().State)
	}
	s.stopWecomApplyWorker()
}

func TestU5Fix2WecomWorkerConcurrentFirstInitAndStop(t *testing.T) {
	for iter := 0; iter < 5; iter++ {
		s := u5NewBareServer(t, t.TempDir(), t.TempDir())
		s.MCP = nil
		var applied atomic.Int32
		s.applyWecomSettings = func(ctx context.Context) error {
			applied.Add(1)
			return nil
		}
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				s.requestWecomApply()
			}()
			go func() {
				defer wg.Done()
				s.stopWecomApplyWorker()
			}()
		}
		wg.Wait()
		s.stopWecomApplyWorker()
		s.wecomApplyMu.Lock()
		task := s.wecomApplyTask
		s.wecomApplyMu.Unlock()
		if task != nil && !task.stopped() {
			t.Fatalf("worker task not stopped after stop returned")
		}
		if task != nil {
			joined := make(chan struct{})
			go func() { task.wg.Wait(); close(joined) }()
			select {
			case <-joined:
			case <-time.After(2 * time.Second):
				t.Fatalf("worker goroutine leaked after concurrent init/stop")
			}
		}
		after := s.wecomApplyCount.Load()
		time.Sleep(30 * time.Millisecond)
		if s.wecomApplyCount.Load() != after {
			t.Errorf("apply count advanced after stop completed")
		}
	}
}
