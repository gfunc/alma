package wecom

import (
	"errors"
	"sync"
	"time"
)

const (
	errStreamExpired  = 846608
	errNoReplyContext = 846605
)

const streamBubbleMax = 20480

const bubbleOverflowNote = "\n\n（内容较长，其余部分随后另发消息 / the rest follows in the next message）"

// emptyReplyNote ends a bubble the turn left without text (the gateway
// ignores invisible content, and the thinking animation would stay).
const emptyReplyNote = "（没有回复内容 / empty reply）"

var errSessionGone = errorString("WeCom: the stream's connection is gone")

type stream struct {
	l      *link
	c      *session
	reqID  string
	chatID string
	id     string
	began  time.Time

	mu        sync.Mutex
	text      string
	dirty     bool
	lastSend  time.Time
	finishing bool
	expired   bool
	fallback  bool
	pumping   bool
	wake      chan struct{}
	doneCh    chan struct{}
	finalErr  error
	doneOne   sync.Once
	fbMu      sync.Mutex
}

func (l *link) newStream(c *session, reqID, chatID string) *stream {
	return &stream{l: l, c: c, reqID: reqID, chatID: chatID, id: newReqID("stream"),
		began: l.s.cfg.Now(), dirty: true, text: l.s.placeholder,
		wake: make(chan struct{}, 1), doneCh: make(chan struct{})}
}

func (st *stream) signalDone(err error) {
	st.doneOne.Do(func() {
		st.mu.Lock()
		st.finalErr = err
		st.mu.Unlock()
		close(st.doneCh)
	})
}

func (st *stream) start() {
	st.mu.Lock()
	st.pumping = true
	st.mu.Unlock()
	go st.pump()
}

func (st *stream) update(text string) {
	st.mu.Lock()
	st.text, st.dirty = text, true
	st.mu.Unlock()
	st.nudge()
}

func (st *stream) finish(text string) error {
	st.mu.Lock()
	st.text, st.finishing = text, true
	pumping := st.pumping
	st.mu.Unlock()
	st.nudge()
	if pumping {
		select {
		case <-st.doneCh:
		case <-st.l.ctx.Done():
			return st.fallbackSend(text)
		}
		st.mu.Lock()
		err := st.finalErr
		st.mu.Unlock()
		if !errors.Is(err, errSessionGone) {
			return err
		}
	}
	return st.finishSend(text)
}

func (st *stream) detach() {
	st.mu.Lock()
	st.expired = true
	st.mu.Unlock()
}

func (st *stream) nudge() {
	select {
	case st.wake <- struct{}{}:
	default:
	}
}

func (st *stream) pump() {
	s := st.l.s
	for {
		st.mu.Lock()
		now := s.cfg.Now()
		if now.Sub(st.began) > s.streamMaxAge && !st.expired {
			st.expired = true
			s.logf("the stream is %v old: its final text will go as a message", s.streamMaxAge)
		}
		if st.finishing {
			text := st.text
			st.pumping = false
			st.mu.Unlock()
			st.signalDone(st.finishSend(text))
			return
		}
		text, due := "", false
		if st.dirty && !st.expired && now.Sub(st.lastSend) >= s.streamEvery {
			st.dirty, st.lastSend, text, due = false, now, st.text, true
		}
		var timer <-chan time.Time
		if st.dirty && !st.expired {
			timer = s.clock.After(max(s.streamEvery-now.Sub(st.lastSend), 0))
		}
		st.mu.Unlock()

		if due && st.refresh(text) {
			continue
		}
		select {
		case <-st.wake:
		case <-timer:
		case <-st.c.done:
			st.mu.Lock()
			st.pumping = false
			st.mu.Unlock()
			st.signalDone(errSessionGone)
			return
		case <-st.l.ctx.Done():
			st.mu.Lock()
			st.pumping = false
			st.mu.Unlock()
			st.signalDone(errSessionGone)
			return
		}
	}
}

func (st *stream) refresh(text string) bool {
	err := st.sendFrame(cutBytes(text, streamBubbleMax), false)
	if streamUnrecoverable(err) {
		st.over(err)
		return true
	}
	if err != nil && !st.c.closed() {
		st.l.s.logf("stream refresh: %v", err)
	}
	return false
}

func (st *stream) finishSend(text string) error {
	st.mu.Lock()
	expired := st.expired || st.c.closed()
	st.mu.Unlock()
	if expired {
		return st.fallbackSend(text)
	}
	bubble := text
	if bubble == "" {
		bubble = emptyReplyNote
	}
	var rest []string
	if len(bubble) > streamBubbleMax {
		parts := splitText(text)
		if len(parts) == 0 {
			bubble = emptyReplyNote
		} else {
			bubble, rest = parts[0]+bubbleOverflowNote, parts[1:]
		}
	}
	err := st.sendFrame(bubble, true)
	switch {
	case streamUnrecoverable(err), err != nil && st.c.closed():
		st.over(err)
		return st.fallbackSend(text)
	case err != nil:
		return err
	}
	if len(rest) > 0 {
		return st.l.deliverMarkdownDurable(st.chatID, rest)
	}
	return nil
}

func (st *stream) over(err error) {
	st.mu.Lock()
	st.expired = true
	st.mu.Unlock()
	st.l.s.logf("the stream is over (%v): its final text goes as a message", err)
}

// fallbackSend delivers the final text as proactive markdown parts; every
// part leaves st.fallback only once acknowledged or handed to l's bounded
// pending queue (never marked delivered before a successful send).
func (st *stream) fallbackSend(text string) error {
	st.fbMu.Lock()
	defer st.fbMu.Unlock()
	st.mu.Lock()
	already := st.fallback
	st.mu.Unlock()
	if already {
		return nil
	}
	if text == "" {
		text = emptyReplyNote
	}
	parts := splitText(text)
	err := st.l.deliverMarkdownDurable(st.chatID, parts)
	if err == nil {
		st.mu.Lock()
		st.fallback = true
		st.mu.Unlock()
	}
	return err
}

func (st *stream) sendFrame(content string, finish bool) error {
	_, err := st.l.reply(st.l.ctx, st.c, st.chatID, st.reqID, map[string]any{
		"msgtype": "stream",
		"stream":  map[string]any{"id": st.id, "finish": finish, "content": content},
	})
	return err
}

func (c *session) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func streamUnrecoverable(err error) bool {
	if err == nil {
		return false
	}
	return isStreamOver(err) || errors.Is(err, errAckTimeout) || errors.Is(err, errReqIDTainted)
}

func isStreamOver(err error) bool {
	var ack *AckError
	return errors.As(err, &ack) && (ack.Code == errStreamExpired || ack.Code == errNoReplyContext)
}
