package rooms

import (
	"context"
	"errors"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"time"
)

// WithMessagePreviewRecovery enables the staging canonical preview writer. Every
// process writing this instance must opt in together, after migrations 067/068.
// It also enables membership-bound monotonic private-room read cursors.
func WithMessagePreviewRecovery(enabled bool) func(*repo) {
	return func(r *repo) { r.previewRecovery = enabled }
}

// RepairMessagePreview derives a local text/PM/group PM room's newest surviving
// message using native clustering order. It never changes a person's read cursor.
// A fresh row revision on EVERY successful projection, even an unchanged pointer,
// prevents a stale repair from succeeding after another writer changed it and back.
func RepairMessagePreview(ctx context.Context, session gocqlx.Session, roomID int64) (*int64, bool, error) {
	return repairMessagePreview(ctx, session, roomID, 4096, nil)
}

func repairMessagePreview(ctx context.Context, session gocqlx.Session, roomID int64, maxRows int, afterRead func()) (*int64, bool, error) {
	for attempt := 0; attempt < 8; attempt++ {
		var roomType int
		var spaceID *int64
		var revision *gocql.UUID
		if err := session.Session.Query("SELECT type, space_id, last_message_revision FROM rooms WHERE id = ?", roomID).WithContext(ctx).Scan(&roomType, &spaceID, &revision); err != nil {
			return nil, false, err
		}

		private := (roomType == TypePM || roomType == TypeGroupPM) && spaceID == nil
		if !private && (roomType != TypeSpaceText || spaceID == nil) {
			return nil, false, nil
		}
		var mapped int64
		var err error
		if private {
			err = session.Session.Query("SELECT room_id FROM federated_rooms WHERE room_id = ?", roomID).WithContext(ctx).Scan(&mapped)
		} else {
			err = session.Session.Query("SELECT space_id FROM federated_spaces WHERE space_id = ?", *spaceID).WithContext(ctx).Scan(&mapped)
		}
		if err == nil {
			return nil, false, nil
		}
		if err != gocql.ErrNotFound {
			return nil, true, err
		}
		latest, err := latestSurvivingMessage(ctx, session, roomID, maxRows)
		if err != nil {
			return nil, true, err
		}
		if afterRead != nil {
			afterRead()
		}
		applied, err := session.Session.Query("UPDATE rooms SET last_message_id = ?, last_message_revision = ?, updated_at = ? WHERE id = ? IF last_message_revision = ? AND type = ? AND space_id = ?", latest, gocql.TimeUUID(), time.Now().UTC(), roomID, revision, roomType, spaceID).WithContext(ctx).MapScanCAS(map[string]interface{}{})
		if err != nil {
			return nil, true, err
		}
		if applied {
			return latest, true, nil
		}
	}
	return nil, true, errors.New("room preview changed repeatedly; recovery marker must be retained")
}

func latestSurvivingMessage(ctx context.Context, session gocqlx.Session, roomID int64, maxRows int) (*int64, error) {
	iter := session.Session.Query("SELECT id, deleted_at FROM messages WHERE room_id = ? LIMIT ?", roomID, maxRows+1).WithContext(ctx).PageSize(64).Iter()
	var messageID int64
	var deletedAt *time.Time
	rows := 0
	var latest *int64
	for iter.Scan(&messageID, &deletedAt) {
		rows++
		if rows > maxRows {
			break
		}
		if deletedAt == nil || deletedAt.IsZero() {
			v := messageID
			latest = &v
			break
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if rows > maxRows {
		return nil, errors.New("room preview exceeded bounded deleted-message scan")
	}
	return latest, nil
}
