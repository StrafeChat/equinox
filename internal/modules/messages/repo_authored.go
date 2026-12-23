package messages

import (
	"context"
	"strings"

	"github.com/scylladb/gocqlx/v3"
)

// AuthoredReader reads one person's own messages out of a room, for their data export
// (internal/modules/export).
type AuthoredReader struct{ session gocqlx.Session }

func NewAuthoredReader(session gocqlx.Session) *AuthoredReader {
	return &AuthoredReader{session: session}
}

// Each calls fn with every message senderID wrote in the room, newest first, until fn returns
// false. beforeID 0 starts at the newest. Deleted, system and webhook messages are left out.
//
// Nothing indexes messages by author, so this reads the room's partition with the filter
// applied by the database: only the person's own rows cross the network.
func (r *AuthoredReader) Each(ctx context.Context, roomID, senderID, beforeID int64, fn func(*Message) bool) error {
	stmt := "SELECT " + strings.Join(messagesTable.Metadata().Columns, ", ") + " FROM messages WHERE room_id = ?"
	args := []interface{}{roomID}
	if beforeID != 0 {
		stmt += " AND id < ?"
		args = append(args, beforeID)
	}
	args = append(args, senderID)
	q := r.session.Query(stmt+" AND sender_id = ? ALLOW FILTERING", nil).WithContext(ctx).Bind(args...).PageSize(200)
	defer q.Release()
	iter := q.Iter()
	for {
		// A fresh struct per row: gocqlx leaves a column alone when it is null.
		var m Message
		if !iter.StructScan(&m) {
			break
		}
		if (m.DeletedAt != nil && !m.DeletedAt.IsZero()) || m.SystemType != "" || m.IsWebhookMessage() {
			continue
		}
		if !fn(&m) {
			break
		}
	}
	return iter.Close()
}
