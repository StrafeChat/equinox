// Package scheduled sends messages at a time their author chose.
//
// In a plaintext room the server keeps the text and sends it, through messages.Create, so
// permissions, blocks, slowmode and automod are those of that moment. In an end-to-end
// encrypted room it cannot: it keeps only a copy encrypted to the author's own devices and says
// when the message is due, and the first of those devices online encrypts it for whoever is in
// the room by then and asks for it to be sent (Send).
//
// A message is sent once. Whoever sends it first claims it with a conditional write
// (Store.Update), and one whose sending was cut short is shown as such, never tried again
// unasked: it may have gone out.
package scheduled

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

const (
	// MaxItems bounds what one account may have waiting.
	MaxItems = 50
	// MaxAhead is how far away a message may be scheduled.
	MaxAhead = 366 * 24 * time.Hour

	// EventUpdate and EventRemove (sent, or cancelled) keep the account's own sessions in step.
	// EventDue asks them to send one for an end-to-end encrypted room.
	EventUpdate = "SCHEDULED_MESSAGE_UPDATE"
	EventRemove = "SCHEDULED_MESSAGE_REMOVE"
	EventDue    = "SCHEDULED_MESSAGE_DUE"

	sweepEvery = 15 * time.Second
	// sendWithin bounds one attempt.
	sendWithin = 30 * time.Second
	// interruptedAfter is when an attempt without an outcome counts as cut short.
	interruptedAfter = 2 * time.Minute
	// catchUp is how far back a process that just started looks for messages that fell due
	// while nothing was running.
	catchUp = 7 * 24 * time.Hour
	// filesKept is how long after its time an unsent message keeps its files.
	filesKept = 30 * 24 * time.Hour
	// senders is how many people's messages are sent at a time.
	senders = 8
)

var (
	ErrFull     = errors.New("you have scheduled the maximum of 50 messages; cancel some first")
	ErrTime     = errors.New("a message must be scheduled for a time in the future and within a year")
	ErrEmpty    = errors.New("a scheduled message needs text or files")
	ErrNotFound = errors.New("scheduled message not found")
	// ErrBusy: it is being sent, or was changed at the same moment.
	ErrBusy = errors.New("this message is being sent or was just changed")
	// ErrNeedsDevice: only the person's own devices can send into an encrypted room.
	ErrNeedsDevice = errors.New("a message for an encrypted room must be sent encrypted, by one of your devices")
	errBanned      = errors.New("account is banned")
)

// Messages is what scheduling needs of the messages module (messages.Service).
type Messages interface {
	CheckSend(ctx context.Context, userID, roomID int64, encrypted bool, uploads []string) ([]messages.Attachment, error)
	Create(ctx context.Context, userID, roomID int64, in *messages.CreateMessageInput) (*messages.Message, error)
	HoldUploads(ctx context.Context, roomID int64, list []messages.Attachment, until time.Time)
}

// Bans says whether the instance banned an account. Its sessions are gone then, but what it
// scheduled is not.
type Bans interface {
	BanReason(ctx context.Context, userID int64) (banned bool, reason string, err error)
}

type Service struct {
	store    Store
	messages Messages
	bans     Bans
	redis    *redis.Client
	prefix   string
	region   string
	now      func() time.Time
	// publish is stargate.PublishToUser; tests replace it.
	publish func(ctx context.Context, userID int64, event string, data any)
}

func NewService(store Store, msgs Messages, bans Bans, rdb *redis.Client, prefix, region string) *Service {
	s := &Service{store: store, messages: msgs, bans: bans, redis: rdb, prefix: prefix, region: region, now: time.Now}
	s.publish = func(ctx context.Context, userID int64, event string, data any) {
		if s.redis != nil {
			stargate.PublishToUser(ctx, s.redis, userID, event, data, s.region)
		}
	}
	return s
}

// interrupted: whoever was sending it never said how that went.
func (it *Item) interrupted(now time.Time) bool {
	return it.State == stateSending && now.Sub(it.StateAt) > interruptedAfter
}

// The queue expires independently of the draft. Derive missed sends on
// read so outages longer than the queue TTL are visible without a scan.
// Encrypted drafts can still be sent by a device when it reconnects.
func (it *Item) missed(now time.Time) bool {
	return it.State == stateScheduled && !it.Encrypted && it.SendAt.Before(now.Add(-catchUp))
}

// JSON is an item as its author's clients get it.
func (s *Service) JSON(it *Item) map[string]any {
	now := s.now()
	out := map[string]any{
		"id": id.Format(it.ID), "room_id": id.Format(it.RoomID), "encrypted": it.Encrypted, "content": it.Content,
		"reply_to_id": nil, "reply_mention": it.ReplyMention, "attachments": it.Attachments,
		"send_at": it.SendAt.UTC(), "created_at": it.CreatedAt.UTC(), "status": it.State, "error": nil,
	}
	if it.ReplyToID != nil {
		out["reply_to_id"] = id.Format(*it.ReplyToID)
	}
	if it.Attachments == nil {
		out["attachments"] = []messages.Attachment{}
	}
	switch {
	case it.missed(now):
		out["status"] = stateFailed
		out["error"] = map[string]any{"status": 410, "error": "scheduled send missed the seven-day delivery window", "code": "schedule_missed"}
	case it.interrupted(now):
		out["status"] = stateFailed
		out["error"] = map[string]any{"status": 500, "error": "sending was interrupted", "code": "interrupted"}
	case it.State == stateFailed:
		out["error"] = json.RawMessage(it.Refusal)
	case it.State == stateScheduled && it.Encrypted && !it.SendAt.After(now):
		// For any device that comes online: it goes by the server's clock, not its own.
		out["status"] = "due"
	}
	return out
}

// List is everything the account has waiting, soonest first.
func (s *Service) List(ctx context.Context, userID int64) ([]Item, error) {
	items, err := s.store.List(ctx, userID)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(a, b int) bool {
		if !items[a].SendAt.Equal(items[b].SendAt) {
			return items[a].SendAt.Before(items[b].SendAt)
		}
		return items[a].ID < items[b].ID
	})
	return items, nil
}

// Draft is a message to schedule: Plaintext for a plaintext room, Ciphertext (encrypted to the
// author's own devices) for an encrypted one.
type Draft struct {
	RoomID       int64
	SendAt       time.Time
	Plaintext    string
	Ciphertext   string
	ReplyToID    *int64
	ReplyMention bool
	Attachments  []string
}

// sendTime checks a chosen time. Scylla keeps milliseconds, and the queue row is found again by
// its exact time.
func (s *Service) sendTime(t time.Time) (time.Time, error) {
	now := s.now().UTC()
	t = t.UTC().Truncate(time.Millisecond)
	if !t.After(now) || t.After(now.Add(MaxAhead)) {
		return t, ErrTime
	}
	return t, nil
}

func (s *Service) Create(ctx context.Context, userID int64, d Draft) (*Item, error) {
	at, err := s.sendTime(d.SendAt)
	if err != nil {
		return nil, err
	}
	encrypted := d.Ciphertext != ""
	if encrypted && d.Plaintext != "" {
		return nil, messages.ErrInvalidInput
	}
	if !encrypted && d.Plaintext == "" && len(d.Attachments) == 0 {
		return nil, ErrEmpty
	}
	if err := messages.ValidateContent(d.Plaintext, d.Ciphertext); err != nil {
		return nil, err
	}
	files, err := s.messages.CheckSend(ctx, userID, d.RoomID, encrypted, d.Attachments)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	it := &Item{
		UserID: userID, ID: id.Next(), RoomID: d.RoomID, Encrypted: encrypted, Content: d.Plaintext + d.Ciphertext,
		ReplyToID: d.ReplyToID, ReplyMention: d.ReplyMention && d.ReplyToID != nil, Attachments: files,
		SendAt: at, CreatedAt: now, State: stateScheduled, StateAt: now, Rev: 1,
	}
	if err := s.store.Create(ctx, it); err != nil {
		return nil, err
	}
	s.messages.HoldUploads(ctx, it.RoomID, files, at.Add(filesKept))
	s.publish(ctx, userID, EventUpdate, s.JSON(it))
	return it, nil
}

// open is the account's item, unless it is being sent.
func (s *Service) open(ctx context.Context, userID, itemID int64) (*Item, error) {
	it, err := s.store.Get(ctx, userID, itemID)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, ErrNotFound
	}
	if it.State == stateSending && !it.interrupted(s.now()) {
		return nil, ErrBusy
	}
	return it, nil
}

// Edit changes the text, the time or both, and schedules one that failed again. The files stay.
func (s *Service) Edit(ctx context.Context, userID, itemID int64, content *string, sendAt *time.Time) (*Item, error) {
	it, err := s.open(ctx, userID, itemID)
	if err != nil {
		return nil, err
	}
	was := it.due()
	if sendAt != nil {
		it.SendAt = *sendAt
	}
	if it.SendAt, err = s.sendTime(it.SendAt); err != nil {
		return nil, err
	}
	if content != nil {
		it.Content = *content
	}
	if it.Content == "" && (it.Encrypted || len(it.Attachments) == 0) {
		return nil, ErrEmpty
	}
	plain, cipher := it.Content, ""
	if it.Encrypted {
		plain, cipher = "", it.Content
	}
	if err := messages.ValidateContent(plain, cipher); err != nil {
		return nil, err
	}
	if _, err := s.messages.CheckSend(ctx, userID, it.RoomID, it.Encrypted, it.uploads()); err != nil {
		return nil, err
	}
	if err := s.move(ctx, it, stateScheduled, ""); err != nil {
		return nil, err
	}
	if !was.SendAt.Equal(it.SendAt) {
		s.dequeue(ctx, was)
		s.messages.HoldUploads(ctx, it.RoomID, it.Attachments, it.SendAt.Add(filesKept))
	}
	s.publish(ctx, userID, EventUpdate, s.JSON(it))
	return it, nil
}

// Cancel removes one that has not been sent. One already gone is a no-op.
func (s *Service) Cancel(ctx context.Context, userID, itemID int64) error {
	it, err := s.open(ctx, userID, itemID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ok, err := s.store.Delete(ctx, it)
	if err != nil {
		return err
	}
	if !ok {
		return ErrBusy
	}
	s.messages.HoldUploads(ctx, it.RoomID, it.Attachments, s.now())
	s.dequeue(ctx, it.due())
	s.publish(ctx, userID, EventRemove, map[string]any{"id": id.Format(itemID)})
	return nil
}

// Send sends one now, at its author's wish or because a device of theirs was told it is due.
// For an encrypted room `sealed` is the message encrypted for the people in it, with the
// mentions the device declares; for a plaintext one it is ignored. An error is a refusal,
// which the item then shows.
func (s *Service) Send(ctx context.Context, userID, itemID int64, sealed *messages.CreateMessageInput) error {
	it, err := s.open(ctx, userID, itemID)
	if err != nil {
		return err
	}
	in := &messages.CreateMessageInput{Plaintext: it.Content}
	if it.Encrypted {
		if sealed == nil || sealed.Ciphertext == "" {
			return ErrNeedsDevice
		}
		in = &messages.CreateMessageInput{
			SenderDeviceID: sealed.SenderDeviceID, Ciphertext: sealed.Ciphertext,
			Mentions: sealed.Mentions, MentionRoles: sealed.MentionRoles, MentionEveryone: sealed.MentionEveryone,
			MentionHere: sealed.MentionHere,
		}
	}
	was := it.due()
	refused, err := s.send(ctx, it, in)
	if err != nil {
		return err
	}
	if !it.SendAt.Equal(was.SendAt) || it.State != stateScheduled {
		s.dequeue(ctx, was)
	}
	return refused
}

// send claims the item, sends its message and records how that went. The first error is the
// refusal of the message; the second means the item could not be claimed.
func (s *Service) send(ctx context.Context, it *Item, in *messages.CreateMessageInput) (refused, err error) {
	if err := s.move(ctx, it, stateSending, ""); err != nil {
		return nil, err
	}
	in.ReplyToID, in.ReplyMention, in.Attachments = (*messages.SnowflakeID)(it.ReplyToID), it.ReplyMention, it.uploads()

	// Claimed, it is seen through, also when the device that asked hangs up.
	ctx = context.WithoutCancel(ctx)
	attempt, cancel := context.WithTimeout(ctx, sendWithin)
	refused = s.attempt(attempt, it, in)
	cancel()

	if refused == nil {
		if _, err := s.store.Delete(ctx, it); err != nil {
			logger.Err("scheduled", err, map[string]any{"step": "sent"})
		}
		s.publish(ctx, it.UserID, EventRemove, map[string]any{"id": id.Format(it.ID)})
		return nil, nil
	}
	if wait := messages.RetryAfter(refused); wait > 0 {
		// Only too soon after another message: it goes when that is over.
		it.SendAt = s.now().UTC().Add(wait).Truncate(time.Millisecond)
		err = s.move(ctx, it, stateScheduled, "")
	} else {
		err = s.move(ctx, it, stateFailed, refusal(refused))
	}
	if err != nil {
		// Shown as interrupted.
		logger.Err("scheduled", err, map[string]any{"step": "outcome"})
	}
	s.publish(ctx, it.UserID, EventUpdate, s.JSON(it))
	return refused, nil
}

func (s *Service) attempt(ctx context.Context, it *Item, in *messages.CreateMessageInput) error {
	if banned, _, err := s.bans.BanReason(ctx, it.UserID); err != nil {
		return err
	} else if banned {
		return errBanned
	}
	// Create judges the rest; this one refuses a room whose encryption changed.
	if _, err := s.messages.CheckSend(ctx, it.UserID, it.RoomID, it.Encrypted, in.Attachments); err != nil {
		return err
	}
	_, err := s.messages.Create(ctx, it.UserID, it.RoomID, in)
	return err
}

// Refusal is the status and body that answer a refused send.
func Refusal(err error) (int, map[string]any) {
	if errors.Is(err, errBanned) {
		return 403, map[string]any{"error": err.Error()}
	}
	return messages.Refusal(err)
}

// refusal is what an item keeps of it.
func refusal(err error) string {
	status, body := Refusal(err)
	kept := map[string]any{"status": status}
	for k, v := range body {
		kept[k] = v
	}
	raw, err := json.Marshal(kept)
	if err != nil {
		return `{"status":500,"error":"internal error"}`
	}
	return string(raw)
}

// move writes the item in its new state, or errors with ErrBusy if someone else was first.
func (s *Service) move(ctx context.Context, it *Item, state, refusal string) error {
	it.State, it.StateAt, it.Refusal = state, s.now().UTC().Truncate(time.Millisecond), refusal
	ok, err := s.store.Update(ctx, it)
	if err == nil && !ok {
		return ErrBusy
	}
	return err
}

func (it *Item) uploads() []string {
	out := make([]string, len(it.Attachments))
	for i, a := range it.Attachments {
		out[i] = a.ID
	}
	return out
}

// dequeue is housekeeping: a stale queue row is ignored when due.
func (s *Service) dequeue(ctx context.Context, d Due) {
	if err := s.store.DropDue(ctx, d); err != nil {
		logger.Err("scheduled", err, map[string]any{"step": "dequeue"})
	}
}

// PurgeUser deletes everything the account scheduled, files included.
func (s *Service) PurgeUser(ctx context.Context, userID int64) error {
	items, err := s.store.List(ctx, userID)
	if err != nil {
		return err
	}
	for _, it := range items {
		s.messages.HoldUploads(ctx, it.RoomID, it.Attachments, s.now())
	}
	return s.store.PurgeUser(ctx, userID)
}

// StartWorker sends messages as they fall due.
func (s *Service) StartWorker(ctx context.Context) {
	safego.Go("scheduled", func() {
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
				if !cluster.Claim(ctx, s.redis, s.prefix, "scheduled-messages", sweepEvery) {
					continue
				}
				from = s.sweep(ctx, from)
			}
		}
	})
}

// sweep deals with what fell due from the hour of from until now, and returns where the next
// sweep starts: this hour, or from again if something could not be read.
func (s *Service) sweep(ctx context.Context, from time.Time) time.Time {
	now := s.now().UTC()
	if oldest := now.Add(-catchUp); from.Before(oldest) {
		from = oldest
	}
	for h := from.UTC().Truncate(time.Hour); !h.After(now); h = h.Add(time.Hour) {
		due, err := s.store.ListDue(ctx, bucketOf(h), now)
		if err != nil {
			logger.Err("scheduled", err, map[string]any{"step": "list due"})
			return from
		}
		if !s.fireAll(ctx, due) {
			return from
		}
	}
	// The hour before as well next time: one scheduled near its end by another process, whose
	// clock is a little behind, may land there after this sweep read it.
	return now.Add(-time.Hour)
}

// fireAll fires each person's messages in order, several people's at a time so one slow
// instance does not hold up the others. False if any could not be dealt with.
func (s *Service) fireAll(ctx context.Context, due []Due) bool {
	byUser := map[int64][]Due{}
	for _, d := range due {
		byUser[d.UserID] = append(byUser[d.UserID], d)
	}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		ok    = true
		slots = make(chan struct{}, senders)
	)
	for _, list := range byUser {
		slots <- struct{}{}
		wg.Add(1)
		safego.Go("scheduled", func() {
			defer func() { <-slots; wg.Done() }()
			for _, d := range list {
				if err := s.fire(ctx, d); err != nil {
					logger.Err("scheduled", err, map[string]any{"step": "send", "user_id": d.UserID})
					mu.Lock()
					ok = false
					mu.Unlock()
					return
				}
			}
		})
	}
	wg.Wait()
	return ok
}

func (s *Service) fire(ctx context.Context, d Due) error {
	it, err := s.store.Get(ctx, d.UserID, d.ID)
	if err != nil {
		return err
	}
	// The oldest hourly bucket may also contain entries outside catchUp.
	if it != nil && it.State == stateScheduled && it.SendAt.Equal(d.SendAt) && !it.missed(s.now()) {
		if it.Encrypted {
			// A device that is not online now finds it due in the list when it is.
			s.publish(ctx, d.UserID, EventDue, s.JSON(it))
		} else if _, err := s.send(ctx, it, &messages.CreateMessageInput{Plaintext: it.Content}); err != nil && !errors.Is(err, ErrBusy) {
			return err
		}
	}
	return s.store.DropDue(ctx, d)
}
