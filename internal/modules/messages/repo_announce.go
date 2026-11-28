package messages

import "context"

// SetFlags writes a message's flags (a message was published).
func (r *repo) SetFlags(ctx context.Context, roomID, msgID int64, flags int) error {
	stmt, names := messagesTable.Update("flags")
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.Bind(flags, roomID, msgID).ExecRelease()
}
