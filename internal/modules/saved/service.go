// Package saved is a person's private list of messages kept for later, each with an optional
// reminder. It stores which message and when, never what it says: clients read the message
// through the ordinary route, with its permission checks, its origin and its encryption, so
// saving copies nothing out of a room and works the same in an encrypted one. Nobody else is
// told, the message's author and other instances included.
package saved

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

const (
	// MaxItems bounds one account's list.
	MaxItems = 500
	// MaxAhead is how far away a reminder may be.
	MaxAhead = 366 * 24 * time.Hour

	// EventUpdate and EventRemove keep the account's own sessions in step; EventReminder says
	// a reminder went off.
	EventUpdate   = "SAVED_MESSAGE_UPDATE"
	EventRemove   = "SAVED_MESSAGE_REMOVE"
	EventReminder = "SAVED_MESSAGE_REMINDER"

	sweepEvery      = 15 * time.Second
	reminderWorkers = 8
	// catchUp is how far back a process that just started looks for reminders that fell due
	// while nothing was running.
	catchUp = 7 * 24 * time.Hour
)

var (
	ErrFull       = errors.New("you have saved the maximum of 500 messages; remove some first")
	ErrRemindTime = errors.New("a reminder must be in the future and within a year")
)

// Messages is what saving needs of the messages module (messages.Service).
type Messages interface {
	// CheckReadable errors unless the message exists and the account may read it.
	CheckReadable(ctx context.Context, userID, roomID, msgID int64) error
	// PushReminder notifies the account's own devices about the message.
	PushReminder(ctx context.Context, userID, roomID, msgID int64) error
}

type Service struct {
	store    Store
	messages Messages
	redis    *redis.Client
	prefix   string
	region   string
	now      func() time.Time
	// publish is stargate.PublishToUser; tests replace it.
	publish func(ctx context.Context, userID int64, event string, data any)
}

func NewService(store Store, messages Messages, rdb *redis.Client, prefix, region string) *Service {
	s := &Service{store: store, messages: messages, redis: rdb, prefix: prefix, region: region, now: time.Now}
	s.publish = func(ctx context.Context, userID int64, event string, data any) {
		if s.redis != nil {
			stargate.PublishToUser(ctx, s.redis, userID, event, data, s.region)
		}
	}
	return s
}

// The item outlives its queue entry. An undelivered reminder outside the
// worker window stays visible until the person clears it or sets a new time.
func (it *Item) missed(now time.Time) bool {
	return it.RemindAt != nil && !it.RemindAt.IsZero() && it.RemindedAt == nil && it.RemindAt.Before(now.Add(-catchUp))
}

// JSON is an item as clients get it.
func (it *Item) JSON(now time.Time) map[string]any {
	stamp := func(t *time.Time) any {
		if t == nil || t.IsZero() {
			return nil
		}
		return t.UTC()
	}
	return map[string]any{
		"message_id": id.Format(it.MessageID), "room_id": id.Format(it.RoomID),
		"saved_at": it.SavedAt.UTC(), "remind_at": stamp(it.RemindAt), "reminded_at": stamp(it.RemindedAt),
		"reminder_failed": it.missed(now),
	}
}

// List is everything the account saved, newest first.
func (s *Service) List(ctx context.Context, userID int64) ([]Item, error) {
	items, err := s.store.List(ctx, userID)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(a, b int) bool {
		if !items[a].SavedAt.Equal(items[b].SavedAt) {
			return items[a].SavedAt.After(items[b].SavedAt)
		}
		return items[a].MessageID > items[b].MessageID
	})
	return items, nil
}

// Save saves a message, or changes the reminder of one already saved. With setReminder the
// reminder becomes remindAt (nil: none); without it an existing one stays.
func (s *Service) Save(ctx context.Context, userID, roomID, msgID int64, setReminder bool, remindAt *time.Time) (*Item, error) {
	now := s.now().UTC()
	if remindAt != nil {
		// Scylla keeps milliseconds, and the queue row is found again by its exact time.
		t := remindAt.UTC().Truncate(time.Millisecond)
		if !t.After(now) || t.After(now.Add(MaxAhead)) {
			return nil, ErrRemindTime
		}
		remindAt = &t
	}
	it, err := s.store.Get(ctx, userID, msgID)
	if err != nil {
		return nil, err
	}
	// One already saved may have become unreadable since; its reminder can still be changed.
	if it == nil {
		if err := s.messages.CheckReadable(ctx, userID, roomID, msgID); err != nil {
			return nil, err
		}
		it = &Item{UserID: userID, MessageID: msgID, RoomID: roomID, SavedAt: now.Truncate(time.Millisecond)}
	} else if !setReminder {
		return it, nil
	}
	previous := *it
	if setReminder {
		it.RemindAt, it.RemindedAt = remindAt, nil
	}
	if err := s.store.Put(ctx, it); err != nil {
		return nil, err
	}
	if setReminder && (remindAt == nil || previous.RemindAt == nil || !previous.RemindAt.Equal(*remindAt)) {
		s.unqueue(ctx, &previous)
	}
	s.publish(ctx, userID, EventUpdate, it.JSON(s.now()))
	return it, nil
}

// Remove takes a message off the list, with its reminder. Removing one not on it is a no-op.
func (s *Service) Remove(ctx context.Context, userID, msgID int64) error {
	it, err := s.store.Get(ctx, userID, msgID)
	if err != nil || it == nil {
		return err
	}
	if err := s.store.Delete(ctx, userID, msgID); err != nil {
		return err
	}
	s.unqueue(ctx, it)
	s.publish(ctx, userID, EventRemove, map[string]any{"message_id": id.Format(msgID)})
	return nil
}

// unqueue is housekeeping: a stale queue row is ignored when due (Store.Fire).
func (s *Service) unqueue(ctx context.Context, it *Item) {
	if it.RemindAt == nil || it.RemindedAt != nil {
		return
	}
	if err := s.store.DropDue(ctx, Due{RemindAt: *it.RemindAt, UserID: it.UserID, MessageID: it.MessageID}); err != nil {
		logger.Err("saved", err, map[string]any{"step": "unqueue"})
	}
}

// StartWorker delivers reminders as they fall due.
func (s *Service) StartWorker(ctx context.Context) {
	safego.Go("saved", func() {
		t := time.NewTicker(sweepEvery)
		defer t.Stop()
		// Everything before from has been swept by this process, so an outage of any length up
		// to catchUp is made up for afterwards.
		from := s.now().Add(-catchUp)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !cluster.Claim(ctx, s.redis, s.prefix, "saved-reminders", sweepEvery) {
					continue
				}
				from = s.sweep(ctx, from)
			}
		}
	})
}

// Keep a single concurrency limit across hours. Each reminder has its own
// conditional claim, so a slow push need not delay the next one, even for
// the same account. Revisit the range on error, including failed reads.
func (s *Service) sweep(ctx context.Context, from time.Time) time.Time {
	now := s.now().UTC()
	if oldest := now.Add(-catchUp); from.Before(oldest) {
		from = oldest
	}
	var wg sync.WaitGroup
	var retry atomic.Bool
	slots := make(chan struct{}, reminderWorkers)
hours:
	for h := from.UTC().Truncate(time.Hour); !h.After(now) && ctx.Err() == nil; h = h.Add(time.Hour) {
		due, err := s.store.ListDue(ctx, bucketOf(h), now)
		if err != nil {
			logger.Err("saved", err, map[string]any{"step": "list reminders"})
			retry.Store(true)
			continue
		}
		for _, d := range due {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				break hours
			}
			wg.Add(1)
			safego.Go("saved", func() {
				done := false
				defer func() {
					if !done {
						retry.Store(true)
					}
					<-slots
					wg.Done()
				}()
				if err := s.fire(ctx, d); err != nil {
					logger.Err("saved", err, map[string]any{"step": "reminder", "user_id": d.UserID})
					return
				}
				done = true
			})
		}
	}
	wg.Wait()
	if ctx.Err() != nil || retry.Load() {
		return from
	}
	// The hour before as well next time: one saved near its end by another process, whose
	// clock is a little behind, may land there after this sweep read it.
	return now.Add(-time.Hour)
}

func (s *Service) fire(ctx context.Context, d Due) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// Load the notification payload before consuming the single-use claim.
	// A read failure after Fire would leave no way to retry this reminder.
	it, err := s.store.Get(ctx, d.UserID, d.MessageID)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	if it == nil || it.RemindAt == nil || !it.RemindAt.Equal(d.RemindAt) || it.RemindedAt != nil || it.missed(now) {
		return s.store.DropDue(ctx, d)
	}
	at := now.Truncate(time.Millisecond)
	fired, err := s.store.Fire(ctx, d, at)
	if err != nil {
		return err
	}
	if fired {
		it.RemindedAt = &at
		s.publish(ctx, d.UserID, EventReminder, it.JSON(s.now()))
		// The message may be gone or out of reach by now. The list still shows the reminder.
		if err := s.messages.PushReminder(ctx, d.UserID, it.RoomID, it.MessageID); err != nil {
			logger.Warn("saved", "no push for a reminder: %v", err)
		}
	}
	return s.store.DropDue(ctx, d)
}
