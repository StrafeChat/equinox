package federation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Events of a space across instances (spaces/service_events.go). They keep the origin's ids.
// The origin relays each one with POST /spaces/events, puts them in the snapshot, and does what
// a mirror's members ask of it through the event.* operations of /spaces/manage. An event in a
// room goes only to instances with someone who can view the room, as the room's messages do.
// Nobody is told which reminder a person asked for: that stays on their own instance.

// SpaceEventWire is an event as its origin describes it. Room is the origin's id.
type SpaceEventWire struct {
	ID          string    `json:"id"`
	Creator     string    `json:"creator,omitempty"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	StartAt     time.Time `json:"start_at"` // the first occurrence
	EndAt       time.Time `json:"end_at"`
	Timezone    string    `json:"timezone"`
	Recurrence  string    `json:"recurrence,omitempty"`
	Room        string    `json:"room,omitempty"`
	Location    string    `json:"location,omitempty"`
	Cover       string    `json:"cover,omitempty"`
	Capacity    int       `json:"capacity,omitempty"`
	OnDiscover  bool      `json:"on_discover,omitempty"`
	Going       int       `json:"going"`
	Interested  int       `json:"interested"`
	Declined    int       `json:"declined"`
	Rev         int       `json:"rev"` // orders two states of the counts
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// SpaceEventEvent: POST /spaces/events - a removal carries no private event
// contents. Older mirrors ignore the extra ordering fields and still delete.
type SpaceEventEvent struct {
	Space    SpaceRef       `json:"space"`
	Action   string         `json:"action"` // upsert | delete
	Event    SpaceEventWire `json:"event"`
	Terminal bool           `json:"terminal,omitempty"` // true only for a permanent origin deletion
}

type manageEvent struct {
	Event  string             `json:"event,omitempty"`
	Input  *spaces.EventInput `json:"input,omitempty"`
	Cover  string             `json:"cover,omitempty"`
	Status string             `json:"status,omitempty"`
	After  string             `json:"after,omitempty"`
}

type manageEventPeople struct {
	People []Profile `json:"people"`
	Next   string    `json:"next,omitempty"`
}

// ---- origin side ----------------------------------------------------------------------------

func (s *Service) eventWire(ctx context.Context, e *spaces.SpaceEvent) SpaceEventWire {
	w := SpaceEventWire{
		ID: id.Format(e.ID), Title: e.Title, Description: e.Description, StartAt: e.StartAt, EndAt: e.EndAt, Timezone: e.Timezone,
		Recurrence: e.Recurrence, Location: e.Location, Cover: e.Cover, Capacity: e.Capacity, OnDiscover: e.OnDiscover,
		Going: e.Counts.Going, Interested: e.Counts.Interested, Declined: e.Counts.Declined, Rev: e.Counts.Rev,
		CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
	if e.RoomID != 0 {
		w.Room = id.Format(e.RoomID)
	}
	if fid, err := s.fidOfLocal(ctx, e.CreatorID); err == nil {
		w.Creator = fid
	}
	return w
}

// eventPeers is the instances an event goes to, nil when that cannot be told.
func (s *Service) eventPeers(ctx context.Context, e *spaces.SpaceEvent) map[string]struct{} {
	if e.RoomID == 0 {
		return s.spacePeers(ctx, e.SpaceID)
	}
	return s.channelPeers(ctx, e.SpaceID, e.RoomID)
}

func (s *Service) AfterSpaceEventChanged(ctx context.Context, e *spaces.SpaceEvent, moved, deleted bool) {
	all := s.spacePeers(ctx, e.SpaceID)
	if len(all) == 0 {
		return
	}
	gone := SpaceEventEvent{Space: s.spaceRef(ctx, e.SpaceID), Action: "delete", Terminal: deleted, Event: SpaceEventWire{ID: id.Format(e.ID), UpdatedAt: e.UpdatedAt}}
	if deleted {
		// To everyone: an instance may hold it from before it lost its last viewer.
		s.fanOut(ctx, all, http.MethodPost, "/spaces/events", gone)
		return
	}
	peers := s.eventPeers(ctx, e)
	if moved {
		for d := range peers {
			delete(all, d)
		}
		s.fanOut(ctx, all, http.MethodPost, "/spaces/events", gone)
	}
	s.fanOut(ctx, peers, http.MethodPost, "/spaces/events", SpaceEventEvent{Space: gone.Space, Action: "upsert", Event: s.eventWire(ctx, e)})
}

// snapshotEvents is the events peer may have. complete is false when some were left out
// because visibility was unknown or the snapshot limit was reached.
func (s *Service) snapshotEvents(ctx context.Context, spaceID int64, peer string) (out []SpaceEventWire, complete bool) {
	list, err := s.spaceSvc.HostedEvents(ctx, spaceID)
	if err != nil {
		logger.Err("federation", err, map[string]any{"space_id": spaceID, "stage": "snapshot events"})
		return nil, false
	}
	// Order before resolving creators, but count only events this peer may see.
	if len(list) > maxSnapshotEvents {
		now := time.Now()
		sort.SliceStable(list, func(i, j int) bool {
			return eventBefore(list[i].EndAt, list[i].Recurrence, list[j].EndAt, list[j].Recurrence, now)
		})
	}
	complete = true
	rooms := map[int64]map[string]struct{}{}
	for i := range list {
		e := &list[i]
		if e.RoomID != 0 {
			peers, asked := rooms[e.RoomID]
			if !asked {
				peers = s.channelPeers(ctx, spaceID, e.RoomID)
				rooms[e.RoomID] = peers
			}
			if _, ok := peers[peer]; !ok {
				complete = complete && peers != nil
				continue
			}
		}
		if len(out) == maxSnapshotEvents {
			return out, false
		}
		out = append(out, s.eventWire(ctx, e))
	}
	return out, complete
}

// runEventOp is runSpaceOp for event.*, at the origin.
func (s *Service) runEventOp(ctx context.Context, op string, actor *auth.User, spaceID int64, params json.RawMessage) (any, error) {
	var p manageEvent
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	var eid int64
	if op != "event.create" {
		var err error
		if eid, err = id.Parse(p.Event); err != nil {
			return nil, errBadParams
		}
	}
	var e *spaces.SpaceEvent
	var err error
	switch op {
	case "event.create", "event.update":
		if p.Input == nil {
			return nil, errBadParams
		}
		if op == "event.create" {
			e, err = s.spaceSvc.CreateEvent(ctx, actor.ID, spaceID, p.Input)
		} else {
			e, err = s.spaceSvc.UpdateEvent(ctx, actor.ID, spaceID, eid, p.Input)
		}
	case "event.cover":
		url := httpURLOnly(p.Cover)
		if url == "" && p.Cover != "" {
			return nil, errBadParams
		}
		e, err = s.spaceSvc.SetEventCover(ctx, actor.ID, spaceID, eid, url)
	case "event.delete":
		return nil, s.spaceSvc.DeleteEvent(ctx, actor.ID, spaceID, eid)
	case "event.answer":
		e, err = s.spaceSvc.AnswerEvent(ctx, actor, spaceID, eid, p.Status, nil)
	case "event.people":
		people, next, err := s.spaceSvc.EventPeople(ctx, actor.ID, spaceID, eid, p.Status, p.After)
		if err != nil {
			return nil, err
		}
		out := manageEventPeople{People: make([]Profile, 0, len(people)), Next: next}
		for _, u := range people {
			out.People = append(out.People, s.ProfileOf(u))
		}
		return out, nil
	default:
		return nil, errUnknownAction
	}
	if err != nil {
		return nil, err
	}
	return s.eventWire(ctx, e), nil
}

// ---- mirror side ----------------------------------------------------------------------------

func (s *Service) eventFromWire(ctx context.Context, origin string, spaceID int64, w SpaceEventWire) (*spaces.SpaceEvent, error) {
	eid, err := id.Parse(w.ID)
	if err != nil {
		return nil, ErrInvalidFID
	}
	e := &spaces.SpaceEvent{
		SpaceID: spaceID, ID: eid, Title: w.Title, Description: w.Description, StartAt: w.StartAt, EndAt: w.EndAt, Timezone: w.Timezone,
		Recurrence: w.Recurrence, Location: w.Location, Cover: httpURLOnly(w.Cover), Capacity: w.Capacity, OnDiscover: w.OnDiscover,
		Counts:    spaces.RSVPCounts{Going: max(w.Going, 0), Interested: max(w.Interested, 0), Declined: max(w.Declined, 0), Rev: w.Rev},
		CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt,
	}
	if w.Room != "" {
		oid, err := id.Parse(w.Room)
		if err != nil {
			return nil, ErrInvalidFID
		}
		if e.RoomID, err = s.localRoomID(ctx, origin, oid, false); err != nil {
			return nil, err
		}
	}
	if w.Creator != "" {
		if uid, err := s.ResolveLocalID(ctx, w.Creator); err == nil {
			e.CreatorID = uid
		}
	}
	return e, nil
}

func (s *Service) applyEvent(ctx context.Context, origin string, spaceID int64, w SpaceEventWire, asked time.Time) (*spaces.SpaceEvent, error) {
	e, err := s.eventFromWire(ctx, origin, spaceID, w)
	if err != nil {
		return nil, err
	}
	ok, err := s.spaceSvc.ApplyMirrorEventAt(ctx, e, asked)
	if err != nil || !ok {
		return nil, err
	}
	return e, nil
}

func (s *Service) applySpaceEvent(ctx context.Context, m *SpaceMapping, body SpaceEventEvent) error {
	switch body.Action {
	case "upsert":
		_, err := s.applyEvent(ctx, m.OriginDomain, m.SpaceID, body.Event, time.Time{})
		return err
	case "delete":
		eid, err := id.Parse(body.Event.ID)
		if err != nil {
			return ErrInvalidFID
		}
		return s.spaceSvc.WithdrawMirrorEvent(ctx, m.SpaceID, eid, body.Event.UpdatedAt, body.Terminal)
	}
	return errUnknownAction
}

// A space can retain more ended events than fit in a single snapshot.
const maxSnapshotEvents = 1000

// Keep weekly series (whose wire dates describe their first occurrence)
// and ongoing or upcoming events first, then the most recently ended.
func eventBefore(endA time.Time, repeatA string, endB time.Time, repeatB string, now time.Time) bool {
	activeA := repeatA == spaces.RecurrenceWeekly || endA.After(now)
	activeB := repeatB == spaces.RecurrenceWeekly || endB.After(now)
	if activeA != activeB {
		return activeA
	}
	return !activeA && endA.After(endB)
}

// applySnapshotEvents brings a mirror's events in line with a snapshot. What the snapshot does
// not have is hidden if it was already here before asked (zero: nothing goes).
// Omission is not proof of deletion. Local answers stay hidden with the event.
func (s *Service) applySnapshotEvents(ctx context.Context, origin string, spaceID int64, snap *SpaceSnapshot, asked time.Time) {
	report := func(err error) {
		if err != nil {
			logger.Err("federation", err, map[string]any{"peer": origin, "space_id": spaceID, "stage": "apply events"})
		}
	}
	events := snap.Events
	truncated := len(events) > maxSnapshotEvents
	if truncated {
		// Older origins send all retained events. Bound the database work
		// and never infer deletions from the missing tail.
		now := time.Now()
		sort.SliceStable(events, func(i, j int) bool {
			return eventBefore(events[i].EndAt, events[i].Recurrence, events[j].EndAt, events[j].Recurrence, now)
		})
		events = events[:maxSnapshotEvents]
	}
	have := map[string]bool{}
	for _, w := range events {
		have[w.ID] = true
		_, err := s.applyEvent(ctx, origin, spaceID, w, asked)
		report(err)
	}
	if asked.IsZero() || truncated || !snap.EventsComplete {
		return
	}
	list, err := s.spaceSvc.HostedEvents(ctx, spaceID)
	report(err)
	for i := range list {
		if !have[id.Format(list[i].ID)] && list[i].UpdatedAt.Before(asked.Add(-time.Minute)) {
			report(s.spaceSvc.PruneMirrorEvent(ctx, spaceID, list[i].ID, list[i].UpdatedAt))
		}
	}
}

func (s *Service) askEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, op string, eventID int64, p manageEvent, result any) error {
	if eventID != 0 {
		p.Event = id.Format(eventID)
	}
	err := s.manage(ctx, origin, spaceID, user, op, p, result)
	if isUnknownAction(err) {
		return fmt.Errorf("%w: %s at %s", spaces.ErrOriginLacksOperation, op, origin)
	}
	return err
}

// changeEvent asks for an operation whose answer is the event, and applies it here.
func (s *Service) changeEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, op string, eventID int64, p manageEvent) (*spaces.SpaceEvent, error) {
	if p.Input != nil && p.Input.RoomID != nil {
		in := *p.Input
		room, err := s.optOriginRoomID(ctx, origin, in.RoomID)
		if err != nil {
			return nil, err
		}
		in.RoomID, p.Input = room, &in
	}
	var w SpaceEventWire
	if err := s.askEvent(ctx, origin, spaceID, user, op, eventID, p, &w); err != nil {
		return nil, err
	}
	e, err := s.applyEvent(ctx, origin, spaceID, w, time.Time{})
	if err != nil {
		logger.Err("federation", err, map[string]any{"peer": origin, "space_id": spaceID, "op": op})
		return nil, spaces.ErrOriginUnavailable
	}
	if e == nil {
		return nil, spaces.ErrEventNotFound
	}
	return e, nil
}

func (s *Service) RemoteCreateEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, in *spaces.EventInput) (*spaces.SpaceEvent, error) {
	return s.changeEvent(ctx, origin, spaceID, user, "event.create", 0, manageEvent{Input: in})
}

func (s *Service) RemoteUpdateEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, in *spaces.EventInput) (*spaces.SpaceEvent, error) {
	return s.changeEvent(ctx, origin, spaceID, user, "event.update", eventID, manageEvent{Input: in})
}

func (s *Service) RemoteSetEventCover(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, url string) (*spaces.SpaceEvent, error) {
	return s.changeEvent(ctx, origin, spaceID, user, "event.cover", eventID, manageEvent{Cover: url})
}

func (s *Service) RemoteAnswerEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, status string) (*spaces.SpaceEvent, error) {
	return s.changeEvent(ctx, origin, spaceID, user, "event.answer", eventID, manageEvent{Status: status})
}

func (s *Service) RemoteDeleteEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64) error {
	if err := s.askEvent(ctx, origin, spaceID, user, "event.delete", eventID, manageEvent{}, nil); err != nil {
		return err
	}
	return s.spaceSvc.WithdrawMirrorEvent(ctx, spaceID, eventID, time.Time{}, true)
}

func (s *Service) RemoteEventPeople(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, status, after string) ([]*auth.User, string, error) {
	var res manageEventPeople
	if err := s.askEvent(ctx, origin, spaceID, user, "event.people", eventID, manageEvent{Status: status, After: after}, &res); err != nil {
		return nil, "", err
	}
	out := make([]*auth.User, 0, len(res.People))
	for _, p := range res.People {
		if u, err := s.resolveProfile(ctx, p, origin); err == nil {
			out = append(out, u)
		}
	}
	return out, res.Next, nil
}

// SpaceEvents POST /spaces/events.
func (h *Handler) SpaceEvents(c fiber.Ctx) error {
	var body SpaceEventEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	m, err := h.mirrorFor(c, body.Space)
	if err != nil {
		return spaceFail(c, err, nil)
	}
	return h.applied(c, m, h.svc.applySpaceEvent(c.Context(), m, body))
}
