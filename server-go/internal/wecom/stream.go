package wecom

// stream.go is the streaming reply to a message: a placeholder bubble at
// once, then the bubble's content refreshed at most once every
// streamEvery with the latest text, then one last frame that finishes it.
// Once the stream is older than streamMaxAge, or the gateway refuses it
// with 846608 (expired) or 846605 (no valid reply context), the final text
// goes out once as a message of the bot's own instead.

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// The gateway's answers that end a stream (the WeCom plugin's
// message-sender.ts).
const (
	errStreamExpired  = 846608
	errNoReplyContext = 846605
)

// streamBubbleMax is the most a stream frame's content may carry (the
// SDK's StreamReplyBody: 20 480 bytes of UTF-8).
const streamBubbleMax = 20480

// bubbleOverflowNote ends a bubble whose answer is longer than the bubble.
const bubbleOverflowNote = "\n\n（内容较长，其余部分随后另发消息 / the rest follows in the next message）"

// emptyReplyNote ends a bubble the turn left without text (the gateway
// ignores invisible content, and the thinking animation would stay).
const emptyReplyNote = "（没有回复内容 / empty reply）"

// errSessionGone is the pump's word that it left with its connection.
var errSessionGone = errorString("WeCom: the stream's connection is gone")

// stream is one turn's reply bubble. One goroutine (the pump) sends every
// frame, so a refresh never follows the frame that finishes the bubble.
type stream struct {
	l      *link
	c      *session
	reqID  string // the message's req_id, on every frame
	chatID string // where the fallback goes
	id     string // the bubble's id
	began  time.Time

	mu        sync.Mutex
	text      string // the latest text
	dirty     bool   // text changed since the last frame
	lastSend  time.Time
	finishing bool
	expired   bool // over (too old, or refused): the final text goes as its own message
	fallback  bool // ... and it has
	pumping   bool
	wake      chan struct{}
	result    chan error
}

// newStream makes the bubble's sender.
func (l *link) newStream(c *session, reqID, chatID string) *stream {
	return &stream{l: l, c: c, reqID: reqID, chatID: chatID, id: newReqID("stream"),
		began: l.s.cfg.Now(), dirty: true, text: l.s.placeholder,
		wake: make(chan struct{}, 1), result: make(chan error, 1)}
}

// start sends the placeholder, then keeps the bubble up to date. The
// placeholder goes at once: the first refresh is the one that waits.
func (st *stream) start() {
	st.mu.Lock()
	st.pumping = true
	st.mu.Unlock()
	go st.pump()
}

// update notes the turn's latest text; the pump sends it in time.
func (st *stream) update(text string) {
	st.mu.Lock()
	st.text, st.dirty = text, true
	st.mu.Unlock()
	st.nudge()
}

// finish ends the bubble with the turn's final text, or sends that text
// as its own message when the stream can no longer be updated.
func (st *stream) finish(text string) error {
	st.mu.Lock()
	st.text, st.finishing = text, true
	pumping := st.pumping
	st.mu.Unlock()
	st.nudge()
	if pumping {
		// The pump ends the bubble, or has left with its connection: then
		// (and only then) this is what still can be done.
		if err := <-st.result; !errors.Is(err, errSessionGone) {
			return err
		}
	}
	return st.finishSend(text)
}

// detach marks the stream over: its connection is gone, so whatever is
// still to send goes out as the bot's own message over the next one.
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

// pump is the one sender: a refresh when text changed and the interval
// passed, the final frame when finishing; it stops with the connection.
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
			st.result <- st.finishSend(text)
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
			st.result <- errSessionGone
			return
		}
	}
}

// refresh sends the bubble's latest text; true once the gateway takes no
// more of them.
func (st *stream) refresh(text string) bool {
	err := st.sendFrame(cutBytes(text, streamBubbleMax), false)
	if isStreamOver(err) {
		st.over(err)
		return true
	}
	if err != nil && !st.c.closed() {
		st.l.s.logf("stream refresh: %v", err)
	}
	return false
}

// finishSend is the final frame, or the fallback once the stream is over.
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
		// The bubble holds the first message; the whole answer is too
		// long for one bubble, so the rest follows as its own messages.
		parts := splitText(text)
		bubble, rest = parts[0]+bubbleOverflowNote, parts[1:]
	}
	err := st.sendFrame(bubble, true)
	switch {
	case isStreamOver(err), err != nil && st.c.closed():
		// Refused for good, or the connection went under it: the text
		// goes as the bot's own instead.
		st.over(err)
		return st.fallbackSend(text)
	case err != nil:
		return err
	}
	for i, part := range rest {
		if err := st.fallbackSendOnce(part); err != nil {
			return fmt.Errorf("message %d of %d: %w", i+2, len(rest)+1, err)
		}
	}
	return nil
}

func (st *stream) over(err error) {
	st.mu.Lock()
	st.expired = true
	st.mu.Unlock()
	st.l.s.logf("the stream is over (%v): its final text goes as a message", err)
}

// fallbackSend is the final text as messages of the bot's own, once.
func (st *stream) fallbackSend(text string) error {
	st.mu.Lock()
	once := !st.fallback
	st.fallback = true
	st.mu.Unlock()
	if !once {
		return nil
	}
	if text == "" {
		text = emptyReplyNote
	}
	parts := splitText(text)
	for i, part := range parts {
		if err := st.fallbackSendOnce(part); err != nil {
			return fmt.Errorf("message %d of %d: %w", i+1, len(parts), err)
		}
	}
	return nil
}

// fallbackSendOnce goes out over whatever connection there is now.
func (st *stream) fallbackSendOnce(text string) error {
	c := st.l.s.current()
	if c == nil {
		return fmt.Errorf("%w (state %s)", errNotConnected, st.l.s.Status().State)
	}
	_, err := st.l.proactive(st.l.ctx, c, st.chatID, markdownBody(text))
	return err
}

func (st *stream) sendFrame(content string, finish bool) error {
	_, err := st.l.reply(st.l.ctx, st.c, st.chatID, st.reqID, map[string]any{
		"msgtype": "stream",
		"stream":  map[string]any{"id": st.id, "finish": finish, "content": content},
	})
	return err
}

// closed says whether the session is over.
func (c *session) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// isStreamOver says whether an answer ends the stream.
func isStreamOver(err error) bool {
	var ack *AckError
	return errors.As(err, &ack) && (ack.Code == errStreamExpired || ack.Code == errNoReplyContext)
}
