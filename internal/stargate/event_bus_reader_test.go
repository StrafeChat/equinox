package stargate

import (
	"context"
	"testing"
	"time"

	"github.com/gocql/gocql"

	"github.com/StrafeChat/equinox/internal/cluster"
)

// busTable is the event table as one replica has it.
type busTable []cluster.GatewayBusEvent

func (b *busTable) add(at time.Time, payload, region string) {
	*b = append(*b, cluster.GatewayBusEvent{Bucket: cluster.EventBusBucket(at), EventID: gocql.UUIDFromTime(at), Payload: []byte(payload), OriginRegion: region})
}

func (b *busTable) get(_ context.Context, bucket int64, after gocql.UUID) ([]cluster.GatewayBusEvent, error) {
	var out []cluster.GatewayBusEvent
	for _, ev := range *b {
		if ev.Bucket == bucket && ev.EventID.Time().After(after.Time()) {
			out = append(out, ev)
		}
	}
	return out, nil
}

func TestBusReaderFindsWhatArrivesLate(t *testing.T) {
	start := time.Date(2026, 12, 23, 6, 0, 58, 0, time.UTC) // so the minute turns below
	r := &busReader{region: "us", floor: start, seen: map[gocql.UUID]time.Time{}}
	table := &busTable{}
	read := func(at time.Duration, back time.Duration) string {
		t.Helper()
		now := start.Add(at)
		evs, err := r.read(context.Background(), table.get, now, back)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, ev := range r.fresh(evs, now) {
			out += string(ev.Payload)
		}
		r.forget(now)
		return out
	}
	table.add(start.Add(-time.Second), "before", "eu")
	table.add(start.Add(100*time.Millisecond), "own", "us")
	table.add(start.Add(200*time.Millisecond), "B", "eu")
	if got := read(300*time.Millisecond, eventBusPollOverlap); got != "B" {
		t.Fatalf("got %q, want B", got)
	}
	// Made before B and the event of our own that was read already, visible only now.
	table.add(start.Add(50*time.Millisecond), "A", "eu")
	if got := read(400*time.Millisecond, eventBusPollOverlap); got != "A" {
		t.Fatalf("late event: got %q, want A", got)
	}
	// Later than a poll looks back, across the minute: the sweep's to find, once.
	table.add(start.Add(time.Second), "C", "eu")
	if got := read(10*time.Second, eventBusPollOverlap); got != "" {
		t.Fatalf("poll got %q", got)
	}
	if got := read(10*time.Second, eventBusSweepOverlap); got != "C" {
		t.Fatalf("sweep got %q, want C", got)
	}
	if got := read(11*time.Second, eventBusSweepOverlap); got != "" {
		t.Fatalf("handed out again: %q", got)
	}
	read(2*time.Minute, eventBusPollOverlap)
	if len(r.seen) != 0 {
		t.Fatalf("%d ids kept", len(r.seen))
	}
}
