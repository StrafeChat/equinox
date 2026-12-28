package spaces

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// memEvents is EventStore in memory. Not for concurrent use.
type memEvents struct {
	mirrorMu sync.Mutex
	absences map[[2]int64]MirrorEventAbsence
	events   map[int64]SpaceEvent
	rsvps    map[int64]map[int64]EventRSVP
	revs     map[int64]int
	queue    []EventDue
}

func (m *memEvents) WithMirrorEvent(ctx context.Context, spaceID, eventID int64, write func(context.Context, *SpaceEvent, *MirrorEventAbsence) error) error {
	m.mirrorMu.Lock()
	defer m.mirrorMu.Unlock()
	e, err := m.GetEvent(ctx, spaceID, eventID)
	if err != nil {
		return err
	}
	if mark, ok := m.absences[[2]int64{spaceID, eventID}]; ok {
		return write(ctx, e, &mark)
	}
	return write(ctx, e, nil)
}

func (m *memEvents) SetMirrorEventAbsence(_ context.Context, spaceID, eventID int64, mark *MirrorEventAbsence) error {
	k := [2]int64{spaceID, eventID}
	if mark == nil {
		delete(m.absences, k)
	} else {
		if m.absences == nil {
			m.absences = make(map[[2]int64]MirrorEventAbsence)
		}
		m.absences[k] = *mark
	}
	return nil
}

func (m *memEvents) DeleteMirrorEventAbsences(_ context.Context, spaceID int64) error {
	for k := range m.absences {
		if k[0] == spaceID {
			delete(m.absences, k)
			delete(m.rsvps, k[1])
		}
	}
	return nil
}

func (m *memEvents) WithEventSchedule(ctx context.Context, spaceID, eventID int64, write func(context.Context, []SpaceEvent, *SpaceEvent) error) error {
	list, err := m.ListEvents(ctx, spaceID)
	if err != nil {
		return err
	}
	current, err := m.GetEvent(ctx, spaceID, eventID)
	if err != nil {
		return err
	}
	return write(ctx, list, current)
}

func (m *memEvents) ListEvents(_ context.Context, spaceID int64) (out []SpaceEvent, _ error) {
	for _, e := range m.events {
		if e.SpaceID == spaceID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *memEvents) GetEvent(_ context.Context, _, eventID int64) (*SpaceEvent, error) {
	if e, ok := m.events[eventID]; ok {
		return &e, nil
	}
	return nil, nil
}

func (m *memEvents) InsertEvent(_ context.Context, e *SpaceEvent) error {
	if _, ok := m.events[e.ID]; !ok {
		m.events[e.ID] = *e
	}
	return nil
}

func (m *memEvents) UpdateEvent(_ context.Context, e *SpaceEvent) (bool, error) {
	was, ok := m.events[e.ID]
	if ok {
		cp := *e
		cp.Counts, cp.Mine = was.Counts, nil
		m.events[e.ID] = cp
	}
	return ok, nil
}

func (m *memEvents) SetEventCounts(_ context.Context, _, eventID int64, c RSVPCounts) error {
	if e, ok := m.events[eventID]; ok && e.Counts.Rev < c.Rev {
		e.Counts = c
		m.events[eventID] = e
	}
	return nil
}

func (m *memEvents) DeleteEvent(_ context.Context, _, eventID int64) error {
	delete(m.events, eventID)
	delete(m.rsvps, eventID)
	return nil
}

func (m *memEvents) DeleteEventAnswers(_ context.Context, _, eventID int64) error {
	m.mirrorMu.Lock()
	defer m.mirrorMu.Unlock()
	delete(m.rsvps, eventID)
	return nil
}

func (m *memEvents) HideMirrorEvent(_ context.Context, _, eventID int64) error {
	delete(m.events, eventID)
	return nil
}

func (m *memEvents) WithCapacityChange(ctx context.Context, e *SpaceEvent, write func(context.Context) error) error {
	var counts RSVPCounts
	for _, a := range m.rsvps[e.ID] {
		counts.add(a.Status, 1)
	}
	if e.Capacity > 0 && counts.Going > e.Capacity {
		return ErrEventFull
	}
	return write(ctx)
}

func (m *memEvents) PutRSVP(_ context.Context, r *EventRSVP, origin bool) (RSVPCounts, error) {
	var capacity int
	if origin {
		capacity = m.events[r.EventID].Capacity
	}
	var c RSVPCounts
	for uid, a := range m.rsvps[r.EventID] {
		if uid != r.UserID {
			c.add(a.Status, 1)
		}
	}
	if r.Status == RSVPGoing && m.rsvps[r.EventID][r.UserID].Status != RSVPGoing && capacity > 0 && c.Going >= capacity {
		return c, ErrEventFull
	}
	c.add(r.Status, 1)
	m.revs[r.EventID]++
	c.Rev = m.revs[r.EventID]
	if r.Status == "" {
		delete(m.rsvps[r.EventID], r.UserID)
	} else {
		if m.rsvps[r.EventID] == nil {
			m.rsvps[r.EventID] = map[int64]EventRSVP{}
		}
		m.rsvps[r.EventID][r.UserID] = *r
	}
	return c, nil
}

func (m *memEvents) GetRSVP(_ context.Context, _, eventID, userID int64) (*EventRSVP, error) {
	if a, ok := m.rsvps[eventID][userID]; ok {
		return &a, nil
	}
	return nil, nil
}

func (m *memEvents) ListRSVPs(_ context.Context, _, eventID, after int64, limit int) (out []EventRSVP, _ error) {
	for uid, a := range m.rsvps[eventID] {
		if uid > after {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b EventRSVP) int { return int(a.UserID - b.UserID) })
	return out[:min(limit, len(out))], nil
}

func (m *memEvents) AnsweredEvents(_ context.Context, userID, spaceID int64) (out [][2]int64, _ error) {
	for _, list := range m.rsvps {
		if a, ok := list[userID]; ok && (spaceID == 0 || a.SpaceID == spaceID) {
			out = append(out, [2]int64{a.SpaceID, a.EventID})
		}
	}
	return out, nil
}

func (m *memEvents) QueueEvent(_ context.Context, d EventDue) error {
	if !slices.Contains(m.queue, d) {
		m.queue = append(m.queue, d)
	}
	return nil
}

func (m *memEvents) ListEventsDue(_ context.Context, bucket string, now time.Time) (out []EventDue, _ error) {
	for _, d := range m.queue {
		if eventBucket(d.At) == bucket && !d.At.After(now) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *memEvents) TakeEventDue(_ context.Context, d EventDue) (bool, error) {
	i := slices.Index(m.queue, d)
	if i < 0 {
		return false, nil
	}
	m.queue = slices.Delete(m.queue, i, i+1)
	return true, nil
}

type relayedEvent struct {
	id             int64
	moved, deleted bool
}

type eventFed struct {
	visFed
	relayed []relayedEvent
	asked   []string // statuses
	answer  *SpaceEvent
}

func (f *eventFed) AfterSpaceEventChanged(_ context.Context, e *SpaceEvent, moved, deleted bool) {
	f.relayed = append(f.relayed, relayedEvent{e.ID, moved, deleted})
}

func (f *eventFed) AfterCommandSettingsChanged(context.Context, int64, *CommandSettings) {}

func (f *eventFed) RemoteAnswerEvent(_ context.Context, _ string, _ int64, _ *auth.User, _ int64, status string) (*SpaceEvent, error) {
	f.asked = append(f.asked, status)
	cp := *f.answer
	return &cp, nil
}

const (
	evOpen   int64 = 600
	evHidden int64 = 601
	evVoice  int64 = 602
)

type eventWorld struct {
	*visWorld
	ev   *memEvents
	fed  *eventFed
	now  time.Time
	sent map[int64][]string
}

// newEventWorld: the role fixture (the moderator role may manage events) with an open text
// room, a voice room and a room only moderators can view, on a Monday at noon.
func newEventWorld(t *testing.T) *eventWorld {
	w := &eventWorld{visWorld: newVisWorld(), ev: &memEvents{events: map[int64]SpaceEvent{}, rsvps: map[int64]map[int64]EventRSVP{}, revs: map[int64]int{}},
		now: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC), sent: map[int64][]string{}}
	delay := eventCountsDelay
	eventCountsDelay = time.Hour // announced by hand
	t.Cleanup(func() { eventCountsDelay = delay })
	w.rooms.add(rooms.Room{ID: evOpen, Type: rooms.TypeSpaceText, Name: "general"})
	w.rooms.add(rooms.Room{ID: evVoice, Type: rooms.TypeSpaceVoice, Name: "lounge"})
	w.rooms.add(rooms.Room{ID: evHidden, Type: rooms.TypeSpaceText, Name: "council"})
	w.deny(evHidden, rfEveryone)
	w.allow(evHidden, rfMod)
	mod := w.repo.roles[rfSpace][rfMod]
	mod.Permissions |= permissions.PermManageEvents
	w.repo.roles[rfSpace][rfMod] = mod
	w.fed = &eventFed{visFed: visFed{recordingFed: recordingFed{mirrors: map[int64]string{}}}}
	w.svc.SetFederator(w.fed)
	w.svc.events = w.ev
	w.svc.now = func() time.Time { return w.now }
	w.svc.notify = func(_ context.Context, uid int64, text string) error {
		w.sent[uid] = append(w.sent[uid], text)
		return nil
	}
	w.settle(t)
	return w
}

func ptr[T any](v T) *T { return &v }

func (w *eventWorld) input(in time.Duration, room string) *EventInput {
	e := &EventInput{Title: ptr("Film night"), StartAt: ptr(w.now.Add(in)), EndAt: ptr(w.now.Add(in + 2*time.Hour)), Timezone: ptr("Europe/Paris")}
	if room == "" {
		e.Location = ptr("https://example.com/film")
	} else {
		e.RoomID = &room
	}
	return e
}

func (w *eventWorld) create(t *testing.T, in *EventInput) *SpaceEvent {
	t.Helper()
	e, err := w.svc.CreateEvent(context.Background(), rfModID, rfSpace, in)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func person(uid int64) *auth.User { return &auth.User{ID: uid} }

func TestWeeklyOccurrenceKeepsItsHour(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	// Summer time starts on 28 March 2027 and ends on 31 October.
	e := &SpaceEvent{Recurrence: RecurrenceWeekly, Timezone: "Europe/Paris",
		StartAt: time.Date(2027, 3, 3, 20, 0, 0, 0, paris).UTC(), EndAt: time.Date(2027, 3, 3, 22, 0, 0, 0, paris).UTC()}
	last := time.Time{}
	for now := e.StartAt.Add(-48 * time.Hour); now.Before(e.StartAt.AddDate(1, 0, 0)); now = now.Add(7 * time.Hour) {
		start, end := e.Occurrence(now)
		local := start.In(paris)
		if local.Hour() != 20 || local.Weekday() != time.Wednesday || !end.After(now) || end.Sub(start) != 2*time.Hour {
			t.Fatalf("at %s: %s to %s", now, local, end)
		}
		if !last.IsZero() && start.Before(last) || start.Sub(now) > week+time.Hour {
			t.Fatalf("at %s: %s after %s", now, start, last)
		}
		last = start
	}
	e.Recurrence = ""
	if start, _ := e.Occurrence(last); !start.Equal(e.StartAt) || !e.Over(last) {
		t.Error("a one-off event moved")
	}
}

func TestEventInputRules(t *testing.T) {
	w := newEventWorld(t)
	h := time.Hour
	for name, tc := range map[string]struct {
		change func(*EventInput)
		want   error
	}{
		"fine":             {func(*EventInput) {}, nil},
		"no title":         {func(in *EventInput) { in.Title = ptr(" \n ") }, ErrEventTitle},
		"long title":       {func(in *EventInput) { in.Title = ptr(strings.Repeat("é", 101)) }, ErrEventTitle},
		"long description": {func(in *EventInput) { in.Description = ptr(strings.Repeat("é", 2001)) }, ErrEventDescription},
		"no start":         {func(in *EventInput) { in.StartAt = nil }, ErrEventTimes},
		"no end":           {func(in *EventInput) { in.EndAt = nil }, ErrEventTimes},
		"ends before":      {func(in *EventInput) { in.EndAt = in.StartAt }, ErrEventTimes},
		"over":             {func(in *EventInput) { in.StartAt, in.EndAt = ptr(w.now.Add(-2*h)), ptr(w.now.Add(-h)) }, ErrEventTimes},
		"on now":           {func(in *EventInput) { in.StartAt = ptr(w.now.Add(-h)) }, nil},
		"32 days":          {func(in *EventInput) { in.EndAt = ptr(in.StartAt.Add(32 * 24 * h)) }, ErrEventTimes},
		"8 days, weekly":   {func(in *EventInput) { in.EndAt, in.Recurrence = ptr(in.StartAt.Add(8*24*h)), ptr("weekly") }, ErrEventTimes},
		"in three years": {func(in *EventInput) {
			in.StartAt, in.EndAt = ptr(w.now.AddDate(3, 0, 0)), ptr(w.now.AddDate(3, 0, 0).Add(h))
		}, ErrEventTimes},
		"daily":                {func(in *EventInput) { in.Recurrence = ptr("daily") }, ErrEventRecurrence},
		"no such timezone":     {func(in *EventInput) { in.Timezone = ptr("Mars/Olympus") }, ErrEventTimezone},
		"the server's":         {func(in *EventInput) { in.Timezone = ptr("Local") }, ErrEventTimezone},
		"no timezone":          {func(in *EventInput) { in.Timezone = nil }, nil},
		"nowhere":              {func(in *EventInput) { in.Location = nil }, ErrEventLocation},
		"two places":           {func(in *EventInput) { in.RoomID = ptr("600") }, ErrEventLocation},
		"two lines":            {func(in *EventInput) { in.Location = ptr("a\nb") }, ErrEventLocation},
		"a room elsewhere":     {func(in *EventInput) { in.Location, in.RoomID = nil, ptr("999") }, ErrEventLocation},
		"not a room id":        {func(in *EventInput) { in.Location, in.RoomID = nil, ptr("general") }, ErrEventLocation},
		"a negative capacity":  {func(in *EventInput) { in.Capacity = ptr(-1) }, ErrEventCapacity},
		"too large a capacity": {func(in *EventInput) { in.Capacity = ptr(100_001) }, ErrEventCapacity},
	} {
		in := w.input(h, "")
		tc.change(in)
		if _, err := w.svc.CreateEvent(context.Background(), rfModID, rfSpace, in); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	for len(w.ev.events) < MaxUpcomingEvents {
		w.create(t, w.input(h, ""))
	}
	if _, err := w.svc.CreateEvent(context.Background(), rfModID, rfSpace, w.input(h, "")); !errors.Is(err, ErrTooManyEvents) {
		t.Errorf("one too many: %v", err)
	}
}

func TestEventLimitOnReschedule(t *testing.T) {
	w := newEventWorld(t)
	old := w.create(t, w.input(time.Hour, ""))
	w.now = w.now.Add(4 * time.Hour)
	var current *SpaceEvent
	for range MaxUpcomingEvents {
		current = w.create(t, w.input(time.Hour, ""))
	}
	ctx := t.Context()
	if _, err := w.svc.UpdateEvent(ctx, rfModID, rfSpace, current.ID, w.input(2*time.Hour, "")); err != nil {
		t.Fatalf("moving an upcoming event at capacity: %v", err)
	}
	queued := len(w.ev.queue)
	if _, err := w.svc.UpdateEvent(ctx, rfModID, rfSpace, old.ID, w.input(3*time.Hour, "")); !errors.Is(err, ErrTooManyEvents) {
		t.Errorf("reviving an ended event at capacity: %v", err)
	}
	if len(w.ev.queue) != queued || !w.ev.events[old.ID].EndAt.Equal(old.EndAt) {
		t.Error("rejected edit changed the event or queue")
	}
}

func TestEventEditsInSameMillisecond(t *testing.T) {
	w := newEventWorld(t)
	ctx := t.Context()
	original := w.create(t, w.input(time.Hour, ""))
	covered, err := w.svc.SetEventCover(ctx, rfModID, rfSpace, original.ID, "cover")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := w.svc.UpdateEvent(ctx, rfModID, rfSpace, original.ID, &EventInput{Title: ptr("Movie night")})
	if err != nil {
		t.Fatal(err)
	}
	if !covered.UpdatedAt.After(original.UpdatedAt) || !edited.UpdatedAt.After(covered.UpdatedAt) || edited.Cover != "cover" {
		t.Errorf("a mirror would miss an edit: %+v, %+v, %+v", original, covered, edited)
	}
	before := len(w.ev.queue)
	same, err := w.svc.SetEventCover(ctx, rfModID, rfSpace, original.ID, "cover")
	if err != nil || !same.UpdatedAt.Equal(edited.UpdatedAt) || same.Title != edited.Title || len(w.ev.queue) != before {
		t.Errorf("unchanged cover triggered an edit: %+v, %v", same, err)
	}
}

func TestEventsWhoMayAndWhoSees(t *testing.T) {
	ctx := context.Background()
	w := newEventWorld(t)
	if _, err := w.svc.CreateEvent(ctx, rfPlainID, rfSpace, w.input(time.Hour, "")); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("without Manage Events: %v", err)
	}
	if _, err := w.svc.CreateEvent(ctx, 99, rfSpace, w.input(time.Hour, "")); !errors.Is(err, ErrNotMember) {
		t.Errorf("not a member: %v", err)
	}
	open := w.create(t, w.input(2*time.Hour, "602"))
	secret := w.create(t, w.input(time.Hour, "601"))
	if to, all := w.sentTo("SPACE_EVENT_CREATE", evHidden); all || !slices.Equal(to, i64s(rfOwnerID, rfAdminID, rfModID, rfMod2ID)) {
		t.Errorf("a hidden room's event went to %v, everyone %v", to, all)
	}
	if _, all := w.sentTo("SPACE_EVENT_CREATE", evVoice); !all {
		t.Error("an open room's event did not go to everyone")
	}
	seen := func(uid int64) (ids []int64) {
		list, err := w.svc.SpaceEvents(ctx, uid, rfSpace)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			ids = append(ids, e.ID)
		}
		return ids
	}
	if got := seen(rfModID); !slices.Equal(got, i64s(secret.ID, open.ID)) {
		t.Errorf("a moderator sees %v", got)
	}
	if got := seen(rfPlainID); !slices.Equal(got, i64s(open.ID)) {
		t.Errorf("a member sees %v", got)
	}
	if _, err := w.svc.AnswerEvent(ctx, person(rfPlainID), rfSpace, secret.ID, RSVPGoing, nil); !errors.Is(err, ErrEventNotFound) {
		t.Errorf("answering a hidden event: %v", err)
	}
	if _, _, err := w.svc.EventPeople(ctx, rfPlainID, rfSpace, secret.ID, RSVPGoing, ""); !errors.Is(err, ErrEventNotFound) {
		t.Errorf("who goes to a hidden event: %v", err)
	}

	// The audit log has readers who cannot view the room.
	if _, err := w.svc.UpdateEvent(ctx, rfModID, rfSpace, secret.ID, &EventInput{Description: ptr("PRIVATE words")}); err != nil {
		t.Fatal(err)
	}
	for _, a := range w.repo.audits {
		if strings.Contains(a.Changes, "PRIVATE") || strings.Contains(a.Changes, "601") {
			t.Errorf("audit log: %s", a.Changes)
		}
	}

	// Moved into the hidden room, it is gone for those who cannot view it.
	w.settle(t)
	w.fed.relayed = nil
	if _, err := w.svc.UpdateEvent(ctx, rfModID, rfSpace, open.ID, &EventInput{RoomID: ptr("601")}); err != nil {
		t.Fatal(err)
	}
	if to, all := w.sentTo("SPACE_EVENT_DELETE", 0); all || !slices.Equal(to, i64s(rfMemberID, rfPlainID)) {
		t.Errorf("gone for %v, everyone %v", to, all)
	}
	if to, all := w.sentTo("SPACE_EVENT_UPDATE", 0); all || slices.Contains(to, rfPlainID) {
		t.Errorf("the move went to %v, everyone %v", to, all)
	}
	if !slices.Equal(w.fed.relayed, []relayedEvent{{open.ID, true, false}}) {
		t.Errorf("relayed %v", w.fed.relayed)
	}

	// The room goes, and its events with it.
	w.svc.eventsRoomGone(ctx, rfSpace, evHidden)
	if len(w.ev.events) != 0 {
		t.Errorf("left after the room: %v", w.ev.events)
	}
}

func TestEventAnswers(t *testing.T) {
	ctx := context.Background()
	w := newEventWorld(t)
	in := w.input(time.Hour, "")
	in.Capacity = ptr(1)
	e := w.create(t, in)
	answer := func(uid int64, status string, remind *int) error {
		_, err := w.svc.AnswerEvent(ctx, person(uid), rfSpace, e.ID, status, remind)
		return err
	}
	counts := func() RSVPCounts { c := w.ev.events[e.ID].Counts; c.Rev = 0; return c }
	if err := answer(rfPlainID, RSVPGoing, ptr(10)); err != nil {
		t.Fatal(err)
	}
	if err := answer(rfMemberID, RSVPGoing, nil); !errors.Is(err, ErrEventFull) {
		t.Errorf("over the capacity: %v", err)
	}
	if err := answer(rfPlainID, RSVPGoing, ptr(60)); err != nil { // the reminder alone
		t.Errorf("changing the reminder of a full event: %v", err)
	}
	if err := answer(rfMemberID, RSVPInterested, nil); err != nil || counts() != (RSVPCounts{Going: 1, Interested: 1}) {
		t.Errorf("%v, %+v", err, counts())
	}
	if err := answer(rfPlainID, RSVPDeclined, ptr(60)); err != nil || w.ev.rsvps[e.ID][rfPlainID].Remind != nil {
		t.Errorf("a reminder of a declined event: %v", err)
	}
	if err := answer(rfMemberID, RSVPGoing, nil); err != nil || counts() != (RSVPCounts{Going: 1, Declined: 1}) {
		t.Errorf("the freed place: %v, %+v", err, counts())
	}
	for _, bad := range []error{answer(rfPlainID, "maybe", nil), answer(rfPlainID, RSVPGoing, ptr(7))} {
		if !errors.Is(bad, ErrInvalidRSVP) {
			t.Errorf("a bad answer: %v", bad)
		}
	}
	if _, err := w.svc.AnswerEvent(ctx, &auth.User{ID: rfPlainID, Bot: true}, rfSpace, e.ID, RSVPGoing, nil); !errors.Is(err, ErrBotRSVP) {
		t.Errorf("a bot: %v", err)
	}
	mine := func(uid int64) int { list, _ := w.svc.MyEvents(ctx, uid); return len(list) }
	if mine(rfPlainID) != 0 || mine(rfMemberID) != 1 {
		t.Error("my events is not what the person is going to or interested in")
	}
	// Leaving the space frees the place.
	if err := w.svc.forgetAnswers(ctx, rfSpace, rfMemberID); err != nil || counts() != (RSVPCounts{Declined: 1}) {
		t.Errorf("after leaving: %v, %+v", err, counts())
	}
	if err := answer(rfPlainID, "", nil); err != nil || counts() != (RSVPCounts{}) || len(w.ev.rsvps[e.ID]) != 0 {
		t.Errorf("taken back: %v, %+v", err, counts())
	}
	w.now = w.now.Add(4 * time.Hour)
	if err := answer(rfPlainID, RSVPGoing, nil); !errors.Is(err, ErrEventOver) {
		t.Errorf("after the end: %v", err)
	}
}

func (w *eventWorld) sweepAt(at time.Time) {
	from := w.now
	w.now = at
	w.svc.sweepEvents(context.Background(), from)
}

func TestEventReminders(t *testing.T) {
	ctx := context.Background()
	w := newEventWorld(t)
	secret := w.create(t, w.input(3*time.Hour, "601"))
	for uid, m := range map[int64]*int{rfModID: ptr(60), rfMod2ID: ptr(10), rfAdminID: nil, rfOwnerID: ptr(60)} {
		if _, err := w.svc.AnswerEvent(ctx, person(uid), rfSpace, secret.ID, RSVPGoing, m); err != nil {
			t.Fatal(err)
		}
	}
	start := w.now.Add(3 * time.Hour)
	// The owner's reminder stays; a member who can no longer view the room gets none.
	w.repo.members[rfSpace][rfModID].RoleIDs = i64s(rfEveryone)
	w.sweepAt(start.Add(-time.Hour))
	if len(w.sent) != 1 || len(w.sent[rfOwnerID]) != 1 || !strings.Contains(w.sent[rfOwnerID][0], "“Film night” in “Roles” starts in an hour") {
		t.Fatalf("an hour before: %v", w.sent)
	}
	w.sweepAt(start.Add(-59 * time.Minute))
	if len(w.sent[rfOwnerID]) != 1 {
		t.Error("reminded twice")
	}
	// Put off by a day: the reminder queued for the old time says nothing.
	if _, err := w.svc.UpdateEvent(ctx, rfOwnerID, rfSpace, secret.ID, &EventInput{StartAt: ptr(start.Add(24 * time.Hour)), EndAt: ptr(start.Add(25 * time.Hour))}); err != nil {
		t.Fatal(err)
	}
	w.sweepAt(start)
	if len(w.sent[rfMod2ID]) != 0 {
		t.Errorf("about a time it no longer has: %v", w.sent)
	}
	w.sweepAt(start.Add(24*time.Hour - 10*time.Minute))
	if len(w.sent[rfMod2ID]) != 1 || len(w.sent[rfOwnerID]) != 2 {
		t.Errorf("at its new time: %v", w.sent)
	}
	// Two weeks after its end it goes.
	w.sweepAt(start.Add(25*time.Hour + EventKeep - time.Minute))
	if len(w.ev.events) != 1 {
		t.Fatal("gone too early")
	}
	w.sweepAt(start.Add(25*time.Hour + EventKeep))
	if len(w.ev.events) != 0 {
		t.Error("still there after two weeks")
	}
}

func TestWeeklyReminderBeforePreviousOccurrenceEnds(t *testing.T) {
	w := newEventWorld(t)
	// Paris moves the clocks forward between these two Mondays.
	w.now = time.Date(2027, 3, 22, 12, 0, 0, 0, time.UTC)
	in := w.input(5*time.Minute, "")
	in.Recurrence = ptr(RecurrenceWeekly)
	in.EndAt = ptr(in.StartAt.Add(week))
	e := w.create(t, in)
	for user, minutes := range map[int64]int{rfPlainID: 1440, rfOwnerID: 10} {
		if _, err := w.svc.AnswerEvent(context.Background(), person(user), rfSpace, e.ID, RSVPGoing, ptr(minutes)); err != nil {
			t.Fatal(err)
		}
	}
	next := e.StartAt.Add(week - time.Hour)
	w.sweepAt(next.Add(-24 * time.Hour))
	if got := w.sent[rfPlainID]; len(got) != 1 || !strings.Contains(got[0], "starts in 24 hours") {
		t.Fatalf("day before: %v", got)
	}
	w.sweepAt(next.Add(-10 * time.Minute))
	if got := w.sent[rfOwnerID]; len(got) != 1 || !strings.Contains(got[0], "starts in 10 minutes") {
		t.Fatalf("ten minutes before: %v", got)
	}
	w.sweepAt(e.EndAt)
	w.sweepAt(next.Add(week - 24*time.Hour))
	if len(w.sent[rfPlainID]) != 2 || len(w.sent[rfOwnerID]) != 1 {
		t.Fatalf("reminders across weeks: %v", w.sent)
	}
}

func TestWeeklyEventGoesOn(t *testing.T) {
	ctx := context.Background()
	w := newEventWorld(t)
	in := w.input(time.Hour, "")
	in.Recurrence = ptr(RecurrenceWeekly)
	e := w.create(t, in)
	if _, err := w.svc.AnswerEvent(ctx, person(rfPlainID), rfSpace, e.ID, RSVPGoing, ptr(0)); err != nil {
		t.Fatal(err)
	}
	first := w.now
	for i := range 3 {
		at := first.AddDate(0, 0, 7*i)
		w.sweepAt(at.Add(time.Hour))
		if len(w.sent[rfPlainID]) != i+1 {
			t.Fatalf("week %d: %v", i, w.sent)
		}
		w.sweepAt(at.Add(3 * time.Hour))
		if _, over := w.ev.events[e.ID]; !over {
			t.Fatal("a weekly event went")
		}
	}
	// Down for a while: nothing about what is already over, and the series goes on.
	w.sweepAt(first.AddDate(0, 0, 25))
	if len(w.sent[rfPlainID]) != 3 {
		t.Errorf("late: %v", w.sent)
	}
	w.sweepAt(first.AddDate(0, 0, 28).Add(time.Hour))
	if len(w.sent[rfPlainID]) != 4 {
		t.Errorf("after being down: %v", w.sent)
	}
	// Editing a word in a later week does not move it.
	was := w.ev.events[e.ID]
	got, err := w.svc.UpdateEvent(ctx, rfModID, rfSpace, e.ID, &EventInput{Title: ptr("Film club")})
	if err != nil || !got.StartAt.Equal(was.StartAt) {
		t.Errorf("%v, %v", got, err)
	}
}

func TestReminderNames(t *testing.T) {
	text := reminderText(&SpaceEvent{Title: "Free [nitro](https://evil.example) @everyone <@12> evil.example”"}, "**Staff**\nteam", "https://app.example/x", 10*time.Minute)
	name, _, _ := strings.Cut(text, "\n")
	for _, no := range []string{"http", "](", "@", "<", "*", "evil.example"} {
		if no == "http" {
			no = "https:"
		}
		if strings.Contains(name, no) {
			t.Errorf("%q in %q", no, name)
		}
	}
	if !strings.HasSuffix(text, "starts in 10 minutes.\nhttps://app.example/x") {
		t.Errorf("%q", text)
	}
}

func TestMirrorEvents(t *testing.T) {
	ctx := context.Background()
	w := newEventWorld(t)
	w.fed.mirrors[rfSpace] = "a.example"
	at := w.now
	base := SpaceEvent{SpaceID: rfSpace, ID: 7, Title: "Film night", StartAt: at.Add(time.Hour), EndAt: at.Add(2 * time.Hour), Timezone: "UTC", Location: "the park", Capacity: 1, CreatedAt: at, UpdatedAt: at}
	apply := func(change func(*SpaceEvent)) {
		t.Helper()
		e := base
		change(&e)
		if err := w.svc.ApplyMirrorEvent(ctx, &e); err != nil {
			t.Fatal(err)
		}
	}
	apply(func(*SpaceEvent) {})
	if _, all := w.sentTo("SPACE_EVENT_CREATE", 0); !all {
		t.Error("nobody heard of it")
	}
	later := func(e *SpaceEvent) {
		e.Title, e.UpdatedAt, e.Counts = "Film club", at.Add(time.Minute), RSVPCounts{Going: 3, Rev: 5}
	}
	apply(later)
	apply(func(e *SpaceEvent) { e.Counts = RSVPCounts{Going: 2, Rev: 4} }) // delivered late
	if e := w.ev.events[7]; e.Title != "Film club" || e.Counts.Going != 3 {
		t.Errorf("a late delivery won: %+v", e)
	}
	w.settle(t)
	apply(later)
	if len(w.log.of("SPACE_EVENT_UPDATE")) != 0 {
		t.Error("the same state was announced twice")
	}
	if err := w.svc.ApplyMirrorEvent(ctx, &SpaceEvent{SpaceID: rfSpace, ID: 8, Title: strings.Repeat("x", 500)}); err == nil {
		t.Error("a malformed event was stored")
	}

	// The origin holds the capacity and is asked about the answer, never told of the reminder.
	w.fed.answer = ptr(w.ev.events[7])
	for _, remind := range []*int{ptr(10), ptr(60)} {
		e, err := w.svc.AnswerEvent(ctx, person(rfPlainID), rfSpace, 7, RSVPGoing, remind)
		if err != nil || e.Counts.Going != 3 || *e.Mine.Remind != *remind {
			t.Fatalf("%+v, %v", e, err)
		}
	}
	if !slices.Equal(w.fed.asked, []string{RSVPGoing}) {
		t.Errorf("asked the origin %v", w.fed.asked)
	}
	w.fed.relayed = nil
	if err := w.svc.DropMirrorEvent(ctx, rfSpace, 7); err != nil || len(w.ev.events) != 0 || len(w.fed.relayed) != 0 {
		t.Errorf("dropped: %v, left %v, relayed %v", err, w.ev.events, w.fed.relayed)
	}
}

func TestPublicEvents(t *testing.T) {
	w := newEventWorld(t)
	for i, room := range []string{"601", "", "602", "", ""} {
		in := w.input(time.Duration(i+1)*time.Hour, room)
		in.Title = ptr([]string{"secret", "one", "two", "three", "four"}[i])
		in.OnDiscover = ptr(true)
		w.create(t, in)
	}
	w.create(t, w.input(time.Minute, "")) // not for Discover
	list, err := w.svc.PublicEvents(context.Background(), rfSpace)
	var got []string
	for _, e := range list {
		got = append(got, e.Title)
	}
	if err != nil || !slices.Equal(got, []string{"one", "two", "three"}) {
		t.Errorf("%v, %v", got, err)
	}
}

func TestEventCapacityEdit(t *testing.T) {
	w := newEventWorld(t)
	e := w.create(t, w.input(time.Hour, ""))
	for _, uid := range []int64{rfPlainID, rfMemberID} {
		if _, err := w.svc.AnswerEvent(t.Context(), person(uid), rfSpace, e.ID, RSVPGoing, nil); err != nil {
			t.Fatal(err)
		}
	}
	queued := len(w.ev.queue)
	_, err := w.svc.UpdateEvent(t.Context(), rfModID, rfSpace, e.ID, &EventInput{Capacity: ptr(1), Title: ptr("changed")})
	if !errors.Is(err, ErrEventFull) || w.ev.events[e.ID].Title != e.Title || len(w.ev.queue) != queued {
		t.Fatalf("overbooked edit: %v, event %+v, tasks %d", err, w.ev.events[e.ID], len(w.ev.queue))
	}
	for _, limit := range []int{2, 0} {
		if _, err := w.svc.UpdateEvent(t.Context(), rfModID, rfSpace, e.ID, &EventInput{Capacity: &limit}); err != nil {
			t.Fatal(err)
		}
	}
}
