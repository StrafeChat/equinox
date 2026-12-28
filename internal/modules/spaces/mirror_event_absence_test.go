package spaces

import (
	"sync"
	"testing"
	"time"
)

func mirrorEdition(now time.Time, revision int) *SpaceEvent {
	return &SpaceEvent{
		SpaceID: rfSpace, ID: 7, Title: "Film night",
		StartAt: now.Add(time.Hour), EndAt: now.Add(2 * time.Hour),
		Timezone: "UTC", Location: "the park", CreatedAt: now,
		UpdatedAt: now.Add(time.Duration(revision) * time.Millisecond),
	}
}

func TestMirrorEventOrdering(t *testing.T) {
	w := newEventWorld(t)
	ctx := t.Context()
	at := w.now
	w.fed.mirrors[rfSpace] = "origin.example"
	apply := func(rev int, asked time.Time, want bool) {
		t.Helper()
		ok, err := w.svc.ApplyMirrorEventAt(ctx, mirrorEdition(at, rev), asked)
		if err != nil || ok != want {
			t.Fatalf("apply rev %d: accepted %v, error %v (want %v)", rev, ok, err, want)
		}
	}
	withdraw := func(rev int, final bool) {
		t.Helper()
		if err := w.svc.WithdrawMirrorEvent(ctx, rfSpace, 7, mirrorEdition(at, rev).UpdatedAt, final); err != nil {
			t.Fatal(err)
		}
	}
	// The withdrawal was delivered first, with no row here to delete.
	withdraw(2, false)
	apply(1, time.Time{}, false)
	apply(2, time.Time{}, false)
	if len(w.ev.events) != 0 || len(w.ev.queue) != 0 {
		t.Fatal("stale relay recreated the row or scheduled a reminder")
	}

	apply(3, time.Time{}, true) // moved to a room visible on this instance again
	w.ev.rsvps[7] = map[int64]EventRSVP{rfPlainID: {EventID: 7, SpaceID: rfSpace, UserID: rfPlainID, Status: RSVPGoing, Remind: ptr(10)}}
	withdraw(2, false) // obsolete removal cannot undo the newer move
	if _, ok := w.ev.events[7]; !ok {
		t.Fatal("old move removed newer event")
	}
	withdraw(4, false)
	if len(w.ev.events) != 0 || w.ev.rsvps[7][rfPlainID].Status != RSVPGoing {
		t.Fatal("temporary withdrawal must hide the event, not cancel the user's RSVP")
	}
	if list, err := w.svc.MyEvents(ctx, rfPlainID); err != nil || len(list) != 0 {
		t.Fatalf("hidden answer visible: %#v %v", list, err)
	}
	apply(5, time.Time{}, true)
	if list, err := w.svc.MyEvents(ctx, rfPlainID); err != nil || len(list) != 1 || list[0].Mine.Remind == nil || *list[0].Mine.Remind != 10 {
		t.Fatalf("restored RSVP lost: %#v %v", list, err)
	}

	if err := w.svc.PruneMirrorEvent(ctx, rfSpace, 7, mirrorEdition(at, 3).UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.ev.events[7]; !ok {
		t.Fatal("delayed snapshot prune removed newer row")
	}
	withdraw(5, true)
	withdraw(3, false) // delayed withdrawal must not downgrade permanent deletion
	apply(6, at.Add(time.Hour), false)
	if len(w.ev.events) != 0 || len(w.ev.rsvps[7]) != 0 {
		t.Fatal("deleted event or local answers survived")
	}
}

func TestLegacyMirrorWithdrawalRequiresFreshSnapshot(t *testing.T) {
	w := newEventWorld(t)
	at := w.now
	ctx := t.Context()
	if err := w.svc.DropMirrorEvent(ctx, rfSpace, 7); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		asked time.Time
		want  bool
	}{
		{time.Time{}, false}, // even an apparently newer relay might predate the withdrawal
		{at.Add(-time.Millisecond), false},
		{at, false}, // same clock tick is ambiguous
		{at.Add(time.Millisecond), true},
	} {
		want := tc.want
		ok, err := w.svc.ApplyMirrorEventAt(ctx, mirrorEdition(at, 1), tc.asked)
		if ok != want || err != nil {
			t.Fatalf("asked at %v: accepted %v want %v (%v)", tc.asked, ok, want, err)
		}
	}
}

func TestTerminalMirrorEventConcurrentWithCreate(t *testing.T) {
	w := newEventWorld(t)
	ctx := t.Context()
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 12)
	for i := range cap(errs) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				errs <- w.svc.WithdrawMirrorEvent(ctx, rfSpace, 7, time.Time{}, true)
			} else {
				errs <- w.svc.ApplyMirrorEvent(ctx, mirrorEdition(w.now, i))
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := w.ev.events[7]; ok || !w.ev.absences[[2]int64{rfSpace, 7}].Final {
		t.Fatal("terminal deletion lost a race with upsert")
	}
}
