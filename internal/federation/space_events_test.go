package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/StrafeChat/equinox/internal/id"
	"net/http"
	"net/http/httptest"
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

func (r *snapshotEventStore) WithMirrorEvent(ctx context.Context, spaceID, eventID int64, write func(context.Context, *spaces.SpaceEvent, *spaces.MirrorEventAbsence) error) error {
	e, err := r.GetEvent(ctx, spaceID, eventID)
	if err != nil {
		return err
	}
	return write(ctx, e, nil)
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

// A receiver with no previous event row. Check the real JSON relay and its
// authenticated-origin gate without requiring a second running instance.
type absentEventStore struct {
	spaces.Repository
	spaces.EventStore
	mark  *spaces.MirrorEventAbsence
	drops int
}

func (r *absentEventStore) WithMirrorEvent(ctx context.Context, _, _ int64, write func(context.Context, *spaces.SpaceEvent, *spaces.MirrorEventAbsence) error) error {
	return write(ctx, nil, r.mark)
}

func (r *absentEventStore) SetMirrorEventAbsence(_ context.Context, _, _ int64, mark *spaces.MirrorEventAbsence) error {
	r.mark = mark
	return nil
}

func (r *absentEventStore) DeleteEventAnswers(context.Context, int64, int64) error { return nil }

func (r *absentEventStore) HideMirrorEvent(context.Context, int64, int64) error {
	r.drops++
	return nil
}

func TestMirrorDeleteRelayBeforeCreate(t *testing.T) {
	s, _ := mirrorWireFixture()
	r := &absentEventStore{}
	s.spaceSvc = spaces.NewService(r, nil, nil, nil, nil)
	h := &Handler{svc: s}
	app := fiber.New()
	peer := "another.example"
	app.Post("/spaces/events", func(c fiber.Ctx) error { c.Locals(localsKeyDomain, peer); return h.SpaceEvents(c) })
	at := time.Now().UTC().Truncate(time.Millisecond)
	msg := SpaceEventEvent{Space: SpaceRef{OriginDomain: "a.example", OriginSpaceID: id.Format(rpSpace)}, Action: "delete", Terminal: true, Event: SpaceEventWire{ID: "7", UpdatedAt: at}}
	send := func(want int) {
		t.Helper()
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		res, err := app.Test(httptest.NewRequest(http.MethodPost, "/spaces/events", bytes.NewReader(raw)))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("HTTP %s: %d want %d", msg.Action, res.StatusCode, want)
		}
	}
	send(http.StatusForbidden)
	if r.mark != nil || r.drops != 0 {
		t.Fatal("a different peer changed local state")
	}
	peer = "a.example"
	send(http.StatusNoContent)
	if r.mark == nil || !r.mark.Final || !r.mark.Revision.Equal(at) {
		t.Fatalf("missing terminal marker: %+v", r.mark)
	}
	msg.Action, msg.Terminal = "upsert", false
	msg.Event.Title, msg.Event.Location = "Old event", "Park"
	msg.Event.StartAt, msg.Event.EndAt = at.Add(time.Hour), at.Add(2*time.Hour)
	send(http.StatusNoContent) // must acknowledge a duplicate without inserting it
}
