package rooms

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

type readGatewayKey struct{}

// ReadMutationReceipt owns its cursor/baseline publication marker, not push jobs.
// It never reads back a newer marker.
type ReadMutationReceipt struct {
	repository *repo
	revision   gocql.UUID
}

// HandlesMentionBaseline reports whether UpdateReadState on this receipt's repository
// already advances mention_count_baseline atomically inside the private cursor LWT
// (and leaves it untouched on partial acknowledgements).
func (r *ReadMutationReceipt) HandlesMentionBaseline() bool {
	return r != nil
}

// BeginReadMutation captures a revision before a flagged private cursor write.
// Unadapted direct repository writers leave conservative markers for recovery.
func BeginReadMutation(ctx context.Context, repository Repository, room *Room) (context.Context, *ReadMutationReceipt) {
	r, ok := repository.(*repo)
	if !ok || !r.previewRecovery || room == nil || !isPrivatePreviewRoom(room) || room.SpaceID != nil {
		return ctx, nil
	}
	revision := gocql.TimeUUID()
	return context.WithValue(ctx, readGatewayKey{}, revision), &ReadMutationReceipt{r, revision}
}
func readGatewayRevision(ctx context.Context) gocql.UUID {
	if revision, ok := ctx.Value(readGatewayKey{}).(gocql.UUID); ok {
		return revision
	}
	return gocql.TimeUUID()
}

// Complete retires only this revision after Redis accepts the normal ACK. Success
// is not a client acknowledgement. Cleanup failure must not fail a committed ACK.
func (r *ReadMutationReceipt) Complete(ctx context.Context, userID, roomID int64, publishErr error) {
	if r == nil || publishErr != nil {
		return
	}
	if _, err := clearReadGatewayMarker(ctx, r.repository.session, userID, roomID, r.revision); err != nil {
		logger.Err("rooms", err, map[string]interface{}{"operation": "read_gateway_completion"})
	}
}
func clearReadGatewayMarker(ctx context.Context, session gocqlx.Session, userID, roomID int64, revision gocql.UUID) (bool, error) {
	return session.Session.Query("UPDATE rooms_by_user SET read_gateway_dirty = null WHERE user_id = ? AND room_id = ? IF read_gateway_dirty = ?", userID, roomID, revision).WithContext(ctx).MapScanCAS(map[string]interface{}{})
}

type readGatewayMarker struct {
	userID, roomID int64
	revision       gocql.UUID
}

// ReadGatewayRecoveryPage scans one bounded native page of personal-state keys.
// No message/cursor/counter values are replayed. Each full pass must restart at
// nil: there is no permanent watermark for updates behind an earlier cursor.
// A failed page returns no cursor; repeated invalidations are safe. Exact UUID
// completion cannot erase a concurrent ACK or recreate a removed personal row.
func ReadGatewayRecoveryPage(ctx context.Context, session gocqlx.Session, cursor []byte, pageSize int, minAge time.Duration, now time.Time, invalidate func(context.Context, int64, int64) error) (next []byte, scanned, cleared int, err error) {
	if pageSize < 1 || pageSize > 256 || minAge < 0 {
		return nil, 0, 0, errors.New("invalid read recovery page bounds")
	}
	iter := session.Session.Query("SELECT user_id,room_id,read_gateway_dirty FROM rooms_by_user").WithContext(ctx).PageSize(pageSize).PageState(cursor).Iter()
	var pending []readGatewayMarker
	var userID, roomID int64
	var revision *gocql.UUID
	invalid := false
	for iter.Scan(&userID, &roomID, &revision) {
		scanned++
		if revision != nil {
			if revision.Version() != 1 {
				invalid = true
				continue
			}
			if !revision.Time().After(now.Add(-minAge)) {
				pending = append(pending, readGatewayMarker{userID, roomID, *revision})
			}
		}
	}
	next = bytes.Clone(iter.PageState())
	if err = iter.Close(); err != nil {
		return nil, scanned, 0, err
	}
	if invalid {
		return nil, scanned, 0, errors.New("unsupported read recovery revision; no markers cleared on page")
	}
	for _, marker := range pending {
		if err = invalidate(ctx, marker.userID, marker.roomID); err != nil {
			return nil, scanned, cleared, err
		}
		var applied bool
		applied, err = clearReadGatewayMarker(ctx, session, marker.userID, marker.roomID, marker.revision)
		if err != nil {
			return nil, scanned, cleared, err
		}
		if applied {
			cleared++
		}
	}
	return next, scanned, cleared, nil
}
