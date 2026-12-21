package rooms

import (
	"context"
	"errors"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// ErrReadCursorUnchanged is an internal no-op result. Callers must not clear
// mention baselines or publish a backwards ACK when another writer already won.
var ErrReadCursorUnchanged = errors.New("read cursor already at or beyond acknowledgement")

// ErrMentionBaselineUnchanged is an internal no-op result. Callers must not
// publish a stale mention reset when another writer already moved the baseline.
var ErrMentionBaselineUnchanged = errors.New("mention baseline already at or beyond target")

var errReadCursorContended = errors.New("read cursor contention limit reached")

// A fresh UUID at each private-room creation/join prevents same-timestamp rejoin ABA.
// mention_count_baseline is bound explicitly so a rejoiner starts from their current raw
// counter total instead of resurfacing pre-leave mentions.
const insertPrivateReadRowStmt = "INSERT INTO rooms_by_user (user_id,room_id,last_message_id,last_read_message_id,mention_count,joined_at,mention_count_baseline,read_membership_revision,read_gateway_dirty) VALUES (?,?,?,null,0,?,?,?,null)"

// The joined timestamp and membership UUID bind the write to this membership.
// Never upsert a missing row, nor let an old in-flight ACK affect a later rejoin.
// When targetBaseline is non-nil (caught-up ACK), mention_count_baseline advances
// monotonically in the exact same LWT as last_read_message_id and read_gateway_dirty,
// closing the crash window between cursor commit and baseline commit. When nil
// (partial ACK), mention_count_baseline is left untouched so unread mentions in
// newer messages are not swallowed.
// All writers must participate; an unconditional legacy update can defeat this CAS.
func advancePrivateReadCursor(ctx context.Context, session gocqlx.Session, userID, roomID, messageID int64, targetBaseline *int64, afterRead func()) error {
	var membership *time.Time
	var membershipRevision *gocql.UUID
	for attempt := 0; attempt < 8; attempt++ {
		var cursor *int64
		var joined *time.Time
		var revision *gocql.UUID
		var baseline *int64
		err := session.Session.Query("SELECT last_read_message_id,joined_at,read_membership_revision,mention_count_baseline FROM rooms_by_user WHERE user_id = ? AND room_id = ?", userID, roomID).WithContext(ctx).Scan(&cursor, &joined, &revision, &baseline)
		if err == gocql.ErrNotFound || (err == nil && joined == nil) {
			return ErrNotParticipant
		}
		if err != nil {
			return err
		}
		if attempt == 0 {
			membership = joined
			membershipRevision = revision
		} else if !membership.Equal(*joined) || !sameUUID(membershipRevision, revision) {
			return ErrNotParticipant
		}
		if cursor != nil && *cursor >= messageID {
			return ErrReadCursorUnchanged
		}
		if afterRead != nil {
			afterRead()
		}
		var applied bool
		if targetBaseline != nil {
			next := *targetBaseline
			if next < 0 {
				next = 0
			}
			if baseline != nil && *baseline > next {
				next = *baseline
			}
			applied, err = session.Session.Query("UPDATE rooms_by_user SET last_read_message_id = ?, mention_count = 0, mention_count_baseline = ?, read_gateway_dirty = ? WHERE user_id = ? AND room_id = ? IF last_read_message_id = ? AND joined_at = ? AND read_membership_revision = ? AND mention_count_baseline = ?", messageID, next, readGatewayRevision(ctx), userID, roomID, cursor, joined, revision, baseline).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
		} else {
			applied, err = session.Session.Query("UPDATE rooms_by_user SET last_read_message_id = ?, mention_count = 0, read_gateway_dirty = ? WHERE user_id = ? AND room_id = ? IF last_read_message_id = ? AND joined_at = ? AND read_membership_revision = ?", messageID, readGatewayRevision(ctx), userID, roomID, cursor, joined, revision).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
		}
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return errReadCursorContended
}

// advancePrivateMentionBaseline advances mention_count_baseline monotonically inside the
// existing private-room membership without ever resurrecting a deleted row or modifying
// a later rejoin, and captures read_gateway_dirty in the same LWT so an interrupted
// mention-clear notification is recoverable.
func advancePrivateMentionBaseline(ctx context.Context, session gocqlx.Session, userID, roomID, target int64, afterRead func()) error {
	var membership *time.Time
	var membershipRevision *gocql.UUID
	for attempt := 0; attempt < 8; attempt++ {
		var joined *time.Time
		var revision *gocql.UUID
		var baseline *int64
		err := session.Session.Query("SELECT joined_at,read_membership_revision,mention_count_baseline FROM rooms_by_user WHERE user_id = ? AND room_id = ?", userID, roomID).WithContext(ctx).Scan(&joined, &revision, &baseline)
		if err == gocql.ErrNotFound || (err == nil && joined == nil) {
			return ErrNotParticipant
		}
		if err != nil {
			return err
		}
		if attempt == 0 {
			membership = joined
			membershipRevision = revision
		} else if !membership.Equal(*joined) || !sameUUID(membershipRevision, revision) {
			return ErrNotParticipant
		}
		current := int64(0)
		if baseline != nil {
			current = *baseline
		}
		if target <= current {
			return ErrMentionBaselineUnchanged
		}
		if afterRead != nil {
			afterRead()
		}
		applied, err := session.Session.Query("UPDATE rooms_by_user SET mention_count_baseline = ?, read_gateway_dirty = ? WHERE user_id = ? AND room_id = ? IF mention_count_baseline = ? AND joined_at = ? AND read_membership_revision = ?", target, readGatewayRevision(ctx), userID, roomID, baseline, joined, revision).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return errReadCursorContended
}

func sameUUID(a, b *gocql.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// advanceSpaceReadCursor advances a space room's per-user read cursor monotonically,
// creating rooms_by_user with IF NOT EXISTS on first write and updating with CAS on
// subsequent writes while preserving personal notification settings. When targetBaseline
// is non-nil (caught-up ACK), mention_count_baseline advances monotonically in the same
// LWT alongside read_gateway_dirty; when nil (partial ACK), mention_count_baseline is
// left untouched so unread mentions in newer messages survive.
func advanceSpaceReadCursor(ctx context.Context, session gocqlx.Session, userID, roomID, messageID int64, targetBaseline *int64, afterRead func()) error {
	for attempt := 0; attempt < 8; attempt++ {
		var cursor *int64
		var baseline *int64
		err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline FROM rooms_by_user WHERE user_id = ? AND room_id = ?", userID, roomID).WithContext(ctx).Scan(&cursor, &baseline)
		if err != nil && err != gocql.ErrNotFound {
			return err
		}
		if err == gocql.ErrNotFound {
			if afterRead != nil {
				afterRead()
			}
			var initBaseline *int64
			if targetBaseline != nil {
				v := *targetBaseline
				if v < 0 {
					v = 0
				}
				initBaseline = &v
			}
			applied, insertErr := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,mention_count,mention_count_baseline,read_gateway_dirty) VALUES (?,?,?,0,?,?) IF NOT EXISTS", userID, roomID, messageID, initBaseline, readGatewayRevision(ctx)).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
			if insertErr != nil {
				return insertErr
			}
			if applied {
				return nil
			}
			continue
		}
		if cursor != nil && *cursor >= messageID {
			return ErrReadCursorUnchanged
		}
		if afterRead != nil {
			afterRead()
		}
		var applied bool
		if targetBaseline != nil {
			next := *targetBaseline
			if next < 0 {
				next = 0
			}
			if baseline != nil && *baseline > next {
				next = *baseline
			}
			applied, err = session.Session.Query("UPDATE rooms_by_user SET last_read_message_id = ?, mention_count = 0, mention_count_baseline = ?, read_gateway_dirty = ? WHERE user_id = ? AND room_id = ? IF last_read_message_id = ? AND mention_count_baseline = ?", messageID, next, readGatewayRevision(ctx), userID, roomID, cursor, baseline).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
		} else {
			applied, err = session.Session.Query("UPDATE rooms_by_user SET last_read_message_id = ?, mention_count = 0, read_gateway_dirty = ? WHERE user_id = ? AND room_id = ? IF last_read_message_id = ?", messageID, readGatewayRevision(ctx), userID, roomID, cursor).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
		}
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return errReadCursorContended
}

// advanceSpaceMentionBaseline advances a space room's mention_count_baseline
// monotonically, creating the personal row on first non-zero write and capturing
// read_gateway_dirty in the same LWT so interrupted mention clears are recoverable.
func advanceSpaceMentionBaseline(ctx context.Context, session gocqlx.Session, userID, roomID, target int64, afterRead func()) error {
	for attempt := 0; attempt < 8; attempt++ {
		var baseline *int64
		err := session.Session.Query("SELECT mention_count_baseline FROM rooms_by_user WHERE user_id = ? AND room_id = ?", userID, roomID).WithContext(ctx).Scan(&baseline)
		if err != nil && err != gocql.ErrNotFound {
			return err
		}
		if err == gocql.ErrNotFound {
			if target <= 0 {
				return ErrMentionBaselineUnchanged
			}
			if afterRead != nil {
				afterRead()
			}
			applied, insertErr := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id,mention_count,mention_count_baseline,read_gateway_dirty) VALUES (?,?,0,?,?) IF NOT EXISTS", userID, roomID, target, readGatewayRevision(ctx)).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
			if insertErr != nil {
				return insertErr
			}
			if applied {
				return nil
			}
			continue
		}
		current := int64(0)
		if baseline != nil {
			current = *baseline
		}
		if target <= current {
			return ErrMentionBaselineUnchanged
		}
		if afterRead != nil {
			afterRead()
		}
		applied, err := session.Session.Query("UPDATE rooms_by_user SET mention_count_baseline = ?, read_gateway_dirty = ? WHERE user_id = ? AND room_id = ? IF mention_count_baseline = ?", target, readGatewayRevision(ctx), userID, roomID, baseline).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return errReadCursorContended
}
