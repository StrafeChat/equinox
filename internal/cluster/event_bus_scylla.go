package cluster

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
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

	// queue is set by Start; see Send. pending counts what is queued or being written.
	queue   chan busItem
	pending atomic.Int64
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

const (
	busQueueSize    = 8192
	busBatchEvents  = 100
	busBatchBytes   = 96 << 10 // under Scylla's 128 KiB batch warning
	busWriters      = 8
	busWriteTries   = 3
	busWriteTimeout = 5 * time.Second
)

type busItem struct {
	channel, region string
	payload         []byte
}

// Start makes Send write in the background until ctx ends.
func (b *ScyllaEventBus) Start(ctx context.Context) {
	b.queue = make(chan busItem, busQueueSize)
	safego.Go("cluster-eventbus", func() { b.write(ctx) })
}

// Send publishes an envelope to the other regions without waiting for it to get there. A
// write that survives a region costs a round trip to another one, and one request can
// publish hundreds of events (a key for every device, a status for every friend and space).
// Queued events go out in order, everything waiting in one batch - a bucket is one partition.
//
// Without Start, or with the queue full, it writes before returning, and only then does it
// return the error: a caller that has to know the event is durable must not call Start.
func (b *ScyllaEventBus) Send(ctx context.Context, channel string, payload []byte, originRegion string) error {
	if b.queue != nil {
		b.pending.Add(1)
		select {
		case b.queue <- busItem{channel: channel, region: originRegion, payload: payload}:
			return nil
		default:
			b.pending.Add(-1)
		}
	}
	_, err := b.Publish(ctx, channel, payload, originRegion)
	return err
}

// Flush waits for what Send queued to be written, for a process about to stop.
func (b *ScyllaEventBus) Flush(ctx context.Context) {
	for b.pending.Load() > 0 {
		select {
		case <-ctx.Done():
			logger.Warn("cluster", "stopping with %d event(s) for other regions unsent", b.pending.Load())
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (b *ScyllaEventBus) write(ctx context.Context) {
	slots := make(chan struct{}, busWriters)
	var held *busItem // did not fit the batch before
	var last time.Time
	for {
		var first busItem
		if held != nil {
			first, held = *held, nil
		} else {
			select {
			case <-ctx.Done():
				return
			case first = <-b.queue:
			}
		}
		slots <- struct{}{} // wait first, so what arrives meanwhile joins this batch
		items, size := []busItem{first}, len(first.payload)
	fill:
		for len(items) < busBatchEvents {
			select {
			case it := <-b.queue:
				if size+len(it.payload) > busBatchBytes {
					held = &it
					break fill
				}
				items, size = append(items, it), size+len(it.payload)
			default:
				break fill
			}
		}
		// Stamped here, in order, by the one goroutine that takes them off the queue.
		// Every one gets a tick of its own (a timeuuid's is 100 ns), or their order would be
		// that of the rest of the id.
		at := b.nowUTC()
		if !at.After(last) {
			at = last.Add(100 * time.Nanosecond)
		}
		bucket := EventBusBucket(at)
		ids := make([]gocql.UUID, len(items))
		for i := range ids {
			last = at.Add(time.Duration(i) * 100 * time.Nanosecond)
			ids[i] = gocql.UUIDFromTime(last)
		}
		safego.Go("cluster-eventbus", func() {
			defer func() {
				b.pending.Add(-int64(len(items)))
				<-slots
			}()
			b.writeBatch(bucket, ids, items)
		})
	}
}

// writeBatch tries again on an error: the rows carry their ids already, so writing one twice
// is writing it once.
func (b *ScyllaEventBus) writeBatch(bucket int64, ids []gocql.UUID, items []busItem) {
	var err error
	for try := 0; try < busWriteTries; try++ {
		if try > 0 {
			time.Sleep(time.Duration(try) * 200 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), busWriteTimeout)
		batch := b.session.Session.Batch(gocql.UnloggedBatch).WithContext(ctx)
		batch.Cons = gocql.Quorum
		for i, it := range items {
			batch.Query(
				"INSERT INTO regional_gateway_events (bucket, event_id, channel, payload, origin_region) VALUES (?, ?, ?, ?, ?) USING TTL ?",
				bucket, ids[i], it.channel, it.payload, it.region, eventBusTTLSeconds,
			)
		}
		err = b.session.Session.ExecuteBatch(batch)
		cancel()
		if err == nil {
			return
		}
	}
	logger.Err("cluster", err, map[string]any{"bus": "scylla", "events": len(items)})
}

// Poll returns all events in bucket with event_id > after, ordered ascending by event_id.
func (b *ScyllaEventBus) Poll(ctx context.Context, bucket int64, after gocql.UUID) ([]GatewayBusEvent, error) {
	return b.poll(ctx, bucket, after, gocql.Quorum)
}

// PollLocal is Poll answered by this region's replica alone: no round trip to another region,
// but an event that has not reached the replica yet is not in it.
func (b *ScyllaEventBus) PollLocal(ctx context.Context, bucket int64, after gocql.UUID) ([]GatewayBusEvent, error) {
	return b.poll(ctx, bucket, after, gocql.LocalOne)
}

func (b *ScyllaEventBus) poll(ctx context.Context, bucket int64, after gocql.UUID, cl gocql.Consistency) ([]GatewayBusEvent, error) {
	var iter *gocql.Iter
	if after == (gocql.UUID{}) {
		iter = b.session.Session.Query(
			"SELECT event_id, channel, payload, origin_region FROM regional_gateway_events WHERE bucket = ?",
			bucket,
		).WithContext(ctx).Consistency(cl).Iter()
	} else {
		iter = b.session.Session.Query(
			"SELECT event_id, channel, payload, origin_region FROM regional_gateway_events WHERE bucket = ? AND event_id > ?",
			bucket, after,
		).WithContext(ctx).Consistency(cl).Iter()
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
