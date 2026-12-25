package endpoints

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
)

// Types of request, beside the interactions' own (commands.Kind*).
const (
	typeEvent = 0
	typePing  = 1
)

const (
	maxURL = 500
	// maxAtOnce is how many interactions may wait for one bot in this process.
	maxAtOnce = 30
	// logEach is how many deliveries of one bot are written down in a minute, of those that
	// went well and of those that did not.
	logEach   = 30
	shownLast = 50
)

func formatID(v int64) string { return id.Format(v) }

type Service struct {
	store  Store
	queue  queue
	client *http.Client
	redis  *redis.Client
	prefix string
	now    func() time.Time

	allowPrivate bool
	instanceKey  func(ctx context.Context) ([]byte, error)
	keyMu        sync.Mutex
	keyBytes     []byte

	// Set before Start; SetX.
	apps   *applications.Service
	notify func(ctx context.Context, userID int64, text string) error
	reader Reader

	// wanting is the endpoints that asked for events, read again now and then.
	wanting atomic.Pointer[[]Endpoint]

	mu     sync.Mutex
	atOnce map[int64]int // bot -> interactions waiting for it
	logged map[int64]*[2]int
	minute int64
	wake   chan struct{}
	slots  chan struct{}
	busy   map[int64]int // bot -> events being sent to it
}

// NewService: instanceKey is the secret every bot's signing key is worked out from.
func NewService(store Store, rdb *redis.Client, prefix string, allowPrivate bool, instanceKey func(ctx context.Context) ([]byte, error)) *Service {
	return &Service{
		store: store, queue: newQueue(rdb, prefix), client: newClient(allowPrivate), redis: rdb, prefix: prefix, now: time.Now,
		allowPrivate: allowPrivate, instanceKey: instanceKey,
		atOnce: map[int64]int{}, logged: map[int64]*[2]int{}, busy: map[int64]int{},
		wake: make(chan struct{}, 1), slots: make(chan struct{}, maxSending),
	}
}

// SetApplications gives the service the applications, whose owners change their endpoints.
func (s *Service) SetApplications(a *applications.Service) { s.apps = a }

// SetNotify is how an owner is told that events are no longer sent.
func (s *Service) SetNotify(f func(ctx context.Context, userID int64, text string) error) {
	s.notify = f
}

func (s *Service) key(ctx context.Context, botID int64) (ed25519.PrivateKey, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.keyBytes == nil {
		k, err := s.instanceKey(ctx)
		if err != nil {
			return nil, err
		}
		s.keyBytes = k
	}
	return keyOf(s.keyBytes, botID), nil
}

// ---- settings --------------------------------------------------------------------------------

// Settings is an endpoint as its owner sees it; the key is there before the address is, since the
// bot needs it to pass the check.
type Settings struct {
	URL          string     `json:"url"` // "" for none
	Events       []string   `json:"events"`
	PublicKey    string     `json:"public_key"`
	FailingSince *time.Time `json:"failing_since"`
	// Stopped: no more events are sent until the endpoint is saved again.
	Stopped         bool     `json:"stopped"`
	AvailableEvents []string `json:"available_events"`
}

// owned is the application, whose bot is what an endpoint belongs to.
func (s *Service) owned(ctx context.Context, ownerID, appID int64) (*applications.Application, error) {
	app, err := s.apps.Get(ctx, ownerID, appID)
	if err == nil && !app.HasBot() {
		err = applications.ErrNoBot
	}
	return app, err
}

func (s *Service) settings(ctx context.Context, botID int64, e *Endpoint) (*Settings, error) {
	key, err := s.key(ctx, botID)
	if err != nil {
		return nil, err
	}
	out := &Settings{Events: []string{}, PublicKey: hex.EncodeToString(key.Public().(ed25519.PublicKey)), AvailableEvents: Events}
	if e != nil {
		out.URL, out.FailingSince, out.Stopped = e.URL, e.FailingSince, e.Stopped(s.now())
		out.Events = append(out.Events, e.Events...)
	}
	return out, nil
}

func (s *Service) Get(ctx context.Context, ownerID, appID int64) (*Settings, error) {
	app, err := s.owned(ctx, ownerID, appID)
	if err != nil {
		return nil, err
	}
	e, err := s.store.Get(ctx, app.BotUserID)
	if err != nil {
		return nil, err
	}
	return s.settings(ctx, app.BotUserID, e)
}

func (s *Service) checkURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxURL || u.Hostname() == "" || u.User != nil || strings.Contains(raw, "#") {
		return "", ErrURL
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && s.allowPrivate) {
		return "", ErrURL
	}
	return u.String(), nil
}

// Put sets an endpoint, once the address has shown it is the bot's (check). Saving one again
// checks it again, and starts the events again that were stopped.
func (s *Service) Put(ctx context.Context, ownerID, appID int64, rawURL string, events []string) (*Settings, error) {
	app, err := s.owned(ctx, ownerID, appID)
	if err != nil {
		return nil, err
	}
	to, err := s.checkURL(rawURL)
	if err != nil {
		return nil, err
	}
	e := &Endpoint{BotID: app.BotUserID, ApplicationID: app.ID, URL: to, UpdatedAt: s.now().UTC().Truncate(time.Millisecond)}
	for _, name := range Events { // in one order, each once
		if slices.Contains(events, name) {
			e.Events = append(e.Events, name)
		}
	}
	for _, name := range events {
		if !slices.Contains(Events, name) {
			return nil, ErrEvents
		}
	}
	r := s.check(ctx, e)
	s.Record(ctx, e, &Delivery{Kind: KindPing}, r)
	if r.Error != "" {
		detail := ""
		if r.Error == FailedStatus {
			detail = http.StatusText(r.Status)
			if detail == "" {
				detail = "?"
			}
			detail = num(int64(r.Status)) + " " + detail
		}
		return nil, refused(r.Error, detail)
	}
	if err := s.store.Put(ctx, e); err != nil {
		return nil, err
	}
	s.refresh(ctx)
	return s.settings(ctx, app.BotUserID, e)
}

func (s *Service) Delete(ctx context.Context, ownerID, appID int64) error {
	app, err := s.owned(ctx, ownerID, appID)
	if err != nil {
		return err
	}
	if err := s.store.Delete(ctx, app.BotUserID); err != nil {
		return err
	}
	s.refresh(ctx)
	return nil
}

// Last is the newest deliveries to the endpoint of an application's bot.
func (s *Service) Last(ctx context.Context, ownerID, appID int64) ([]Delivery, error) {
	app, err := s.owned(ctx, ownerID, appID)
	if err != nil {
		return nil, err
	}
	return s.store.Deliveries(ctx, app.BotUserID, shownLast)
}

// ---- interactions ----------------------------------------------------------------------------

// Of is where a bot is reached, nil when that is the gateway. A nil Service knows none.
func (s *Service) Of(ctx context.Context, botID int64) (*Endpoint, error) {
	if s == nil {
		return nil, nil
	}
	e, err := s.store.Get(ctx, botID)
	if err != nil || e == nil {
		return nil, err
	}
	// As its token would be: a banned bot, or one whose owner is, gets nothing.
	if banned, err := s.apps.BotBanned(ctx, e.BotID, e.ApplicationID); err != nil || banned {
		return nil, err
	}
	return e, nil
}

// Interact hands an interaction to a bot. It is sent once: by the time it could be tried again,
// whoever is waiting has been told that it failed.
func (s *Service) Interact(ctx context.Context, e *Endpoint, interaction any) *Reply {
	s.mu.Lock()
	full := s.atOnce[e.BotID] >= maxAtOnce
	if !full {
		s.atOnce[e.BotID]++
	}
	s.mu.Unlock()
	if full {
		return &Reply{Error: FailedBusy}
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.atOnce[e.BotID]--; s.atOnce[e.BotID] <= 0 {
			delete(s.atOnce, e.BotID)
		}
	}()
	return s.post(ctx, e, interaction, interactionWait, false)
}

// Record writes down how a delivery went, for the owner. A bot that gets very many has only some
// of them written down.
func (s *Service) Record(ctx context.Context, e *Endpoint, d *Delivery, r *Reply) {
	if !s.mayLog(e.BotID, r.Error != "") {
		return
	}
	d.ID, d.Attempt, d.At = id.Next(), max(d.Attempt, 1), s.now().UTC().Truncate(time.Millisecond)
	d.Status, d.Error, d.Detail, d.Took = r.Status, r.Error, r.Detail, r.Took
	if err := s.store.AddDelivery(context.WithoutCancel(ctx), e.BotID, d); err != nil {
		logger.Err("endpoints", err, map[string]any{"stage": "record", "bot": e.BotID})
	}
}

func (s *Service) mayLog(botID int64, failed bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.now().Unix() / 60; m != s.minute {
		s.minute = m
		clear(s.logged)
	}
	n := s.logged[botID]
	if n == nil {
		n = &[2]int{}
		s.logged[botID] = n
	}
	which := 0
	if failed {
		which = 1
	}
	n[which]++
	return n[which] <= logEach
}
