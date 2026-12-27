package endpoints

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Reader is what this module asks about spaces, rooms and messages.
type Reader interface {
	IsMember(ctx context.Context, spaceID, userID int64) (bool, error)
	Participants(ctx context.Context, roomID int64) ([]int64, error)
	// Message is a message as the bot may read it, nil when it may not, when it is gone or when
	// its room is end-to-end encrypted by now.
	Message(ctx context.Context, botID, roomID, messageID int64) (map[string]any, error)
}

const (
	refreshEvery = 30 * time.Second
	// maxSending is how many events are sent at once, maxSendingEach how many to one bot, so
	// that a slow one does not hold up the others.
	maxSending     = 32
	maxSendingEach = 4
	// lease outlives an attempt with the reads around it.
	lease = eventWait + 20*time.Second
)

// retries is how long to wait after each attempt that failed; the last one is given up.
var retries = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute}

// Start sends events until ctx ends. Every process of an instance does.
func (s *Service) Start(ctx context.Context, r Reader) {
	s.reader = r
	s.refresh(ctx)
	stargate.SetTap(s.heard)
	safego.Go("endpoints", func() {
		reread, look := time.NewTicker(refreshEvery), time.NewTicker(time.Second)
		defer reread.Stop()
		defer look.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-reread.C:
				s.refresh(ctx)
			case <-look.C:
				s.sendDue(ctx)
			case <-s.wake:
				s.sendDue(ctx)
			}
		}
	})
}

// refresh reads again who asked for events. Another process's change is noticed this way.
func (s *Service) refresh(ctx context.Context) {
	list, err := s.store.List(ctx)
	if err != nil {
		logger.Err("endpoints", err, map[string]any{"stage": "list"})
		return
	}
	list = slices.DeleteFunc(list, func(e Endpoint) bool { return len(e.Events) == 0 })
	s.wanting.Store(&list)
}

// heard is every event as this process publishes it, on the publisher's own goroutine: it only
// finds out whether there is anything to do.
func (s *Service) heard(p *stargate.Published) {
	list := s.wanting.Load()
	if list == nil || len(*list) == 0 || !slices.Contains(Events, p.Type) {
		return
	}
	data, _ := p.Data.(map[string]any)
	if data == nil {
		return
	}
	var to []Endpoint
	for _, e := range *list {
		if e.wants(p.Type) && concerns(p, data, e.BotID) {
			to = append(to, e)
		}
	}
	if len(to) == 0 {
		return
	}
	safego.Go("endpoints", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.enqueue(ctx, p, data, to)
	})
}

// concerns is what can be told from the event alone about whether it is for a bot.
func concerns(p *stargate.Published, data map[string]any, botID int64) bool {
	me := id.Format(botID)
	switch p.Type {
	case EventAdded, EventRemoved:
		return p.UserID == botID
	case EventMemberJoined:
		return p.UserID == 0 && data["id"] != me
	case EventMemberLeft:
		return p.UserID == 0 && data["user_id"] != me
	}
	// A message sent on someone's own channel is one only they get to see.
	secret, _ := data["ciphertext"].(string)
	if p.UserID != 0 || p.Scope.BotsBlind || data["sender_id"] == me || secret != "" || data["system_type"] != nil {
		return false
	}
	if p.Scope.SpaceID == 0 {
		return true // a PM; whose is looked up
	}
	mentions, _ := data["mentions"].([]string)
	return slices.Contains(mentions, me)
}

func (s *Service) enqueue(ctx context.Context, p *stargate.Published, data map[string]any, to []Endpoint) {
	j := job{Event: p.Type, Space: p.Scope.SpaceID, Room: p.Scope.RoomID, At: s.now().UTC()}
	fail := func(stage string, err error) {
		logger.Err("endpoints", err, map[string]any{"stage": stage, "event": p.Type})
	}
	var in func(botID int64) (bool, error)
	switch {
	case p.Type == EventMessage:
		raw, _ := data["id"].(string)
		var err error
		if j.Message, err = id.Parse(raw); err != nil {
			return
		}
		if p.Scope.SpaceID == 0 {
			who, err := s.reader.Participants(ctx, p.Scope.RoomID)
			if err != nil {
				fail("participants", err)
				return
			}
			in = func(botID int64) (bool, error) { return slices.Contains(who, botID), nil }
		}
	default:
		raw, err := json.Marshal(slim(p.Type, data))
		if err != nil {
			fail("data", err)
			return
		}
		j.Data = raw
		if p.UserID == 0 {
			in = func(botID int64) (bool, error) { return s.reader.IsMember(ctx, p.Scope.SpaceID, botID) }
		}
	}
	for i := range to {
		e := &to[i]
		if in != nil {
			if yes, err := in(e.BotID); err != nil {
				fail("member", err)
				continue
			} else if !yes {
				continue
			}
		}
		if e.Stopped(s.now()) {
			s.tellStopped(ctx, e)
			continue
		}
		one := j
		one.ID, one.Bot = id.Next(), e.BotID
		ok, err := s.queue.push(ctx, &one)
		if err != nil {
			fail("push", err)
		} else if !ok {
			logger.Warn("endpoints", "bot %d has %d events waiting: dropped %s", e.BotID, maxWaiting, p.Type)
		}
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// slim leaves out what a bot can ask for, and what must not wait in a queue: whether someone is
// online and what they are playing is only true now.
func slim(event string, data map[string]any) map[string]any {
	out := maps.Clone(data)
	switch event {
	case EventAdded:
		delete(out, "rooms")
		delete(out, "roles")
	case EventMemberJoined:
		delete(out, "presence")
	}
	return out
}

func (s *Service) sendDue(ctx context.Context) {
	for {
		free := cap(s.slots) - len(s.slots)
		if free <= 0 {
			return
		}
		jobs, err := s.queue.claim(ctx, s.now(), lease, free)
		if err != nil {
			if ctx.Err() == nil {
				logger.Err("endpoints", err, map[string]any{"stage": "claim"})
			}
			return
		}
		waits := 0
		for _, j := range jobs {
			if !s.start(j.Bot) {
				waits++
				s.put(ctx, j, s.now().Add(time.Second))
				continue
			}
			s.slots <- struct{}{}
			safego.Go("endpoints", func() {
				defer func() { <-s.slots; s.end(j.Bot) }()
				s.send(ctx, j)
			})
		}
		if len(jobs) < free || waits > 0 {
			return
		}
	}
}

func (s *Service) start(botID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[botID] >= maxSendingEach {
		return false
	}
	s.busy[botID]++
	return true
}

func (s *Service) end(botID int64) {
	s.mu.Lock()
	if s.busy[botID]--; s.busy[botID] <= 0 {
		delete(s.busy, botID)
	}
	s.mu.Unlock()
	select { // one of its own may have been put off
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) put(ctx context.Context, j *job, at time.Time) {
	if err := s.queue.later(ctx, j, at); err != nil {
		logger.Err("endpoints", err, map[string]any{"stage": "later", "bot": j.Bot})
	}
}

// send is one attempt at an event. On an error of our own the job is left to its lease.
func (s *Service) send(ctx context.Context, j *job) {
	fail := func(stage string, err error) {
		logger.Err("endpoints", err, map[string]any{"stage": stage, "bot": j.Bot, "event": j.Event})
	}
	over := func() {
		if err := s.queue.done(context.WithoutCancel(ctx), j); err != nil {
			fail("done", err)
		}
	}
	e, err := s.Of(ctx, j.Bot)
	if err != nil {
		fail("endpoint", err)
		return
	}
	if e == nil || !e.wants(j.Event) {
		over()
		return
	}
	data := any(j.Data)
	if j.Message != 0 {
		m, err := s.reader.Message(ctx, j.Bot, j.Room, j.Message)
		if err != nil {
			fail("message", err)
			return
		}
		if m == nil {
			over()
			return
		}
		data = m
	}
	event := map[string]any{"type": j.Event, "created_at": j.At, "data": data}
	if j.Space != 0 {
		event["space_id"] = id.Format(j.Space)
	}
	if j.Room != 0 {
		event["room_id"] = id.Format(j.Room)
	}
	d := &Delivery{DeliveryID: j.ID, Kind: KindEvent, Name: j.Event, Attempt: j.Tries + 1}
	r := s.post(ctx, e, map[string]any{
		"type": typeEvent, "id": id.Format(j.ID), "application_id": id.Format(e.ApplicationID), "attempt": d.Attempt, "event": event,
	}, eventWait, false)
	if ctx.Err() != nil {
		return // stopping: not the endpoint's fault
	}
	failed := r.Error != ""
	if failed == (e.FailingSince == nil) {
		var since *time.Time
		if failed {
			now := s.now().UTC()
			since = &now
		}
		if err := s.store.SetFailing(ctx, e.BotID, since); err != nil {
			fail("failing", err)
		}
	}
	if failed && j.Tries < len(retries) {
		at := s.now().Add(retries[j.Tries]).UTC()
		d.RetryAt = &at
		j.Tries++
		s.put(ctx, j, at)
	} else {
		over()
	}
	s.Record(ctx, e, d, r)
}

// tellStopped lets the owner know, once, that events are no longer sent.
func (s *Service) tellStopped(ctx context.Context, e *Endpoint) {
	if s.notify == nil || !cluster.Claim(ctx, s.redis, s.prefix, "endpoint-stopped:"+num(e.BotID)+":"+num(e.FailingSince.Unix()), 60*24*time.Hour) {
		return
	}
	app, err := s.apps.GetPublic(ctx, e.ApplicationID)
	if err == nil {
		err = s.notify(ctx, app.OwnerID, "The address of your bot "+app.Name+" has not accepted any event for three days, so none are sent to it any more. "+
			"Commands and buttons still are. Settings, Developers shows what went wrong; saving the address there again starts the events again.")
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Err("endpoints", err, map[string]any{"stage": "tell", "bot": e.BotID})
	}
}
