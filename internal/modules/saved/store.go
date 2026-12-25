package saved

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// Item is one saved message.
type Item struct {
	UserID     int64
	MessageID  int64
	RoomID     int64
	SavedAt    time.Time
	RemindAt   *time.Time
	RemindedAt *time.Time
}

// Due is a reminder in the queue.
type Due struct {
	RemindAt  time.Time
	UserID    int64
	MessageID int64
}

// Store keeps saved messages and the reminder queue (migration 080).
type Store interface {
	List(ctx context.Context, userID int64) ([]Item, error)
	Get(ctx context.Context, userID, messageID int64) (*Item, error)
	// Put enforces the account limit for new entries and writes the item whole, with its place in the reminder queue when it has a reminder
	// that has not gone off.
	Put(ctx context.Context, it *Item) error
	Delete(ctx context.Context, userID, messageID int64) error
	// ListDue is the queue of one hour (bucketOf), up to now.
	ListDue(ctx context.Context, bucket string, now time.Time) ([]Due, error)
	DropDue(ctx context.Context, d Due) error
	// Fire marks a reminder as gone off if it is still the one the item has. Exactly one
	// caller gets true.
	Fire(ctx context.Context, d Due, at time.Time) (bool, error)
	// PurgeUser deletes everything the account saved.
	PurgeUser(ctx context.Context, userID int64) error
}

// bucketOf is the queue partition a reminder falls in.
func bucketOf(t time.Time) string { return t.UTC().Format("2006-01-02T15") }

type scyllaStore struct{ session gocqlx.Session }

// NewStore is the ScyllaDB store.
func NewStore(session gocqlx.Session) Store { return &scyllaStore{session: session} }

const itemColumns = "user_id, message_id, room_id, saved_at, remind_at, reminded_at"

func (s *scyllaStore) List(ctx context.Context, userID int64) ([]Item, error) {
	iter := s.session.Session.Query("SELECT "+itemColumns+" FROM saved_messages WHERE user_id = ?", userID).WithContext(ctx).Iter()
	var out []Item
	for {
		var it Item
		if !iter.Scan(&it.UserID, &it.MessageID, &it.RoomID, &it.SavedAt, &it.RemindAt, &it.RemindedAt) {
			break
		}
		out = append(out, it)
	}
	return out, iter.Close()
}

func (s *scyllaStore) Get(ctx context.Context, userID, messageID int64) (*Item, error) {
	var it Item
	err := s.session.Session.Query("SELECT "+itemColumns+" FROM saved_messages WHERE user_id = ? AND message_id = ?", userID, messageID).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&it.UserID, &it.MessageID, &it.RoomID, &it.SavedAt, &it.RemindAt, &it.RemindedAt)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (s *scyllaStore) Put(ctx context.Context, it *Item) error {
	ctx, release, err := cluster.BeginListWrite(ctx, s.session, "saved:"+strconv.FormatInt(it.UserID, 10))
	if err != nil {
		return err
	}
	defer release()
	var count int
	if err := s.session.Session.Query("SELECT count(*) FROM saved_messages WHERE user_id = ?", it.UserID).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&count); err != nil {
		return err
	}
	if count >= MaxItems {
		// Changing an existing reminder does not take another slot.
		var id int64
		err := s.session.Session.Query("SELECT message_id FROM saved_messages WHERE user_id = ? AND message_id = ?", it.UserID, it.MessageID).
			WithContext(ctx).Consistency(gocql.Quorum).Scan(&id)
		if errors.Is(err, gocql.ErrNotFound) {
			return ErrFull
		}
		if err != nil {
			return err
		}
	}
	// The queue first: a row there without its item is dropped when due, an item whose
	// reminder was never queued would stay silent.
	if it.RemindAt != nil && it.RemindedAt == nil {
		ttl := int((time.Until(*it.RemindAt) + 2*catchUp) / time.Second)
		if err := s.session.Session.Query("INSERT INTO saved_message_reminders (bucket, remind_at, user_id, message_id) VALUES (?, ?, ?, ?) USING TTL ?",
			bucketOf(*it.RemindAt), *it.RemindAt, it.UserID, it.MessageID, ttl).WithContext(ctx).Exec(); err != nil {
			return err
		}
	}
	return s.session.Session.Query("INSERT INTO saved_messages ("+itemColumns+") VALUES (?, ?, ?, ?, ?, ?)",
		it.UserID, it.MessageID, it.RoomID, it.SavedAt, it.RemindAt, it.RemindedAt).WithContext(ctx).Consistency(gocql.Quorum).Exec()
}

func (s *scyllaStore) Delete(ctx context.Context, userID, messageID int64) error {
	return s.session.Session.Query("DELETE FROM saved_messages WHERE user_id = ? AND message_id = ?", userID, messageID).WithContext(ctx).Exec()
}

func (s *scyllaStore) ListDue(ctx context.Context, bucket string, now time.Time) ([]Due, error) {
	iter := s.session.Session.Query("SELECT remind_at, user_id, message_id FROM saved_message_reminders WHERE bucket = ? AND remind_at <= ?", bucket, now.UTC()).
		WithContext(ctx).Iter()
	var out []Due
	var d Due
	for iter.Scan(&d.RemindAt, &d.UserID, &d.MessageID) {
		out = append(out, d)
	}
	return out, iter.Close()
}

func (s *scyllaStore) DropDue(ctx context.Context, d Due) error {
	return s.session.Session.Query("DELETE FROM saved_message_reminders WHERE bucket = ? AND remind_at = ? AND user_id = ? AND message_id = ?",
		bucketOf(d.RemindAt), d.RemindAt, d.UserID, d.MessageID).WithContext(ctx).Exec()
}

func (s *scyllaStore) Fire(ctx context.Context, d Due, at time.Time) (bool, error) {
	// Conditional, so it also never recreates an item removed meanwhile.
	return s.session.Session.Query("UPDATE saved_messages SET reminded_at = ? WHERE user_id = ? AND message_id = ? IF remind_at = ? AND reminded_at = null",
		at, d.UserID, d.MessageID, d.RemindAt).WithContext(ctx).MapScanCAS(map[string]interface{}{})
}

func (s *scyllaStore) PurgeUser(ctx context.Context, userID int64) error {
	items, err := s.List(ctx, userID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it.RemindAt != nil && it.RemindedAt == nil {
			if err := s.DropDue(ctx, Due{RemindAt: *it.RemindAt, UserID: userID, MessageID: it.MessageID}); err != nil {
				return err
			}
		}
	}
	return s.session.Session.Query("DELETE FROM saved_messages WHERE user_id = ?", userID).WithContext(ctx).Exec()
}
