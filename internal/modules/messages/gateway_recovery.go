package messages

import (
	"context"
	"errors"
	"fmt"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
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
		return session.Session.Query("UPDATE messages SET gateway_dirty = null WHERE room_id = ? AND id = ? IF gateway_dirty = ?", roomID, marker.id, marker.revision).WithContext(ctx).MapScanCAS(map[string]interface{}{})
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
