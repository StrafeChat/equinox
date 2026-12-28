package spaces

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/gocql/gocql"

	"github.com/StrafeChat/equinox/internal/cluster"
)

// EventStore keeps events, the answers to them and what they have coming up (migration 082).
// The repository is one; a Service whose repository is not has no events.
type EventStore interface {
	// WithEventSchedule serializes origin writes in one space. The callback
	// receives the timing fields for counting upcoming events and, for an
	// edit (eventID != 0), the current event read after taking the lease.
	WithEventSchedule(ctx context.Context, spaceID, eventID int64, write func(context.Context, []SpaceEvent, *SpaceEvent) error) error
	// WithMirrorEvent serializes changes to one mirrored event across API replicas.
	WithMirrorEvent(ctx context.Context, spaceID, eventID int64, write func(context.Context, *SpaceEvent, *MirrorEventAbsence) error) error
	SetMirrorEventAbsence(ctx context.Context, spaceID, eventID int64, mark *MirrorEventAbsence) error
	DeleteMirrorEventAbsences(ctx context.Context, spaceID int64) error
	HideMirrorEvent(ctx context.Context, spaceID, eventID int64) error
	DeleteEventAnswers(ctx context.Context, spaceID, eventID int64) error
	// WithCapacityChange checks attendance and excludes new going answers until the edit commits.
	WithCapacityChange(ctx context.Context, e *SpaceEvent, write func(context.Context) error) error
	ListEvents(ctx context.Context, spaceID int64) ([]SpaceEvent, error)
	GetEvent(ctx context.Context, spaceID, eventID int64) (*SpaceEvent, error)
	// InsertEvent adds an event unless it is there; UpdateEvent rewrites one, counts aside, and
	// is false when it is gone.
	InsertEvent(ctx context.Context, e *SpaceEvent) error
	UpdateEvent(ctx context.Context, e *SpaceEvent) (bool, error)
	// SetEventCounts writes the counts unless newer ones are there.
	SetEventCounts(ctx context.Context, spaceID, eventID int64, c RSVPCounts) error
	// DeleteEvent deletes the event and every answer to it.
	DeleteEvent(ctx context.Context, spaceID, eventID int64) error

	// PutRSVP writes or (status "") removes a person's answer and returns the counts with it.
	// Only the origin enforces capacity. Mirrors store its accepted answers.
	PutRSVP(ctx context.Context, r *EventRSVP, origin bool) (RSVPCounts, error)
	GetRSVP(ctx context.Context, spaceID, eventID, userID int64) (*EventRSVP, error)
	// ListRSVPs is up to limit answers by user id, those after the given one.
	ListRSVPs(ctx context.Context, spaceID, eventID, after int64, limit int) ([]EventRSVP, error)
	// AnsweredEvents is the (space, event) pairs a person answered, in one space or (0) all.
	AnsweredEvents(ctx context.Context, userID, spaceID int64) ([][2]int64, error)

	QueueEvent(ctx context.Context, d EventDue) error
	ListEventsDue(ctx context.Context, bucket string, now time.Time) ([]EventDue, error)
	// TakeEventDue removes a queue row; exactly one caller gets true.
	TakeEventDue(ctx context.Context, d EventDue) (bool, error)
}

// EventDue is one thing an event has coming up: Kind is minutes before the start, "end" or
// "purge".
type EventDue struct {
	At               time.Time
	SpaceID, EventID int64
	Kind             string
}

func eventBucket(t time.Time) string { return t.UTC().Format("2006-01-02T15") }

const eventColumns = "space_id, id, creator_id, title, description, start_at, end_at, timezone, recurrence, room_id, location, cover, capacity, on_discover, going_count, interested_count, declined_count, rsvp_rev, created_at, updated_at"

func (e *SpaceEvent) fields() []any {
	return []any{&e.SpaceID, &e.ID, &e.CreatorID, &e.Title, &e.Description, &e.StartAt, &e.EndAt, &e.Timezone, &e.Recurrence, &e.RoomID, &e.Location,
		&e.Cover, &e.Capacity, &e.OnDiscover, &e.Counts.Going, &e.Counts.Interested, &e.Counts.Declined, &e.Counts.Rev, &e.CreatedAt, &e.UpdatedAt}
}

func (r *repo) cql(ctx context.Context, stmt string, args ...any) *gocql.Query {
	return r.session.Session.Query(stmt, args...).WithContext(ctx)
}

func (r *repo) WithEventSchedule(ctx context.Context, spaceID, eventID int64, write func(context.Context, []SpaceEvent, *SpaceEvent) error) error {
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, "events:"+strconv.FormatInt(spaceID, 10))
	if err != nil {
		return err
	}
	defer release()
	iter := r.cql(ctx, "SELECT id, start_at, end_at, timezone, recurrence FROM space_events WHERE space_id = ?", spaceID).Consistency(gocql.Quorum).Iter()
	var list []SpaceEvent
	var e SpaceEvent
	for iter.Scan(&e.ID, &e.StartAt, &e.EndAt, &e.Timezone, &e.Recurrence) {
		list = append(list, e)
	}
	if err := iter.Close(); err != nil {
		return err
	}
	var current *SpaceEvent
	if eventID != 0 {
		current, err = scanEvent(r.eventQuery(ctx, spaceID, eventID).Consistency(gocql.Quorum))
		if err != nil {
			return err
		}
	}
	return write(ctx, list, current)
}

func (r *repo) ListEvents(ctx context.Context, spaceID int64) ([]SpaceEvent, error) {
	iter := r.cql(ctx, "SELECT "+eventColumns+" FROM space_events WHERE space_id = ?", spaceID).Iter()
	var out []SpaceEvent
	for {
		var e SpaceEvent
		if !iter.Scan(e.fields()...) {
			return out, iter.Close()
		}
		out = append(out, e)
	}
}

func (r *repo) GetEvent(ctx context.Context, spaceID, eventID int64) (*SpaceEvent, error) {
	return scanEvent(r.eventQuery(ctx, spaceID, eventID))
}

func (r *repo) eventQuery(ctx context.Context, spaceID, eventID int64) *gocql.Query {
	return r.cql(ctx, "SELECT "+eventColumns+" FROM space_events WHERE space_id = ? AND id = ?", spaceID, eventID)
}

func scanEvent(q *gocql.Query) (*SpaceEvent, error) {
	var e SpaceEvent
	err := q.Scan(e.fields()...)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// Every write to space_events is conditional, so that they are ordered with one another and
// none of them brings back an event that was deleted meanwhile.

func (r *repo) InsertEvent(ctx context.Context, e *SpaceEvent) error {
	_, err := r.cql(ctx, "INSERT INTO space_events ("+eventColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) IF NOT EXISTS",
		e.SpaceID, e.ID, e.CreatorID, e.Title, e.Description, e.StartAt, e.EndAt, e.Timezone, e.Recurrence, e.RoomID, e.Location,
		e.Cover, e.Capacity, e.OnDiscover, e.Counts.Going, e.Counts.Interested, e.Counts.Declined, e.Counts.Rev, e.CreatedAt, e.UpdatedAt).
		Consistency(gocql.Quorum).MapScanCAS(map[string]any{})
	return err
}

func (r *repo) UpdateEvent(ctx context.Context, e *SpaceEvent) (bool, error) {
	return r.cql(ctx, "UPDATE space_events SET title = ?, description = ?, start_at = ?, end_at = ?, timezone = ?, recurrence = ?, room_id = ?, location = ?, cover = ?, capacity = ?, on_discover = ?, updated_at = ? WHERE space_id = ? AND id = ? IF EXISTS",
		e.Title, e.Description, e.StartAt, e.EndAt, e.Timezone, e.Recurrence, e.RoomID, e.Location, e.Cover, e.Capacity, e.OnDiscover, e.UpdatedAt, e.SpaceID, e.ID).
		Consistency(gocql.Quorum).MapScanCAS(map[string]any{})
}

func (r *repo) SetEventCounts(ctx context.Context, spaceID, eventID int64, c RSVPCounts) error {
	_, err := r.cql(ctx, "UPDATE space_events SET going_count = ?, interested_count = ?, declined_count = ?, rsvp_rev = ? WHERE space_id = ? AND id = ? IF rsvp_rev < ?",
		c.Going, c.Interested, c.Declined, c.Rev, spaceID, eventID, c.Rev).MapScanCAS(map[string]any{})
	return err
}

func (r *repo) DeleteEvent(ctx context.Context, spaceID, eventID int64) error {
	// The event first: nobody answers it any more while the answers go.
	if err := r.HideMirrorEvent(ctx, spaceID, eventID); err != nil {
		return err
	}
	return r.DeleteEventAnswers(ctx, spaceID, eventID)
}

func (r *repo) DeleteEventAnswers(ctx context.Context, spaceID, eventID int64) error {
	for after := int64(0); ; {
		list, err := r.ListRSVPs(ctx, spaceID, eventID, after, 1000)
		if err != nil {
			return err
		}
		for _, a := range list {
			after = a.UserID
			if err := r.exec(ctx, "DELETE FROM space_event_rsvps_by_user WHERE user_id = ? AND space_id = ? AND event_id = ?", a.UserID, spaceID, eventID); err != nil {
				return err
			}
		}
		if len(list) < 1000 {
			break
		}
	}
	return r.exec(ctx, "DELETE FROM space_event_rsvps WHERE space_id = ? AND event_id = ?", spaceID, eventID)
}

// The capacity and the authoritative RSVP counts are in separate partitions.
// Only writes that can increase attendance or change the limit need this lease.
func (r *repo) capacityLease(ctx context.Context, eventID int64) (context.Context, func(), error) {
	return cluster.BeginListWrite(ctx, r.session, "event-capacity:"+strconv.FormatInt(eventID, 10))
}

func (r *repo) WithCapacityChange(ctx context.Context, e *SpaceEvent, write func(context.Context) error) error {
	ctx, release, err := r.capacityLease(ctx, e.ID)
	if err != nil {
		return err
	}
	defer release()
	if e.Capacity > 0 {
		var going int
		err := r.cql(ctx, "SELECT going_count FROM space_event_rsvps WHERE space_id = ? AND event_id = ? LIMIT 1", e.SpaceID, e.ID).Consistency(gocql.Serial).Scan(&going)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		if going > e.Capacity {
			return ErrEventFull
		}
	}
	return write(ctx)
}

func (r *repo) PutRSVP(ctx context.Context, a *EventRSVP, origin bool) (RSVPCounts, error) {
	var capacity int
	if origin && a.Status == RSVPGoing {
		var release func()
		var err error
		ctx, release, err = r.capacityLease(ctx, a.EventID)
		if err != nil {
			return RSVPCounts{}, err
		}
		defer release()
		err = r.cql(ctx, "SELECT capacity FROM space_events WHERE space_id = ? AND id = ?", a.SpaceID, a.EventID).Consistency(gocql.Quorum).Scan(&capacity)
		if errors.Is(err, gocql.ErrNotFound) {
			return RSVPCounts{}, ErrEventNotFound
		}
		if err != nil {
			return RSVPCounts{}, err
		}
	}
	const forget = "DELETE FROM space_event_rsvps_by_user WHERE user_id = ? AND space_id = ? AND event_id = ?"
	for try := 0; ; try++ {
		c, had, was, err := r.rsvpState(ctx, a.SpaceID, a.EventID, a.UserID)
		if err != nil {
			return c, err
		}
		next := c
		next.add(was, -1)
		next.add(a.Status, 1)
		next.Rev++
		if a.Status == RSVPGoing && was != RSVPGoing && capacity > 0 && next.Going > capacity {
			return c, ErrEventFull
		}
		if a.Status == "" && was == "" {
			return c, r.exec(ctx, forget, a.UserID, a.SpaceID, a.EventID)
		}
		if a.Status != "" && try == 0 {
			// Before the answer: one that this table does not name would outlive the membership.
			if err := r.exec(ctx, "INSERT INTO space_event_rsvps_by_user (user_id, space_id, event_id) VALUES (?, ?, ?)", a.UserID, a.SpaceID, a.EventID); err != nil {
				return c, err
			}
		}
		b := r.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx).DefaultTimestamp(false)
		set := "UPDATE space_event_rsvps SET going_count = ?, interested_count = ?, declined_count = ?, rev = ? WHERE space_id = ? AND event_id = ? IF rev = "
		args := []any{next.Going, next.Interested, next.Declined, next.Rev, a.SpaceID, a.EventID}
		if had {
			b.Query(set+"?", append(args, c.Rev)...)
		} else {
			b.Query(set+"null", args...)
		}
		if a.Status == "" {
			b.Query("DELETE FROM space_event_rsvps WHERE space_id = ? AND event_id = ? AND user_id = ?", a.SpaceID, a.EventID, a.UserID)
		} else {
			b.Query("INSERT INTO space_event_rsvps (space_id, event_id, user_id, status, remind_minutes, answered_at) VALUES (?, ?, ?, ?, ?, ?)",
				a.SpaceID, a.EventID, a.UserID, a.Status, a.Remind, a.AnsweredAt)
		}
		applied, iter, err := r.session.Session.MapExecuteBatchCAS(b, map[string]any{})
		if iter != nil {
			_ = iter.Close()
		}
		if err != nil {
			return c, err
		}
		if applied {
			if a.Status == "" {
				err = r.exec(ctx, forget, a.UserID, a.SpaceID, a.EventID)
			}
			return next, err
		}
		if try == 30 {
			return c, errors.New("too many people are answering this event at once")
		}
		// Someone else answered in between.
		select {
		case <-ctx.Done():
			return c, ctx.Err()
		case <-time.After(time.Duration(rand.IntN(20*(try+1))) * time.Millisecond):
		}
	}
}

// rsvpState is the counts and the person's status as the last conditional write left them; had
// is false while nobody has ever answered.
func (r *repo) rsvpState(ctx context.Context, spaceID, eventID, userID int64) (c RSVPCounts, had bool, status string, err error) {
	var rev *int
	err = r.cql(ctx, "SELECT going_count, interested_count, declined_count, rev FROM space_event_rsvps WHERE space_id = ? AND event_id = ? LIMIT 1", spaceID, eventID).
		Consistency(gocql.Serial).Scan(&c.Going, &c.Interested, &c.Declined, &rev)
	if errors.Is(err, gocql.ErrNotFound) {
		return c, false, "", nil
	}
	if err != nil {
		return c, false, "", err
	}
	if rev != nil {
		c.Rev = *rev
	}
	err = r.cql(ctx, "SELECT status FROM space_event_rsvps WHERE space_id = ? AND event_id = ? AND user_id = ?", spaceID, eventID, userID).
		Consistency(gocql.Serial).Scan(&status)
	if errors.Is(err, gocql.ErrNotFound) {
		err = nil
	}
	return c, rev != nil, status, err
}

func (r *repo) GetRSVP(ctx context.Context, spaceID, eventID, userID int64) (*EventRSVP, error) {
	a := EventRSVP{SpaceID: spaceID, EventID: eventID, UserID: userID}
	err := r.cql(ctx, "SELECT status, remind_minutes, answered_at FROM space_event_rsvps WHERE space_id = ? AND event_id = ? AND user_id = ?", spaceID, eventID, userID).
		Scan(&a.Status, &a.Remind, &a.AnsweredAt)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (r *repo) ListRSVPs(ctx context.Context, spaceID, eventID, after int64, limit int) ([]EventRSVP, error) {
	iter := r.cql(ctx, "SELECT user_id, status, remind_minutes, answered_at FROM space_event_rsvps WHERE space_id = ? AND event_id = ? AND user_id > ? LIMIT ?", spaceID, eventID, after, limit).Iter()
	var out []EventRSVP
	for {
		a := EventRSVP{SpaceID: spaceID, EventID: eventID}
		if !iter.Scan(&a.UserID, &a.Status, &a.Remind, &a.AnsweredAt) {
			return out, iter.Close()
		}
		out = append(out, a)
	}
}

func (r *repo) AnsweredEvents(ctx context.Context, userID, spaceID int64) ([][2]int64, error) {
	q := r.cql(ctx, "SELECT space_id, event_id FROM space_event_rsvps_by_user WHERE user_id = ?", userID)
	if spaceID != 0 {
		q = r.cql(ctx, "SELECT space_id, event_id FROM space_event_rsvps_by_user WHERE user_id = ? AND space_id = ?", userID, spaceID)
	}
	iter := q.Iter()
	var out [][2]int64
	var p [2]int64
	for iter.Scan(&p[0], &p[1]) {
		out = append(out, p)
	}
	return out, iter.Close()
}

func (r *repo) QueueEvent(ctx context.Context, d EventDue) error {
	ttl := int((time.Until(d.At) + 2*eventCatchUp) / time.Second)
	return r.exec(ctx, "INSERT INTO space_event_queue (bucket, at, space_id, event_id, kind) VALUES (?, ?, ?, ?, ?) USING TTL ?",
		eventBucket(d.At), d.At, d.SpaceID, d.EventID, d.Kind, ttl)
}

func (r *repo) ListEventsDue(ctx context.Context, bucket string, now time.Time) ([]EventDue, error) {
	iter := r.cql(ctx, "SELECT at, space_id, event_id, kind FROM space_event_queue WHERE bucket = ? AND at <= ?", bucket, now.UTC()).Iter()
	var out []EventDue
	var d EventDue
	for iter.Scan(&d.At, &d.SpaceID, &d.EventID, &d.Kind) {
		out = append(out, d)
	}
	return out, iter.Close()
}

func (r *repo) TakeEventDue(ctx context.Context, d EventDue) (bool, error) {
	return r.cql(ctx, "DELETE FROM space_event_queue WHERE bucket = ? AND at = ? AND space_id = ? AND event_id = ? AND kind = ? IF EXISTS",
		eventBucket(d.At), d.At, d.SpaceID, d.EventID, d.Kind).MapScanCAS(map[string]any{})
}
