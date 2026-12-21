package cluster

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

func liveEventBusScylla(t *testing.T) gocqlx.Session {
	t.Helper()
	session := liveClusterScylla(t)
	if err := session.ExecStmt(`CREATE TABLE regional_gateway_events (
		bucket bigint,
		event_id timeuuid,
		channel text,
		payload blob,
		origin_region text,
		PRIMARY KEY (bucket, event_id)
	) WITH CLUSTERING ORDER BY (event_id ASC)`); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestLiveScyllaEventBusPublishAndIncrementalPoll(t *testing.T) {
	session := liveEventBusScylla(t)
	ctx := context.Background()

	base := time.Now().UTC().Truncate(time.Minute).Add(10 * time.Second)
	bus := NewScyllaEventBus(session)
	bus.now = func() time.Time { return base }

	b1 := EventBusBucket(base)
	id1, err := bus.Publish(ctx, "stargate:space:100", []byte(`{"t":"MESSAGE_CREATE","n":1}`), "dallas")
	if err != nil {
		t.Fatalf("Publish 1: %v", err)
	}
	bus.now = func() time.Time { return base.Add(2 * time.Second) }
	id2, err := bus.Publish(ctx, "stargate:user:200", []byte(`{"t":"MESSAGE_ACK","n":2}`), "germany")
	if err != nil {
		t.Fatalf("Publish 2: %v", err)
	}

	// Poll from before base gets both events in ascending TimeUUID order.
	evs, err := bus.Poll(ctx, b1, gocql.MinTimeUUID(base.Add(-time.Second)))
	if err != nil {
		t.Fatalf("Poll initial: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evs))
	}
	if evs[0].EventID != id1 || evs[0].OriginRegion != "dallas" || !bytes.Equal(evs[0].Payload, []byte(`{"t":"MESSAGE_CREATE","n":1}`)) {
		t.Fatalf("unexpected ev[0]: %+v", evs[0])
	}
	if evs[1].EventID != id2 || evs[1].OriginRegion != "germany" || evs[1].Channel != "stargate:user:200" {
		t.Fatalf("unexpected ev[1]: %+v", evs[1])
	}

	// Incremental poll after id2 returns 0 events.
	evs, err = bus.Poll(ctx, b1, id2)
	if err != nil || len(evs) != 0 {
		t.Fatalf("Poll after id2: len=%d err=%v", len(evs), err)
	}

	// Minute rollover lands in next bucket and polls cleanly.
	nextMin := base.Add(time.Minute)
	bus.now = func() time.Time { return nextMin }
	id3, err := bus.Publish(ctx, "stargate:space:100", []byte(`{"t":"MESSAGE_DELETE","n":3}`), "dallas")
	if err != nil {
		t.Fatalf("Publish 3: %v", err)
	}
	evs, err = bus.Poll(ctx, EventBusBucket(nextMin), gocql.UUID{})
	if err != nil || len(evs) != 1 || evs[0].EventID != id3 {
		t.Fatalf("Poll next bucket: evs=%+v err=%v", evs, err)
	}
}
