package rooms

import (
	"context"
	"time"
)

// How long a space's messages are kept (issue #92). A space sets a number of days for its rooms and a
// room can set its own; threads follow their room. Pinned messages stay, and so does everything in a
// forum: a forum's posts are its content. The deleting is done by messages/retention.go, on the
// space's origin.
const (
	// RetentionKeep on a room keeps everything, whatever its space says. 0 follows the space.
	RetentionKeep    = -1
	MaxRetentionDays = 3650
	// RetentionGrace is how long after a change nothing is deleted yet, so a mistake can be undone.
	RetentionGrace = 24 * time.Hour
)

// ValidRetention reports whether days can be set on a space, or on a room.
func ValidRetention(days int, room bool) bool {
	return (days >= 0 && days <= MaxRetentionDays) || (room && days == RetentionKeep)
}

// HasRetention: a room that can have a number of days of its own.
func HasRetention(roomType int) bool {
	return roomType == TypeSpaceText || roomType == TypeSpaceVoice
}

// Retention is a rule: the number of days messages are kept (0 for ever), and when it last changed.
type Retention struct {
	Days  int
	Since time.Time
}

// Cutoff is the moment before which messages are to be deleted; ok is false when none are.
func (r Retention) Cutoff(now time.Time) (cutoff time.Time, ok bool) {
	if r.Days <= 0 || now.Sub(r.Since) < RetentionGrace {
		return time.Time{}, false
	}
	return now.AddDate(0, 0, -r.Days), true
}

// RetentionFor is the rule for a room, given its space's and, for a thread, the room it is in.
func RetentionFor(room, parent *Room, space Retention) Retention {
	if room != nil && room.Type == TypeThread {
		room = parent
	}
	if room == nil || !HasRetention(room.Type) {
		return Retention{}
	}
	out := space
	if at := room.RetentionAt; at != nil && at.After(out.Since) {
		out.Since = *at
	}
	switch {
	case room.RetentionDays == RetentionKeep:
		out.Days = 0
	case room.RetentionDays > 0:
		out.Days = room.RetentionDays
	}
	return out
}

// RetentionProgress is how far deleting got in a room: everything up to DoneID is gone except Kept,
// the messages that were pinned.
type RetentionProgress struct {
	DoneID int64
	Kept   []int64
}

func (r *repo) UpdateRoomRetention(ctx context.Context, roomID int64, days int) error {
	now := time.Now().UTC()
	return r.session.Session.Query("UPDATE rooms SET retention_days = ?, retention_at = ?, updated_at = ? WHERE id = ?",
		days, now, now, roomID).WithContext(ctx).Exec()
}

func (r *repo) AddRetentionSpace(ctx context.Context, spaceID int64) error {
	return r.session.Session.Query("INSERT INTO retention_spaces (bucket, space_id) VALUES (0, ?)", spaceID).WithContext(ctx).Exec()
}

func (r *repo) ListRetentionSpaces(ctx context.Context) ([]int64, error) {
	iter := r.session.Session.Query("SELECT space_id FROM retention_spaces WHERE bucket = 0").WithContext(ctx).Iter()
	var out []int64
	var spaceID int64
	for iter.Scan(&spaceID) {
		out = append(out, spaceID)
	}
	return out, iter.Close()
}

func (r *repo) DropRetentionSpace(ctx context.Context, spaceID int64) error {
	if err := r.session.Session.Query("DELETE FROM retention_progress WHERE space_id = ?", spaceID).WithContext(ctx).Exec(); err != nil {
		return err
	}
	return r.session.Session.Query("DELETE FROM retention_spaces WHERE bucket = 0 AND space_id = ?", spaceID).WithContext(ctx).Exec()
}

func (r *repo) RetentionProgress(ctx context.Context, spaceID int64) (map[int64]RetentionProgress, error) {
	iter := r.session.Session.Query("SELECT room_id, done_id, kept FROM retention_progress WHERE space_id = ?", spaceID).WithContext(ctx).Iter()
	out := map[int64]RetentionProgress{}
	var roomID int64
	var p RetentionProgress
	for iter.Scan(&roomID, &p.DoneID, &p.Kept) {
		out[roomID] = p
		p = RetentionProgress{}
	}
	return out, iter.Close()
}

func (r *repo) SaveRetentionProgress(ctx context.Context, spaceID, roomID int64, p RetentionProgress) error {
	return r.session.Session.Query("INSERT INTO retention_progress (space_id, room_id, done_id, kept) VALUES (?, ?, ?, ?)",
		spaceID, roomID, p.DoneID, p.Kept).WithContext(ctx).Exec()
}

func (r *repo) DropRetentionProgress(ctx context.Context, spaceID, roomID int64) error {
	return r.session.Session.Query("DELETE FROM retention_progress WHERE space_id = ? AND room_id = ?", spaceID, roomID).WithContext(ctx).Exec()
}
