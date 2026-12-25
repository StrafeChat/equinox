package messages

import (
	"context"
	"strconv"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/db"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3/qb"
)

// GetByIDs returns the live (not deleted) messages among ids, in no particular order. One
// query: a room's messages share a partition.
func (r *repo) GetByIDs(ctx context.Context, roomID int64, ids []int64) ([]Message, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	stmt, names := qb.Select(messagesTable.Name()).Columns(messagesTable.Metadata().Columns...).
		Where(qb.Eq("room_id"), qb.In("id")).ToCql()
	var rows []Message
	q := r.session.Query(stmt, names).WithContext(ctx).BindMap(qb.M{"room_id": roomID, "id": ids})
	if err := q.SelectRelease(&rows); err != nil {
		return nil, err
	}
	live := rows[:0]
	for _, m := range rows {
		if m.DeletedAt == nil || m.DeletedAt.IsZero() {
			live = append(live, m)
		}
	}
	return live, nil
}

// The message flag identifies the single current pin. Older concurrent writes
// could leave other timestamps in room_pins, even after a successful unpin.
type pinState struct {
	current []Pin
	stale   []Pin
	live    map[int64]time.Time
}

// Read only the flags needed for the index and the target message. Use quorum
// so the next writer sees the previous holder's batch across regions.
func (r *repo) readPinState(ctx context.Context, roomID, target int64) (pinState, error) {
	var state pinState
	iter := r.session.Session.Query("SELECT room_id, pinned_at, message_id, pinned_by FROM room_pins WHERE room_id = ?", roomID).
		WithContext(ctx).Consistency(gocql.Quorum).Iter()
	var pins []Pin
	var p Pin
	var ids []int64
	if target != 0 {
		ids = append(ids, target)
	}
	for iter.Scan(&p.RoomID, &p.PinnedAt, &p.MessageID, &p.PinnedBy) {
		pins = append(pins, p)
		ids = append(ids, p.MessageID)
	}
	if err := iter.Close(); err != nil {
		return state, err
	}
	state.live = make(map[int64]time.Time, len(ids))
	for _, chunk := range db.Chunks(ids) {
		iter := r.session.Session.Query("SELECT id, pinned_at, deleted_at FROM messages WHERE room_id = ? AND id IN ?", roomID, chunk).
			WithContext(ctx).Consistency(gocql.Quorum).Iter()
		var mid int64
		var pinned, deleted time.Time
		for iter.Scan(&mid, &pinned, &deleted) {
			if deleted.IsZero() {
				state.live[mid] = pinned
			}
		}
		if err := iter.Close(); err != nil {
			return state, err
		}
	}
	for _, p := range pins {
		if at := state.live[p.MessageID]; !at.IsZero() && at.Equal(p.PinnedAt) {
			state.current = append(state.current, p)
		} else {
			state.stale = append(state.stale, p)
		}
	}
	return state, nil
}

// ChangePin serializes the existence check, room limit and logged batch across
// API processes. Never hold the lease while publishing events or posting notices.
func (r *repo) ChangePin(ctx context.Context, roomID, messageID, userID int64, at time.Time, remove bool) (time.Time, bool, error) {
	work, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lease := cluster.NewScyllaLease(r.session, "room-pins:"+strconv.FormatInt(roomID, 10), time.Minute)
	for delay := 10 * time.Millisecond; ; delay = min(delay*2, 250*time.Millisecond) {
		ok, err := lease.Acquire(work)
		if err != nil {
			return time.Time{}, false, err
		}
		if ok {
			break
		}
		select {
		case <-work.Done():
			return time.Time{}, false, work.Err()
		case <-time.After(delay):
		}
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		lease.Release(cleanup)
	}()
	state, err := r.readPinState(work, roomID, messageID)
	if err != nil {
		return time.Time{}, false, err
	}
	old, live := state.live[messageID]
	if !remove && !live {
		return time.Time{}, false, ErrMessageNotFound
	}
	alreadyPinned := !old.IsZero()
	changed := (remove && alreadyPinned) || (!remove && !alreadyPinned)
	if !remove && changed && len(state.current) >= MaxPinsPerRoom {
		return time.Time{}, false, ErrTooManyPins
	}
	b := r.session.Session.NewBatch(gocql.LoggedBatch).WithContext(work)
	b.SetConsistency(gocql.Quorum)
	for _, p := range state.stale {
		if changed && !remove && p.MessageID == messageID && p.PinnedAt.Equal(at.Truncate(time.Millisecond)) {
			// Reusing the key of a stale row: a tombstone in this batch
			// would win over the insert at the same timestamp.
			continue
		}
		b.Query("DELETE FROM room_pins WHERE room_id = ? AND pinned_at = ? AND message_id = ?", roomID, p.PinnedAt, p.MessageID)
	}
	if !changed {
		at = old
	} else if remove {
		at = old
		b.Query("UPDATE messages SET pinned_at = null, pinned_by = null WHERE room_id = ? AND id = ?", roomID, messageID)
		b.Query("DELETE FROM room_pins WHERE room_id = ? AND pinned_at = ? AND message_id = ?", roomID, at, messageID)
	} else {
		at = at.UTC().Truncate(time.Millisecond)
		b.Query("UPDATE messages SET pinned_at = ?, pinned_by = ? WHERE room_id = ? AND id = ?", at, userID, roomID, messageID)
		b.Query("INSERT INTO room_pins (room_id, pinned_at, message_id, pinned_by) VALUES (?, ?, ?, ?)", roomID, at, messageID, userID)
	}
	if len(b.Entries) > 0 {
		if err := r.session.Session.ExecuteBatch(b); err != nil {
			return time.Time{}, false, err
		}
	}
	return at, changed, nil
}

func (r *repo) ListPins(ctx context.Context, roomID int64, limit int) ([]Pin, error) {
	state, err := r.readPinState(ctx, roomID, 0)
	if err != nil {
		return nil, err
	}
	return state.current[:min(len(state.current), max(limit, 0))], nil
}

// SetThreadID points a message at the thread started from it (nil clears it).
func (r *repo) SetThreadID(ctx context.Context, roomID, messageID int64, threadID *int64) error {
	return r.session.Session.Query("UPDATE messages SET thread_id = ? WHERE room_id = ? AND id = ?", threadID, roomID, messageID).WithContext(ctx).Exec()
}
