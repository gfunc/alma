// Package wecom is Alma's WeCom (企业微信) channel, all in Go: an AI Bot
// (智能机器人) reached over its WebSocket long connection, which the bot
// dials out, so it needs no public callback address. Each chat (a direct
// chat, or a group message that mentions the bot) is an Alma thread; the
// turn's answer streams back into the chat's bubble, and cron delivery and
// `alma send` push to a chat proactively.
package wecom

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/internal/chanbind"
	"github.com/yetone/alma/server-go/internal/jsonx"
)

const Platform = "wecom"

const DefaultBotWSURL = "wss://openws.work.weixin.qq.com"

type State string

// The connection's states: stopped → connecting → connected; a drop goes
// back to connecting; replaced lasts until a manual Reconnect, as does
// error until the settings change or a manual Reconnect.
const (
	StateStopped    State = "stopped"
	StateConnecting State = "connecting"
	StateConnected  State = "connected"
	StateReplaced   State = "replaced"
	StateError      State = "error"
)

type Config struct {
	DB       func() *sql.DB
	Settings func(context.Context) (*jsonx.Object, error)
	DataDir  string
	WSURL    func() string       // ws://127.0.0.1:<port>/ws/threads
	HTTP     func() *http.Client // media downloads (the proxy settings' client)
	Logf     func(string, ...any)
	Now      func() time.Time
	// BotWSURL is WeCom's gateway ("": DefaultBotWSURL); tests pass a local
	// fake one.
	BotWSURL string
	// Backoff is the first wait before dialling again (0: 1 s).
	Backoff time.Duration
	// Transcribe turns a downloaded voice file into text when the callback
	// has no transcript (optional; nil falls back to a user-facing notice).
	Transcribe func(ctx context.Context, audioPath string) (string, error)
	// BoundChannel is the chat's partner binding (chanbind): a bound chat
	// continues the bot's DM thread instead of a thread of its own.
	BoundChannel chanbind.Resolver
}

type Status struct {
	State       State      `json:"state"`
	LastError   string     `json:"lastError"`
	ConnectedAt *time.Time `json:"connectedAt"`
}

type Settings struct {
	Enabled      bool
	BotID        string
	BotSecret    string
	DefaultModel string
	// AllowlistOnly answers only AllowedUserIDs one-to-one and, in a
	// group, only an AllowedChatIDs group or an AllowedUserIDs sender; off,
	// anyone who can reach the bot.
	AllowlistOnly  bool
	AllowedUserIDs []string
	AllowedChatIDs []string
	// OwnerID is the userid with the owner's rights ("" for none).
	OwnerID string
	// MentionOnly handles a group's text messages only (WeCom delivers a
	// group message to the bot only when it mentions the bot).
	MentionOnly bool
	// NoMentionChatIDs are the groups that answer without an @-mention
	// while MentionOnly is on (the gateway must deliver their non-mention
	// frames for those to arrive).
	NoMentionChatIDs []string
}

// ReadSettings reads settings.wecom from the stored settings — or from
// the wecom section itself, when that is what it is given. The two guards
// (allowlistOnly, mentionOnly) are on unless the section says otherwise.
func ReadSettings(st *jsonx.Object) Settings {
	s := Settings{AllowlistOnly: true, MentionOnly: true}
	if st == nil {
		return s
	}
	d, isObj := jsonx.AsObject(st.Val("wecom"))
	switch {
	case isObj && d != nil:
	case st.Has("wecom"):
		return s
	default:
		d = st
	}
	s.Enabled = jsonx.Truthy(d.Val("enabled"))
	s.BotID = strings.TrimSpace(str(d.Val("botId")))
	s.BotSecret = strings.TrimSpace(str(d.Val("secret")))
	s.DefaultModel = strings.TrimSpace(str(d.Val("defaultModel")))
	if d.Has("allowlistOnly") {
		s.AllowlistOnly = jsonx.Truthy(d.Val("allowlistOnly"))
	}
	if d.Has("mentionOnly") {
		s.MentionOnly = jsonx.Truthy(d.Val("mentionOnly"))
	}
	s.AllowedUserIDs = idList(d.Val("allowedUserIds"))
	s.AllowedChatIDs = idList(d.Val("allowedChatIds"))
	s.NoMentionChatIDs = idList(d.Val("noMentionChatIds"))
	s.OwnerID = strings.TrimSpace(str(d.Val("ownerId")))
	return s
}

func idList(v any) []string {
	var out []string
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			if u := strings.TrimSpace(str(x)); u != "" {
				out = append(out, u)
			}
		}
	case string:
		out = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '，' || r == '\n' || r == ' ' })
	}
	return out
}

func (a Settings) sameConnection(b Settings) bool {
	return a.BotID == b.BotID && a.BotSecret == b.BotSecret
}

func (a Settings) fingerprint() string { return fmt.Sprintf("%#v", a) }

// Clock is what the service waits on: Now is cfg.Now, After is time.After.
// A test drives a fake one through SetClock.
type Clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

type realClock struct{ now func() time.Time }

func (c realClock) Now() time.Time { return c.now() }

func (c realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

type rateLimit struct {
	perMin  int
	perHour int
}

// Service is the server's WeCom slot. Nothing starts before ApplySettings.
type Service struct {
	cfg   Config
	clock Clock

	heartbeatEvery time.Duration
	ackTimeout     time.Duration
	dialTimeout    time.Duration
	reconnectWait  time.Duration
	streamEvery    time.Duration
	streamMaxAge   time.Duration
	maxAuthFails   int
	placeholder    string
	perChat        rateLimit

	life sync.Mutex
	mu   sync.Mutex

	state       State
	lastError   string
	connectedAt *time.Time
	secret      string
	failedFP    string
	link        *link
}

// New makes the service; nothing starts before ApplySettings.
func New(cfg Config) *Service {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.HTTP == nil {
		cfg.HTTP = func() *http.Client { return http.DefaultClient }
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{
		cfg:            cfg,
		clock:          realClock{now: cfg.Now},
		heartbeatEvery: 30 * time.Second,
		ackTimeout:     5 * time.Second,
		dialTimeout:    15 * time.Second,
		reconnectWait:  10 * time.Second,
		streamEvery:    2 * time.Second,
		streamMaxAge:   5*time.Minute + 30*time.Second,
		maxAuthFails:   5,
		placeholder:    "<think></think>",
		perChat:        rateLimit{perMin: 30, perHour: 1000},
		state:          StateStopped,
	}
}

// SetClock replaces the service's clock; call it before ApplySettings.
func (s *Service) SetClock(c Clock) {
	if c != nil {
		s.clock = c
	}
}

// settings is the whole stored settings (the default model lives there too).
func (s *Service) settings(ctx context.Context) *jsonx.Object {
	if s.cfg.Settings == nil {
		return jsonx.NewObject()
	}
	o, err := s.cfg.Settings(ctx)
	if err != nil || o == nil {
		return jsonx.NewObject()
	}
	return o
}

func (s *Service) readSettings(ctx context.Context) (Settings, error) {
	if s.cfg.Settings == nil {
		return ReadSettings(nil), nil
	}
	o, err := s.cfg.Settings(ctx)
	if err != nil {
		return Settings{}, fmt.Errorf("WeCom: the settings could not be read: %w", err)
	}
	return ReadSettings(o), nil
}

func (s *Service) botURL() string {
	if s.cfg.BotWSURL != "" {
		return s.cfg.BotWSURL
	}
	return DefaultBotWSURL
}

// ApplySettings starts the bot when settings.wecom is enabled with a bot
// id and a secret, stops it when it is not, and starts it over when what
// the connection is made with changed. A replaced bot is left alone (only
// Reconnect brings it back), and so is one in error on the same settings.
func (s *Service) ApplySettings(ctx context.Context) error {
	s.life.Lock()
	defer s.life.Unlock()
	set, err := s.readSettings(ctx)
	if err != nil {
		return err
	}
	return s.applyLocked(ctx, set)
}

func (s *Service) applyLocked(ctx context.Context, set Settings) error {
	if !set.Enabled {
		s.stopLocked()
		return nil
	}
	if set.BotID == "" || set.BotSecret == "" {
		err := errors.New("WeCom: settings.wecom is on but has no botId and secret")
		s.stopLocked()
		s.transition(StateStopped, err)
		return err
	}
	s.mu.Lock()
	l, st, failedFP := s.link, s.state, s.failedFP
	s.mu.Unlock()
	switch st {
	case StateReplaced:
		return nil
	case StateConnecting, StateConnected:
		if l != nil && l.settings().sameConnection(set) {
			l.setSettings(set)
			return nil
		}
	case StateError:
		if failedFP == set.fingerprint() {
			return nil
		}
	}
	s.stopLocked()
	return s.startLocked(set)
}

func (s *Service) stopLocked() {
	s.mu.Lock()
	l := s.link
	s.link, s.failedFP = nil, ""
	s.mu.Unlock()
	if l != nil {
		_ = l.stopContext(context.Background())
	}
	s.transition(StateStopped, nil)
}

func (s *Service) startLocked(set Settings) error {
	l := newLink(s, set)
	s.mu.Lock()
	s.link, s.secret, s.failedFP = l, set.BotSecret, ""
	s.mu.Unlock()
	s.transition(StateConnecting, nil)
	go l.run()
	return nil
}

func (s *Service) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.life.Lock()
	defer s.life.Unlock()
	s.mu.Lock()
	l := s.link
	s.link, s.failedFP = nil, ""
	s.mu.Unlock()
	var err error
	if l != nil {
		err = l.stopContext(ctx)
	}
	s.transition(StateStopped, nil)
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	var at *time.Time
	if s.connectedAt != nil {
		t := *s.connectedAt
		at = &t
	}
	return Status{State: s.state, LastError: s.lastError, ConnectedAt: at}
}

// Reconnect dials again from the settings: the way out of replaced and of
// error. It waits a little for the connection, and says what went wrong
// when it is known by then.
func (s *Service) Reconnect(ctx context.Context) error {
	s.life.Lock()
	set, err := s.readSettings(ctx)
	if err != nil {
		s.life.Unlock()
		return err
	}
	if !set.Enabled || set.BotID == "" || set.BotSecret == "" {
		s.life.Unlock()
		return errors.New("WeCom: nothing to reconnect to: turn the bot on and give it a botId and a secret")
	}
	s.stopLocked()
	s.startLocked(set)
	s.life.Unlock()
	return s.waitUp(ctx)
}

func (s *Service) waitUp(ctx context.Context) error {
	deadline := time.Now().Add(s.reconnectWait)
	for {
		st := s.Status()
		switch st.State {
		case StateConnected:
			return nil
		case StateError, StateReplaced, StateStopped:
			if st.LastError != "" {
				return errors.New(st.LastError)
			}
			return errNotConnected
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *Service) current() *session {
	s.mu.Lock()
	l, st := s.link, s.state
	s.mu.Unlock()
	if l == nil || st != StateConnected || l.ctx.Err() != nil {
		return nil
	}
	l.mu.Lock()
	c := l.sess
	l.mu.Unlock()
	if c == nil || !c.isAuthed() || c.closed() {
		return nil
	}
	return c
}

// CronSend is cron delivery: the job's result, as markdown, in as many
// messages as it takes.
func (s *Service) CronSend(ctx context.Context, chatID, text string) error {
	return s.SendText(ctx, chatID, text)
}

// SendText pushes markdown to a chat (a user's userid, or a group's
// chatid), in as many messages as it takes.
func (s *Service) SendText(ctx context.Context, chatID, text string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return errors.New("WeCom: no chat to send to")
	}
	parts := splitText(text)
	if len(parts) == 0 {
		return errors.New("WeCom: nothing to send")
	}
	for i, part := range parts {
		if err := s.sendTo(ctx, chatID, markdownBody(part)); err != nil {
			if len(parts) > 1 {
				return fmt.Errorf("message %d of %d: %w", i+1, len(parts), err)
			}
			return err
		}
	}
	return nil
}

// SendFile uploads a file and pushes it to a chat, the caption first. An
// image or a video over its limit, and a voice that is not AMR, go as a
// file.
func (s *Service) SendFile(ctx context.Context, chatID, filePath, caption string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return errors.New("WeCom: no chat to send to")
	}
	f, size, kind, err := openUploadFile(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	c := s.current()
	if c == nil {
		return fmt.Errorf("%w (state %s)", errNotConnected, s.Status().State)
	}
	if caption != "" {
		if err := s.SendText(ctx, chatID, caption); err != nil {
			return err
		}
	}
	mediaID, err := c.l.uploadOpen(ctx, c, f, filePath, size, kind)
	if err != nil {
		return err
	}
	_, err = c.l.proactive(ctx, c, chatID, mediaBody(kind, mediaID))
	return err
}

func (s *Service) sendTo(ctx context.Context, chatID string, body map[string]any) error {
	c := s.current()
	if c == nil {
		return fmt.Errorf("%w (state %s)", errNotConnected, s.Status().State)
	}
	_, err := c.l.proactive(ctx, c, chatID, body)
	return err
}

func (s *Service) report(l *link, st State, err error) bool {
	s.mu.Lock()
	if s.link != l || l.ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	prev := s.transitionLocked(st, err)
	s.mu.Unlock()
	if prev != st || err != nil {
		msg := ""
		if err != nil {
			msg = ": " + s.redact(err.Error())
		}
		s.logf("state %s → %s%s", prev, st, msg)
	}
	return true
}

func (s *Service) failed(l *link) {
	s.mu.Lock()
	if s.link == l {
		s.failedFP = l.settings().fingerprint()
	}
	s.mu.Unlock()
}

func (s *Service) transition(next State, err error) {
	s.mu.Lock()
	prev := s.transitionLocked(next, err)
	s.mu.Unlock()
	if prev != next || err != nil {
		msg := ""
		if err != nil {
			msg = ": " + s.redact(err.Error())
		}
		s.logf("state %s → %s%s", prev, next, msg)
	}
}

func (s *Service) transitionLocked(next State, err error) State {
	prev := s.state
	s.state = next
	s.connectedAt = nil
	s.lastError = ""
	if next == StateConnected {
		now := s.cfg.Now()
		s.connectedAt = &now
	}
	if err != nil {
		s.lastError = s.redactLocked(err.Error())
	}
	return prev
}

func (s *Service) redact(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.redactLocked(text)
}

// redactLocked takes the secret out of a text (a gateway may echo it).
func (s *Service) redactLocked(text string) string {
	if s.secret == "" || text == "" {
		return text
	}
	return strings.ReplaceAll(text, s.secret, "***")
}

func (s *Service) logf(format string, args ...any) {
	if s.cfg.Logf == nil {
		return
	}
	s.cfg.Logf(s.redact(fmt.Sprintf("[WeCom] "+format, args...)))
}
