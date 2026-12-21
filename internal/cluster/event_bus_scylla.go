package cluster

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

const (
	eventBusBucketSeconds = 60
	eventBusTTLSeconds    = 300
)

var scyllaEventBusAuthority atomic.Pointer[ScyllaEventBus]

// SetScyllaEventBusAuthority enables the durable Scylla cross-region gateway event bus
// (migration 075) so independent regional Redis deployments exchange gateway events.
func SetScyllaEventBusAuthority(session gocqlx.Session) {
	scyllaEventBusAuthority.Store(NewScyllaEventBus(session))
}

// ClearScyllaEventBusAuthority disables the global Scylla event bus (tests).
func ClearScyllaEventBusAuthority() {
	scyllaEventBusAuthority.Store(nil)
}

// ScyllaEventBusAuthority returns the active Scylla event bus, if enabled.
func ScyllaEventBusAuthority() *ScyllaEventBus {
	return scyllaEventBusAuthority.Load()
}

// GatewayBusEvent is one durable cross-region gateway event row.
type GatewayBusEvent struct {
	Bucket       int64
	EventID      gocql.UUID
	Channel      string
	Payload      []byte
	OriginRegion string
}

// ScyllaEventBus appends gateway envelopes to time-bucketed Scylla partitions and
// lets regional Stargate gateways tail remote-region events without a shared Redis.
type ScyllaEventBus struct {
	session gocqlx.Session
	now     func() time.Time
}

// NewScyllaEventBus creates a Scylla-backed cross-region gateway event bus.
func NewScyllaEventBus(session gocqlx.Session) *ScyllaEventBus {
	return &ScyllaEventBus{session: session}
}

func (b *ScyllaEventBus) nowUTC() time.Time {
	if b.now != nil {
		return b.now().UTC()
	}
	return time.Now().UTC()
}

// EventBusBucket returns the 1-minute time bucket for t.
func EventBusBucket(t time.Time) int64 {
	return t.UTC().Unix() / eventBusBucketSeconds
}

// Publish appends one gateway envelope to the current time bucket at QUORUM with TTL.
func (b *ScyllaEventBus) Publish(ctx context.Context, channel string, payload []byte, originRegion string) (gocql.UUID, error) {
	now := b.nowUTC()
	bucket := EventBusBucket(now)
	var evID gocql.UUID
	if b.now != nil {
		evID = gocql.UUIDFromTime(now)
	} else {
		evID = gocql.TimeUUID()
	}
	err := b.session.Session.Query(
		"INSERT INTO regional_gateway_events (bucket, event_id, channel, payload, origin_region) VALUES (?, ?, ?, ?, ?) USING TTL ?",
		bucket, evID, channel, payload, originRegion, eventBusTTLSeconds,
	).WithContext(ctx).Consistency(gocql.Quorum).Exec()
	if err != nil {
		return gocql.UUID{}, err
	}
	return evID, nil
}

// Poll returns all events in bucket with event_id > after, ordered ascending by event_id.
func (b *ScyllaEventBus) Poll(ctx context.Context, bucket int64, after gocql.UUID) ([]GatewayBusEvent, error) {
	var iter *gocql.Iter
	if after == (gocql.UUID{}) {
		iter = b.session.Session.Query(
			"SELECT event_id, channel, payload, origin_region FROM regional_gateway_events WHERE bucket = ?",
			bucket,
		).WithContext(ctx).Consistency(gocql.Quorum).Iter()
	} else {
		iter = b.session.Session.Query(
			"SELECT event_id, channel, payload, origin_region FROM regional_gateway_events WHERE bucket = ? AND event_id > ?",
			bucket, after,
		).WithContext(ctx).Consistency(gocql.Quorum).Iter()
	}

	var out []GatewayBusEvent
	var evID gocql.UUID
	var ch, origin string
	var payload []byte
	for iter.Scan(&evID, &ch, &payload, &origin) {
		out = append(out, GatewayBusEvent{
			Bucket:       bucket,
			EventID:      evID,
			Channel:      ch,
			Payload:      append([]byte(nil), payload...),
			OriginRegion: origin,
		})
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}
