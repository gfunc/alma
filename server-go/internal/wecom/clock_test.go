package wecom

import (
	"sync"
	"testing"
	"time"
)

// fakeClock is the service's clock under test time: Now is cfg.Now too,
// and After arms a timer that Advance fires.

type fakeTimer struct {
	at time.Time
	ch chan time.Time
}

type FakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

func NewFakeClock() *FakeClock {
	return &FakeClock{now: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}
}

func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.timers = append(c.timers, &fakeTimer{at: c.now.Add(d), ch: ch})
	return ch
}

// Advance moves the clock and fires the timers that fell due.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	now := c.now.Add(d)
	var due, rest []*fakeTimer
	for _, t := range c.timers {
		if t.at.After(now) {
			rest = append(rest, t)
		} else {
			due = append(due, t)
		}
	}
	c.now, c.timers = now, rest
	c.mu.Unlock()
	for _, t := range due {
		t.ch <- now
	}
}

// armed reports whether a timer of at most max is waiting, so a test can
// advance only once the goroutine it is watching has armed it.
func (c *FakeClock) armed(max time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.timers {
		if d := t.at.Sub(c.now); d > 0 && d <= max {
			return true
		}
	}
	return false
}

// waitArmedFor waits until a timer of exactly d is armed (the wait a
// goroutine is known to take, where others are armed for other times).
func (c *FakeClock) waitArmedFor(t *testing.T, d time.Duration) {
	t.Helper()
	waitFor(t, func() bool { return c.armedFor(d) }, "a timer of "+d.String())
}

func (c *FakeClock) armedFor(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tm := range c.timers {
		if tm.at.Sub(c.now) == d {
			return true
		}
	}
	return false
}

func (c *FakeClock) waitArmed(t *testing.T, max time.Duration) {
	t.Helper()
	waitFor(t, func() bool { return c.armed(max) }, "a timer of at most "+max.String())
}
