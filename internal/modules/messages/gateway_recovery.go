package messages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"time"
)

type gatewayMarker struct {
	id       int64
	revision gocql.UUID
}

// ReconcileGatewayRoom scans a bounded, explicitly selected room partition, including
// soft-deleted rows. No content is read or replayed. A publication error keeps every
// marker; exact-revision CAS prevents clearing a mutation concurrent with recovery.
// This is a staging/manual pass, not an automatic discovery or delivery service.
func ReconcileGatewayRoom(ctx context.Context, session gocqlx.Session, roomID int64, maxRows int, invalidate func() error) (int, error) {
	if roomID <= 0 || maxRows < 1 || maxRows > 10000 {
		return 0, errors.New("invalid bounded room recovery")
	}
	iter := session.Session.Query("SELECT id, gateway_dirty FROM messages WHERE room_id = ? LIMIT ?", roomID, maxRows+1).WithContext(ctx).Iter()
	var markers []gatewayMarker
	var messageID int64
	var revision *gocql.UUID
	rows := 0
	for iter.Scan(&messageID, &revision) {
		rows++
		if revision != nil {
			markers = append(markers, gatewayMarker{messageID, *revision})
		}
	}
	if err := iter.Close(); err != nil {
		return 0, err
	}
	if rows > maxRows {
		return 0, fmt.Errorf("room exceeds recovery scan bound %d; no markers cleared", maxRows)
	}
	return reconcileGatewayMarkers(markers, invalidate, func(marker gatewayMarker) (bool, error) {
		return clearGatewayMarker(ctx, session, roomID, marker)
	})
}

func reconcileGatewayMarkers(markers []gatewayMarker, invalidate func() error, clear func(gatewayMarker) (bool, error)) (int, error) {
	if len(markers) == 0 {
		return 0, nil
	}
	if err := invalidate(); err != nil {
		return 0, err
	}
	cleared := 0
	for _, marker := range markers {
		applied, err := clear(marker)
		if err != nil {
			return cleared, err
		}
		if applied {
			cleared++
		}
	}
	return cleared, nil
}

func clearGatewayMarker(ctx context.Context, session gocqlx.Session, roomID int64, marker gatewayMarker) (bool, error) {
	return session.Session.Query("UPDATE messages SET gateway_dirty = null WHERE room_id = ? AND id = ? IF gateway_dirty = ?", roomID, marker.id, marker.revision).WithContext(ctx).MapScanCAS(map[string]interface{}{})
}

// GatewayRecoveryPage reads one native database page, never message content. A
// cursor belongs only to this pass: every following pass MUST restart at nil so
// edits and delayed writes behind an earlier cursor can still be discovered.
// Return/advance the cursor only after every page effect has completed. A failed
// page can be retried; publication may repeat, but clearing uses exact revisions.
func GatewayRecoveryPage(ctx context.Context, session gocqlx.Session, cursor []byte, pageSize int, minAge time.Duration, now time.Time, invalidate func(context.Context, int64) error) (next []byte, scanned, cleared int, err error) {
	if pageSize < 1 || pageSize > 256 || minAge < 0 {
		return nil, 0, 0, errors.New("invalid recovery page bounds")
	}
	iter := session.Session.Query("SELECT room_id, id, gateway_dirty FROM messages").WithContext(ctx).PageSize(pageSize).PageState(cursor).Iter()
	pending := map[int64][]gatewayMarker{}
	invalidRevision := false
	var roomID, messageID int64
	var revision *gocql.UUID
	for iter.Scan(&roomID, &messageID, &revision) {
		scanned++
		if revision != nil && revision.Version() != 1 {
			invalidRevision = true
		}
		if revision != nil && revision.Version() == 1 && !revision.Time().After(now.Add(-minAge)) {
			pending[roomID] = append(pending[roomID], gatewayMarker{messageID, *revision})
		}
	}
	next = bytes.Clone(iter.PageState())
	if err = iter.Close(); err != nil {
		return nil, scanned, 0, err
	}
	if invalidRevision {
		return nil, scanned, 0, errors.New("unsupported recovery marker revision; no markers cleared on this page")
	}
	for roomID, markers := range pending {
		n, clearErr := reconcileGatewayMarkers(markers, func() error { return invalidate(ctx, roomID) }, func(marker gatewayMarker) (bool, error) { return clearGatewayMarker(ctx, session, roomID, marker) })
		cleared += n
		if clearErr != nil {
			return nil, scanned, cleared, clearErr
		}
	}
	return next, scanned, cleared, nil
}
