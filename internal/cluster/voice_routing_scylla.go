package cluster

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

var scyllaVoiceRouterAuthority atomic.Pointer[ScyllaVoiceRouter]

// SetScyllaVoiceRoutingAuthority enables durable Scylla SERIAL placement for
// voice rooms across regional LiveKit deployments (migration 074).
func SetScyllaVoiceRoutingAuthority(session gocqlx.Session) {
	scyllaVoiceRouterAuthority.Store(NewScyllaVoiceRouter(session))
}

// ClearScyllaVoiceRoutingAuthority disables the global Scylla voice router (tests).
func ClearScyllaVoiceRoutingAuthority() {
	scyllaVoiceRouterAuthority.Store(nil)
}

// ScyllaVoiceRoutingAuthority returns the active Scylla voice router, if enabled.
func ScyllaVoiceRoutingAuthority() *ScyllaVoiceRouter {
	return scyllaVoiceRouterAuthority.Load()
}

// VoiceRoomRoute is the authoritative LiveKit region assignment for one voice room.
type VoiceRoomRoute struct {
	RoomID     int64
	Region     string
	Generation int64
	AssignedAt time.Time
	UpdatedAt  time.Time
}

// ScyllaVoiceRouter stores and updates voice-room regional placement via global
// Scylla SERIAL LWTs so all members of a room connect to the same LiveKit SFU.
type ScyllaVoiceRouter struct {
	session gocqlx.Session
	now     func() time.Time
}

// NewScyllaVoiceRouter creates a Scylla-backed voice-room routing authority.
func NewScyllaVoiceRouter(session gocqlx.Session) *ScyllaVoiceRouter {
	return &ScyllaVoiceRouter{
		session: session,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

func (r *ScyllaVoiceRouter) nowUTC() time.Time {
	if r.now != nil {
		return r.now().UTC().Truncate(time.Millisecond)
	}
	return time.Now().UTC().Truncate(time.Millisecond)
}

// Get returns the current authoritative route for roomID, or nil, nil if unassigned.
func (r *ScyllaVoiceRouter) Get(ctx context.Context, roomID int64) (*VoiceRoomRoute, error) {
	var route VoiceRoomRoute
	route.RoomID = roomID
	err := r.session.Session.Query(
		"SELECT region, generation, assigned_at, updated_at FROM voice_room_routes WHERE room_id = ?",
		roomID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(
		&route.Region, &route.Generation, &route.AssignedAt, &route.UpdatedAt,
	)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &route, nil
}

// AssignOrGet atomically places roomID in preferredRegion if no route exists yet,
// or returns the existing route if another region already placed it.
// created is true iff this call created the route.
func (r *ScyllaVoiceRouter) AssignOrGet(ctx context.Context, roomID int64, preferredRegion string) (*VoiceRoomRoute, bool, error) {
	now := r.nowUTC()
	existing := map[string]interface{}{}
	applied, err := r.session.Session.Query(
		"INSERT INTO voice_room_routes (room_id, region, generation, assigned_at, updated_at) VALUES (?, ?, 1, ?, ?) IF NOT EXISTS",
		roomID, preferredRegion, now, now,
	).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(existing)
	if err != nil {
		return nil, false, err
	}
	if applied {
		return &VoiceRoomRoute{
			RoomID:     roomID,
			Region:     preferredRegion,
			Generation: 1,
			AssignedAt: now,
			UpdatedAt:  now,
		}, true, nil
	}

	if reg, ok := existing["region"].(string); ok && reg != "" {
		route := &VoiceRoomRoute{
			RoomID: roomID,
			Region: reg,
		}
		if gen, ok := existing["generation"].(int64); ok {
			route.Generation = gen
		}
		if ts, ok := existing["assigned_at"].(time.Time); ok {
			route.AssignedAt = ts
		}
		if ts, ok := existing["updated_at"].(time.Time); ok {
			route.UpdatedAt = ts
		}
		return route, false, nil
	}

	// Defensive fallback if MapScanCAS didn't populate columns: read at SERIAL.
	route, err := r.Get(ctx, roomID)
	if err != nil {
		return nil, false, err
	}
	if route == nil {
		// Row was released concurrently between INSERT and Get; retry once.
		return r.AssignOrGet(ctx, roomID, preferredRegion)
	}
	return route, false, nil
}

// Failover reassigns roomID to newRegion iff its current generation matches expectedGen,
// incrementing generation to fence stale callers.
func (r *ScyllaVoiceRouter) Failover(ctx context.Context, roomID, expectedGen int64, newRegion string) (*VoiceRoomRoute, bool, error) {
	now := r.nowUTC()
	nextGen := expectedGen + 1
	applied, err := r.session.Session.Query(
		"UPDATE voice_room_routes SET region = ?, generation = ?, updated_at = ? WHERE room_id = ? IF generation = ?",
		newRegion, nextGen, now, roomID, expectedGen,
	).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return nil, false, err
	}
	if !applied {
		route, getErr := r.Get(ctx, roomID)
		return route, false, getErr
	}
	return &VoiceRoomRoute{
		RoomID:     roomID,
		Region:     newRegion,
		Generation: nextGen,
		UpdatedAt:  now,
	}, true, nil
}

// Release removes roomID's placement iff its current generation matches expectedGen
// (called when the room becomes empty so the next call can be placed freshly).
func (r *ScyllaVoiceRouter) Release(ctx context.Context, roomID, expectedGen int64) (bool, error) {
	applied, err := r.session.Session.Query(
		"DELETE FROM voice_room_routes WHERE room_id = ? IF generation = ?",
		roomID, expectedGen,
	).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return false, err
	}
	return applied, nil
}
