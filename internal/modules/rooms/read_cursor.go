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

var errReadCursorContended = errors.New("read cursor contention limit reached")

// A fresh UUID at each private-room creation/join prevents same-timestamp rejoin ABA.
const insertPrivateReadRowStmt = "INSERT INTO rooms_by_user (user_id,room_id,last_message_id,last_read_message_id,mention_count,joined_at,mention_count_baseline,read_membership_revision,read_gateway_dirty) VALUES (?,?,?,null,0,?,null,?,null)"

// The joined timestamp and membership UUID bind the write to this membership.
// Never upsert a missing row, nor let an old in-flight ACK affect a later rejoin.
// All writers must participate; an unconditional legacy update can defeat this CAS.
func advancePrivateReadCursor(ctx context.Context, session gocqlx.Session, userID, roomID, messageID int64, afterRead func()) error {
	var membership *time.Time
	var membershipRevision *gocql.UUID
	for attempt := 0; attempt < 8; attempt++ {
		var cursor *int64
		var joined *time.Time
		var revision *gocql.UUID
		err := session.Session.Query("SELECT last_read_message_id,joined_at,read_membership_revision FROM rooms_by_user WHERE user_id = ? AND room_id = ?", userID, roomID).WithContext(ctx).Scan(&cursor, &joined, &revision)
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
		applied, err := session.Session.Query("UPDATE rooms_by_user SET last_read_message_id = ?, mention_count = 0, read_gateway_dirty = ? WHERE user_id = ? AND room_id = ? IF last_read_message_id = ? AND joined_at = ? AND read_membership_revision = ?", messageID, readGatewayRevision(ctx), userID, roomID, cursor, joined, revision).WithContext(ctx).MapScanCAS(make(map[string]interface{}))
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
