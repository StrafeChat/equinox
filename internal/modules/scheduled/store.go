package scheduled

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// The states of an item.
const (
	stateScheduled = "scheduled"
	// stateSending: whoever wrote it is sending the message now. See interruptedAfter.
	stateSending = "sending"
	stateFailed  = "failed"
)

// Item is one message to be sent later.
type Item struct {
	UserID, ID, RoomID int64
	// Encrypted: the room is end-to-end encrypted, Content is readable only by the person's own
	// devices, and one of them does the sending.
	Encrypted    bool
	Content      string
	ReplyToID    *int64
	ReplyMention bool
	Attachments  []messages.Attachment
	SendAt       time.Time
	CreatedAt    time.Time
	State        string
	// StateAt is when it got into that state.
	StateAt time.Time
	// Refusal is why it failed: a refused send's answer as JSON, with its status.
	Refusal string
	// Rev changes with every write (Store.Update).
	Rev int
}

// Due is an item's place in the queue.
type Due struct {
	SendAt     time.Time
	UserID, ID int64
}

// Store keeps scheduled messages and their queue (migration 081).
type Store interface {
	List(ctx context.Context, userID int64) ([]Item, error)
	Get(ctx context.Context, userID, itemID int64) (*Item, error)
	// Create checks the account limit before queuing and storing a new item.
	Create(ctx context.Context, it *Item) error
	// Update writes the item, and queues it if it is scheduled, unless it changed since it was
	// read. Exactly one of several callers who read the same item gets true, and its item's
	// Rev is brought up to date.
	Update(ctx context.Context, it *Item) (bool, error)
	// Delete removes the item unless it changed since it was read.
	Delete(ctx context.Context, it *Item) (bool, error)
	// ListDue is the queue of one hour (bucketOf), up to now, soonest first.
	ListDue(ctx context.Context, bucket string, now time.Time) ([]Due, error)
	DropDue(ctx context.Context, d Due) error
	// PurgeUser deletes everything the account scheduled.
	PurgeUser(ctx context.Context, userID int64) error
}

// bucketOf is the queue partition a time falls in.
func bucketOf(t time.Time) string { return t.UTC().Format("2006-01-02T15") }

func (it *Item) due() Due { return Due{SendAt: it.SendAt, UserID: it.UserID, ID: it.ID} }

type scyllaStore struct{ session gocqlx.Session }

// NewStore is the ScyllaDB store.
func NewStore(session gocqlx.Session) Store { return &scyllaStore{session: session} }

const itemColumns = "user_id, id, room_id, encrypted, content, reply_to_id, reply_mention, attachments, send_at, created_at, state, state_at, refusal, rev"

func (s *scyllaStore) query(ctx context.Context, stmt string, args ...any) *gocql.Query {
	return s.session.Session.Query(stmt, args...).WithContext(ctx)
}

func scanItem(scan func(...any) error) (*Item, error) {
	var it Item
	var files string
	if err := scan(&it.UserID, &it.ID, &it.RoomID, &it.Encrypted, &it.Content, &it.ReplyToID, &it.ReplyMention, &files,
		&it.SendAt, &it.CreatedAt, &it.State, &it.StateAt, &it.Refusal, &it.Rev); err != nil {
		return nil, err
	}
	if files != "" {
		if err := json.Unmarshal([]byte(files), &it.Attachments); err != nil {
			return nil, err
		}
	}
	return &it, nil
}

func (s *scyllaStore) List(ctx context.Context, userID int64) ([]Item, error) {
	iter := s.query(ctx, "SELECT "+itemColumns+" FROM scheduled_messages WHERE user_id = ?", userID).Iter()
	var out []Item
	for sc := iter.Scanner(); sc.Next(); {
		it, err := scanItem(sc.Scan)
		if err != nil {
			_ = iter.Close()
			return nil, err
		}
		out = append(out, *it)
	}
	return out, iter.Close()
}

func (s *scyllaStore) Get(ctx context.Context, userID, itemID int64) (*Item, error) {
	it, err := scanItem(s.query(ctx, "SELECT "+itemColumns+" FROM scheduled_messages WHERE user_id = ? AND id = ?", userID, itemID).Scan)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	return it, err
}

// enqueue comes before the item is written: a row there without its item is dropped when due,
// an item that was never queued would not be sent.
func (s *scyllaStore) enqueue(ctx context.Context, it *Item) error {
	ttl := int((time.Until(it.SendAt) + 2*catchUp) / time.Second)
	return s.query(ctx, "INSERT INTO scheduled_message_queue (bucket, send_at, user_id, id) VALUES (?, ?, ?, ?) USING TTL ?",
		bucketOf(it.SendAt), it.SendAt, it.UserID, it.ID, ttl).Exec()
}

func (s *scyllaStore) Create(ctx context.Context, it *Item) error {
	ctx, release, err := cluster.BeginListWrite(ctx, s.session, "scheduled:"+strconv.FormatInt(it.UserID, 10))
	if err != nil {
		return err
	}
	defer release()
	var count int
	if err := s.query(ctx, "SELECT count(*) FROM scheduled_messages WHERE user_id = ?", it.UserID).Consistency(gocql.Quorum).Scan(&count); err != nil {
		return err
	}
	if count >= MaxItems {
		return ErrFull
	}

	if err := s.enqueue(ctx, it); err != nil {
		return err
	}
	files, err := json.Marshal(it.Attachments)
	if err != nil {
		return err
	}
	// Conditional like every later write: the two kinds must not be mixed on one row.
	applied, err := s.query(ctx, "INSERT INTO scheduled_messages ("+itemColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) IF NOT EXISTS",
		it.UserID, it.ID, it.RoomID, it.Encrypted, it.Content, it.ReplyToID, it.ReplyMention, string(files),
		it.SendAt, it.CreatedAt, it.State, it.StateAt, it.Refusal, it.Rev).Consistency(gocql.Quorum).MapScanCAS(map[string]any{})
	if err == nil && !applied {
		return ErrBusy
	}
	return err
}

func (s *scyllaStore) Update(ctx context.Context, it *Item) (bool, error) {
	if it.State == stateScheduled {
		if err := s.enqueue(ctx, it); err != nil {
			return false, err
		}
	}
	ok, err := s.query(ctx, "UPDATE scheduled_messages SET content = ?, send_at = ?, state = ?, state_at = ?, refusal = ?, rev = ? WHERE user_id = ? AND id = ? IF rev = ?",
		it.Content, it.SendAt, it.State, it.StateAt, it.Refusal, it.Rev+1, it.UserID, it.ID, it.Rev).MapScanCAS(map[string]any{})
	if ok {
		it.Rev++
	}
	return ok, err
}

func (s *scyllaStore) Delete(ctx context.Context, it *Item) (bool, error) {
	return s.query(ctx, "DELETE FROM scheduled_messages WHERE user_id = ? AND id = ? IF rev = ?", it.UserID, it.ID, it.Rev).
		MapScanCAS(map[string]any{})
}

func (s *scyllaStore) ListDue(ctx context.Context, bucket string, now time.Time) ([]Due, error) {
	iter := s.query(ctx, "SELECT send_at, user_id, id FROM scheduled_message_queue WHERE bucket = ? AND send_at <= ?", bucket, now.UTC()).Iter()
	var out []Due
	var d Due
	for iter.Scan(&d.SendAt, &d.UserID, &d.ID) {
		out = append(out, d)
	}
	return out, iter.Close()
}

func (s *scyllaStore) DropDue(ctx context.Context, d Due) error {
	return s.query(ctx, "DELETE FROM scheduled_message_queue WHERE bucket = ? AND send_at = ? AND user_id = ? AND id = ?",
		bucketOf(d.SendAt), d.SendAt, d.UserID, d.ID).Exec()
}

func (s *scyllaStore) PurgeUser(ctx context.Context, userID int64) error {
	items, err := s.List(ctx, userID)
	if err != nil {
		return err
	}
	for i := range items {
		if err := s.DropDue(ctx, items[i].due()); err != nil {
			return err
		}
		if _, err := s.query(ctx, "DELETE FROM scheduled_messages WHERE user_id = ? AND id = ? IF EXISTS", userID, items[i].ID).MapScanCAS(map[string]any{}); err != nil {
			return err
		}
	}
	return nil
}
