package federation

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

type snapshotEventStore struct {
	spaces.Repository
	spaces.EventStore
	list  []spaces.SpaceEvent
	seen  map[int64]bool
	reads int
}

func (r *snapshotEventStore) ListEvents(context.Context, int64) ([]spaces.SpaceEvent, error) {
	r.reads++
	return append([]spaces.SpaceEvent(nil), r.list...), nil
}

func (r *snapshotEventStore) GetEvent(_ context.Context, _, eventID int64) (*spaces.SpaceEvent, error) {
	r.seen[eventID] = true
	return &spaces.SpaceEvent{ID: eventID, UpdatedAt: time.Now()}, nil
}

func TestLargeEventSnapshot(t *testing.T) {
	ctx := t.Context()
	r := &snapshotEventStore{seen: map[int64]bool{}}
	s := &Service{users: botUsers{}, spaceSvc: spaces.NewService(r, nil, nil, nil, nil)}
	now := time.Now().UTC()
	add := func(end time.Time, repeat string) {
		r.list = append(r.list, spaces.SpaceEvent{ID: int64(len(r.list) + 1), Title: "Meet", Location: "Park", StartAt: end.Add(-time.Hour), EndAt: end, Recurrence: repeat})
	}
	for i := range maxSnapshotEvents {
		add(now.Add(time.Duration(i-maxSnapshotEvents)*time.Minute), "")
	}
	if all, complete := s.snapshotEvents(ctx, 1, "other.example"); !complete || len(all) != maxSnapshotEvents {
		t.Fatal("exactly full snapshot should still be complete")
	}
	add(now.Add(-8*24*time.Hour), spaces.RecurrenceWeekly)
	add(now.Add(time.Hour), "")
	page, complete := s.snapshotEvents(ctx, 1, "other.example")
	if complete || len(page) != maxSnapshotEvents {
		t.Errorf("origin sent %d events, complete=%v", len(page), complete)
	}
	// Older origins can send every retained event and mark the list complete.
	snap := &SpaceSnapshot{EventsComplete: true}
	for i := range r.list {
		snap.Events = append(snap.Events, s.eventWire(ctx, &r.list[i]))
	}
	for _, reply := range []*SpaceSnapshot{{Events: page, EventsComplete: complete}, snap} {
		app := syncApp(func(c fiber.Ctx) error { return c.JSON(reply) })
		mirror, _ := resyncFixture(t, app, false)
		var received SpaceSnapshot
		if _, err := mirror.client.Do(ctx, "a.example", http.MethodPost, "/spaces/sync", SpaceSyncRequest{}, &received); err != nil {
			t.Fatal(err)
		}
		r.reads = 0
		clear(r.seen)
		s.applySnapshotEvents(ctx, "a.example", 1, &received, now)
		if len(r.seen) != maxSnapshotEvents || !r.seen[maxSnapshotEvents+1] || !r.seen[maxSnapshotEvents+2] || r.seen[1] || r.reads != 0 {
			t.Errorf("mirror visited %d events, weekly=%v, upcoming=%v, oldest=%v, pruning scans=%d", len(r.seen), r.seen[maxSnapshotEvents+1], r.seen[maxSnapshotEvents+2], r.seen[1], r.reads)
		}
	}
}
