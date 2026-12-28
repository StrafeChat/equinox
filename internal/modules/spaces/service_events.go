package spaces

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Events in a space (issue #69). The space's origin keeps them: it makes every check, holds
// every answer and the capacity. A mirror has a copy of each event one of its members may see,
// and of its own members' answers with the reminder each asked for, which it never tells
// anyone; every instance reminds its own people.
//
// An event in a room is seen by whoever can view the room (snapshot.go), any other by the
// whole space. SPACE_EVENT_CREATE, _UPDATE and _DELETE go to exactly those people.

// eventFederator is the events half of the Federator. Ids are this instance's.
type eventFederator interface {
	// AfterSpaceEventChanged relays an event to the instances with someone who may see it.
	// moved: its room changed, so the others must drop it.
	AfterSpaceEventChanged(ctx context.Context, e *SpaceEvent, moved, deleted bool)
	RemoteCreateEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, in *EventInput) (*SpaceEvent, error)
	RemoteUpdateEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, in *EventInput) (*SpaceEvent, error)
	RemoteSetEventCover(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, url string) (*SpaceEvent, error)
	RemoteDeleteEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64) error
	RemoteAnswerEvent(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, status string) (*SpaceEvent, error)
	RemoteEventPeople(ctx context.Context, origin string, spaceID int64, user *auth.User, eventID int64, status, after string) ([]*auth.User, string, error)
}

const (
	eventCatchUp    = 31 * 24 * time.Hour
	eventSweepEvery = 15 * time.Second
	eventPeoplePage = 100

	eventEnds  = "end"
	eventPurge = "purge"
)

// eventCountsDelay gathers the answers to an event into one announcement of its counts.
var eventCountsDelay = 2 * time.Second

// eventCounts is the events whose new counts are about to be announced.
type eventCounts struct {
	mu      sync.Mutex
	pending map[int64]bool
}

func (s *Service) nowUTC() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// eventViewer is what one person may see of a space's events.
type eventViewer struct {
	snap  *Snapshot
	user  int64
	roles []int64
}

func (s *Service) eventViewer(ctx context.Context, userID, spaceID int64) (*eventViewer, error) {
	if s.events == nil {
		return nil, ErrEventNotFound
	}
	roles, ok, err := s.repo.MemberRoleIDs(ctx, spaceID, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotMember
	}
	snap, err := s.Snapshot(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return &eventViewer{snap: snap, user: userID, roles: roles}, nil
}

func (v *eventViewer) sees(roomID int64) bool {
	if roomID == 0 {
		return true
	}
	if _, known := v.snap.Meta[roomID]; !known {
		return false
	}
	return v.snap.CanViewRoom(roomID, v.user, v.roles, nil)
}

// SpaceEvents is the events of a space the person may see, soonest first, with their answers.
func (s *Service) SpaceEvents(ctx context.Context, userID, spaceID int64) ([]SpaceEvent, error) {
	v, err := s.eventViewer(ctx, userID, spaceID)
	if err != nil {
		return nil, err
	}
	list, err := s.events.ListEvents(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	answered, err := s.events.AnsweredEvents(ctx, userID, spaceID)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, e := range list {
		if !v.sees(e.RoomID) {
			continue
		}
		if slices.Contains(answered, [2]int64{spaceID, e.ID}) {
			if e.Mine, err = s.events.GetRSVP(ctx, spaceID, e.ID, userID); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	s.sortEvents(out)
	return out, nil
}

func (s *Service) sortEvents(list []SpaceEvent) {
	now := s.nowUTC()
	slices.SortFunc(list, func(a, b SpaceEvent) int {
		x, _ := a.Occurrence(now)
		y, _ := b.Occurrence(now)
		if c := x.Compare(y); c != 0 {
			return c
		}
		return int(min(max(a.ID-b.ID, -1), 1))
	})
}

// MyEvents is what the person is going to or interested in, in every space, soonest first.
func (s *Service) MyEvents(ctx context.Context, userID int64) ([]SpaceEvent, error) {
	if s.events == nil {
		return nil, nil
	}
	answered, err := s.events.AnsweredEvents(ctx, userID, 0)
	if err != nil {
		return nil, err
	}
	now := s.nowUTC()
	var out []SpaceEvent
	views := map[int64]*eventViewer{}
	for _, p := range answered {
		v, seen := views[p[0]]
		if !seen {
			if v, err = s.eventViewer(ctx, userID, p[0]); err != nil {
				v = nil // no longer in it, or the space went
			}
			views[p[0]] = v
		}
		if v == nil {
			continue
		}
		e, err := s.events.GetEvent(ctx, p[0], p[1])
		if err != nil {
			return nil, err
		}
		if e == nil || e.Over(now) || !v.sees(e.RoomID) {
			continue
		}
		if e.Mine, err = s.events.GetRSVP(ctx, p[0], p[1], userID); err != nil {
			return nil, err
		}
		if e.Mine != nil && e.Mine.Status != RSVPDeclined {
			out = append(out, *e)
		}
	}
	s.sortEvents(out)
	return out, nil
}

// visibleEvent is one event, not found when the person may not see it.
func (s *Service) visibleEvent(ctx context.Context, userID, spaceID, eventID int64) (*SpaceEvent, error) {
	v, err := s.eventViewer(ctx, userID, spaceID)
	if err != nil {
		return nil, err
	}
	e, err := s.events.GetEvent(ctx, spaceID, eventID)
	if err != nil {
		return nil, err
	}
	if e == nil || !v.sees(e.RoomID) {
		return nil, ErrEventNotFound
	}
	return e, nil
}

// CanManageEvents is ErrMissingPerm unless the person may create and change events here.
func (s *Service) CanManageEvents(ctx context.Context, actorID, spaceID int64) error {
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if !permissions.Has(base, permissions.PermManageEvents) {
		return ErrMissingPerm
	}
	return nil
}

// checkEventRoom: the event's room, if it has one, is a room of the space that people meet in
// and that the actor can view.
func (s *Service) checkEventRoom(ctx context.Context, actorID int64, e *SpaceEvent) error {
	if e.RoomID == 0 {
		return nil
	}
	room, err := s.roomRepo.GetByID(ctx, e.RoomID)
	if err != nil {
		return err
	}
	if room == nil || room.SpaceID == nil || *room.SpaceID != e.SpaceID || !eventRoomType(room.Type) {
		return ErrEventLocation
	}
	v, err := s.eventViewer(ctx, actorID, e.SpaceID)
	if err != nil {
		return err
	}
	if !v.sees(e.RoomID) {
		return ErrEventLocation
	}
	return nil
}

func (s *Service) CreateEvent(ctx context.Context, actorID, spaceID int64, in *EventInput) (*SpaceEvent, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteCreateEvent(ctx, origin, spaceID, actor, in)
	}
	if err := s.CanManageEvents(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	now := s.nowUTC().Truncate(time.Millisecond)
	e := &SpaceEvent{SpaceID: spaceID, ID: id.Next(), CreatorID: actorID, CreatedAt: now, UpdatedAt: now}
	if err := in.apply(e, now); err != nil {
		return nil, err
	}
	if e.Over(now) {
		return nil, ErrEventTimes
	}
	if err := s.checkEventRoom(ctx, actorID, e); err != nil {
		return nil, err
	}
	if err := s.events.WithEventSchedule(ctx, spaceID, 0, func(ctx context.Context, list []SpaceEvent, _ *SpaceEvent) error {
		return s.writeLocalEvent(ctx, list, e, true)
	}); err != nil {
		return nil, err
	}
	s.audit(ctx, spaceID, actorID, AuditEventCreate, id.Format(e.ID), map[string]change{"title": {New: e.Title}}, "")
	s.publishEvent(ctx, "SPACE_EVENT_CREATE", e)
	s.fedEventChanged(ctx, e, false, false)
	return e, nil
}

// Count and write under the same lease, before publishing. An edit can
// bring an ended event back, but moving an upcoming one needs no extra slot.
// Only the origin decides the limit. Mirrors apply its changes directly.
func (s *Service) writeLocalEvent(ctx context.Context, list []SpaceEvent, e *SpaceEvent, create bool) error {
	now := s.nowUTC().Truncate(time.Millisecond)
	if !e.Over(now) {
		upcoming := 0
		alreadyUpcoming := false
		for i := range list {
			if !list[i].Over(now) {
				upcoming++
				if list[i].ID == e.ID {
					alreadyUpcoming = true
				}
			}
		}
		if !alreadyUpcoming && upcoming >= MaxUpcomingEvents {
			return ErrTooManyEvents
		}
	} else if create {
		return ErrEventTimes
	}
	if err := s.queueEvent(ctx, e, now); err != nil {
		return err
	}
	if create {
		return s.events.InsertEvent(ctx, e)
	}
	ok, err := s.events.UpdateEvent(ctx, e)
	if err != nil {
		return err
	}
	if !ok {
		return ErrEventNotFound
	}
	return nil
}

// managedEvent is an event the actor may change.
func (s *Service) managedEvent(ctx context.Context, actorID, spaceID, eventID int64) (*SpaceEvent, error) {
	if err := s.CanManageEvents(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	return s.visibleEvent(ctx, actorID, spaceID, eventID)
}

func (s *Service) UpdateEvent(ctx context.Context, actorID, spaceID, eventID int64, in *EventInput) (*SpaceEvent, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteUpdateEvent(ctx, origin, spaceID, actor, eventID, in)
	}
	return s.editLocalEvent(ctx, actorID, spaceID, eventID, func(e *SpaceEvent) error {
		return in.apply(e, s.nowUTC().Truncate(time.Millisecond))
	})
}

// SetEventCover sets or (url "") removes the picture.
func (s *Service) SetEventCover(ctx context.Context, actorID, spaceID, eventID int64, url string) (*SpaceEvent, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteSetEventCover(ctx, origin, spaceID, actor, eventID, url)
	}
	return s.editLocalEvent(ctx, actorID, spaceID, eventID, func(e *SpaceEvent) error {
		e.Cover = url
		return nil
	})
}

// Apply each patch to the latest row while holding the space's schedule
// lease. An edit waiting behind a room move must still be able to see it.
func (s *Service) editLocalEvent(ctx context.Context, actorID, spaceID, eventID int64, edit func(*SpaceEvent) error) (*SpaceEvent, error) {
	if err := s.CanManageEvents(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	if s.events == nil {
		return nil, ErrEventNotFound
	}
	var was *SpaceEvent
	var e SpaceEvent
	var changes map[string]change
	err := s.events.WithEventSchedule(ctx, spaceID, eventID, func(ctx context.Context, list []SpaceEvent, current *SpaceEvent) error {
		viewer, err := s.eventViewer(ctx, actorID, spaceID)
		if err != nil {
			return err
		}
		if current == nil || !viewer.sees(current.RoomID) {
			return ErrEventNotFound
		}
		was = current
		e = *current
		if err := edit(&e); err != nil {
			return err
		}
		if e.RoomID != was.RoomID {
			if err := s.checkEventRoom(ctx, actorID, &e); err != nil {
				return err
			}
		}
		changes = eventChanges(was, &e)
		if len(changes) == 0 {
			return nil
		}
		e.UpdatedAt = s.nowUTC().Truncate(time.Millisecond)
		if !e.UpdatedAt.After(was.UpdatedAt) {
			// A mirror accepts only a strictly newer timestamp.
			e.UpdatedAt = was.UpdatedAt.Add(time.Millisecond)
		}
		if e.Capacity != was.Capacity {
			return s.events.WithCapacityChange(ctx, &e, func(ctx context.Context) error {
				return s.writeLocalEvent(ctx, list, &e, false)
			})
		}
		return s.writeLocalEvent(ctx, list, &e, false)
	})
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return was, nil
	}
	moved := e.RoomID != was.RoomID
	if was.Cover != e.Cover {
		s.releaseEventCover(ctx, spaceID, was.Cover, true)
	}
	s.audit(ctx, spaceID, actorID, AuditEventUpdate, id.Format(eventID), changes, "")
	if moved {
		s.publishEventGone(ctx, &e, s.eventLostTo(ctx, was, &e))
	}
	s.publishEvent(ctx, "SPACE_EVENT_UPDATE", &e)
	s.fedEventChanged(ctx, &e, moved, false)
	return &e, nil
}

func eventChanges(was, e *SpaceEvent) map[string]change {
	changes := map[string]change{}
	diff(changes, "title", was.Title, e.Title)
	diff(changes, "start_at", was.StartAt.UTC(), e.StartAt.UTC())
	diff(changes, "end_at", was.EndAt.UTC(), e.EndAt.UTC())
	diff(changes, "timezone", was.Timezone, e.Timezone)
	diff(changes, "recurrence", was.Recurrence, e.Recurrence)
	diff(changes, "capacity", was.Capacity, e.Capacity)
	diff(changes, "on_discover", was.OnDiscover, e.OnDiscover)
	// What it says and where it is may be for some people only; the audit log has other readers.
	for key, changed := range map[string]bool{"description": was.Description != e.Description, "location": was.Location != e.Location || was.RoomID != e.RoomID} {
		if changed {
			changes[key] = change{New: "changed"}
		}
	}
	if was.Cover != e.Cover {
		changes["cover"] = change{New: "changed"}
	}
	if len(changes) > 0 {
		if _, titled := changes["title"]; !titled {
			changes["title"] = change{New: e.Title}
		}
	}
	return changes
}

func (s *Service) DeleteEvent(ctx context.Context, actorID, spaceID, eventID int64) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteDeleteEvent(ctx, origin, spaceID, actor, eventID)
	}
	e, err := s.managedEvent(ctx, actorID, spaceID, eventID)
	if err != nil {
		return err
	}
	if err := s.dropEvent(ctx, e); err != nil {
		return err
	}
	s.audit(ctx, spaceID, actorID, AuditEventDelete, id.Format(eventID), map[string]change{"title": {Old: e.Title}}, "")
	return nil
}

// dropEvent deletes an event here and tells whoever could see it, other instances included.
func (s *Service) dropEvent(ctx context.Context, e *SpaceEvent) error {
	if s.mirrorOrigin(ctx, e.SpaceID) != "" {
		// Local cleanup of a room or an expired event is not an authoritative
		// terminal deletion. A later origin edit or snapshot may restore it.
		return s.PruneMirrorEvent(ctx, e.SpaceID, e.ID, e.UpdatedAt)
	}
	if err := s.events.DeleteEvent(ctx, e.SpaceID, e.ID); err != nil {
		return err
	}
	s.releaseEventCover(ctx, e.SpaceID, e.Cover, true)
	s.publishEvent(ctx, "SPACE_EVENT_DELETE", e)
	if s.mirrorOrigin(ctx, e.SpaceID) == "" {
		s.fedEventChanged(ctx, e, false, true)
	}
	return nil
}

// AnswerEvent sets the person's answer and reminder, or with status "" takes the answer back.
func (s *Service) AnswerEvent(ctx context.Context, user *auth.User, spaceID, eventID int64, status string, remind *int) (*SpaceEvent, error) {
	if user.Bot {
		return nil, ErrBotRSVP
	}
	if status != "" && status != RSVPGoing && status != RSVPInterested && status != RSVPDeclined || !validReminder(remind) {
		return nil, ErrInvalidRSVP
	}
	if status == "" || status == RSVPDeclined {
		remind = nil
	}
	now := s.nowUTC().Truncate(time.Millisecond)
	e, err := s.visibleEvent(ctx, user.ID, spaceID, eventID)
	if err != nil {
		return nil, err
	}
	if e.Over(now) {
		return nil, ErrEventOver
	}
	was, err := s.events.GetRSVP(ctx, spaceID, eventID, user.ID)
	if err != nil {
		return nil, err
	}
	given := ""
	if was != nil {
		given = was.Status
	}
	origin := s.mirrorOrigin(ctx, spaceID)
	if origin != "" && status != given {
		// The origin is not told about the reminder.
		if e, err = s.fed.RemoteAnswerEvent(ctx, origin, spaceID, user, eventID, status); err != nil {
			return nil, err
		}
	}
	mine := &EventRSVP{SpaceID: spaceID, EventID: eventID, UserID: user.ID, Status: status, Remind: remind, AnsweredAt: now}
	if status != "" || given != "" {
		counts, err := s.events.PutRSVP(ctx, mine, origin == "")
		if err != nil {
			return nil, err
		}
		if origin == "" {
			e.Counts = counts
			if err := s.events.SetEventCounts(ctx, spaceID, eventID, counts); err != nil {
				return nil, err
			}
			if status != given {
				s.announceCounts(spaceID, eventID)
			}
		}
	}
	if status != "" {
		e.Mine = mine
	}
	if s.redis != nil && !user.IsRemote() {
		_ = stargate.PublishToUserIn(ctx, s.redis, user.ID, stargate.InSpace(spaceID), "SPACE_EVENT_RSVP",
			map[string]any{"event_id": id.Format(eventID), "rsvp": e.Mine.JSON()}, s.stargateRegion())
	}
	return e, nil
}

// EventPeople is a page of who gave an answer, and where the next one starts ("" at the end).
func (s *Service) EventPeople(ctx context.Context, userID, spaceID, eventID int64, status, after string) ([]*auth.User, string, error) {
	if status != RSVPGoing && status != RSVPInterested && status != RSVPDeclined {
		return nil, "", ErrInvalidRSVP
	}
	// Check on the mirror as well as the origin, including when an older
	// peer still serves the declined list to every viewer.
	if status == RSVPDeclined {
		if err := s.CanManageEvents(ctx, userID, spaceID); err != nil {
			return nil, "", err
		}
	}
	if origin, actor, err := s.remoteSpace(ctx, userID, spaceID); err != nil {
		return nil, "", err
	} else if origin != "" {
		return s.fed.RemoteEventPeople(ctx, origin, spaceID, actor, eventID, status, after)
	}
	if _, err := s.visibleEvent(ctx, userID, spaceID, eventID); err != nil {
		return nil, "", err
	}
	from := int64(0)
	if after != "" {
		var err error
		if from, err = id.Parse(after); err != nil {
			return nil, "", ErrInvalidRSVP
		}
	}
	var ids []int64
	next := ""
	for next == "" {
		list, err := s.events.ListRSVPs(ctx, spaceID, eventID, from, 500)
		if err != nil {
			return nil, "", err
		}
		for _, a := range list {
			if a.Status != status {
				continue
			}
			if len(ids) == eventPeoplePage {
				next = id.Format(ids[len(ids)-1])
				break
			}
			ids = append(ids, a.UserID)
		}
		if len(list) < 500 {
			break
		}
		from = list[len(list)-1].UserID
	}
	if len(ids) == 0 {
		return nil, "", nil
	}
	found, err := s.userRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, "", err
	}
	out := make([]*auth.User, 0, len(found))
	for _, u := range found {
		if u != nil {
			out = append(out, u)
		}
	}
	return out, next, nil
}

// PublicEvents is what a Discover card says is coming up: events their managers put there,
// but never one in a room some members cannot see.
func (s *Service) PublicEvents(ctx context.Context, spaceID int64) ([]PublicEvent, error) {
	if s.events == nil {
		return nil, nil
	}
	list, err := s.events.ListEvents(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	s.sortEvents(list)
	now := s.nowUTC()
	var out []PublicEvent
	for i := range list {
		e := &list[i]
		if !e.OnDiscover || e.Over(now) || (e.RoomID != 0 && !s.OpenToEveryone(ctx, spaceID, e.RoomID)) {
			continue
		}
		start, end := e.Occurrence(now)
		if out = append(out, PublicEvent{Title: e.Title, StartAt: start, EndAt: end, Recurrence: e.Recurrence}); len(out) == MaxPublicEvents {
			break
		}
	}
	return out, nil
}

// AccountEvents is what one account has to do with the events of these spaces: the ones it
// answered (Mine set) or created. For its own data export.
func (s *Service) AccountEvents(ctx context.Context, userID int64, spaceIDs []int64) ([]SpaceEvent, error) {
	if s.events == nil {
		return nil, nil
	}
	var out []SpaceEvent
	for _, sid := range spaceIDs {
		list, err := s.events.ListEvents(ctx, sid)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if e.Mine, err = s.events.GetRSVP(ctx, sid, e.ID, userID); err != nil {
				return nil, err
			}
			if e.Mine != nil || e.CreatorID == userID {
				out = append(out, e)
			}
		}
	}
	return out, nil
}

// ---- telling people -------------------------------------------------------------------------

func (s *Service) publishEvent(ctx context.Context, name string, e *SpaceEvent) {
	data := map[string]any{"event_id": id.Format(e.ID)}
	if name != "SPACE_EVENT_DELETE" {
		data["event"] = json.RawMessage(e.marshal(s.nowUTC()))
	}
	if e.RoomID == 0 {
		s.publishSpaceEvent(ctx, e.SpaceID, name, data)
		return
	}
	data["room_id"] = id.Format(e.RoomID)
	s.publishRoomEvent(ctx, e.SpaceID, e.RoomID, name, data)
}

// publishEventGone tells people the event is not one they can see any more.
func (s *Service) publishEventGone(ctx context.Context, e *SpaceEvent, userIDs []int64) {
	if s.redis != nil && len(userIDs) > 0 {
		stargate.PublishToUsersIn(ctx, s.redis, userIDs, stargate.InSpace(e.SpaceID), "SPACE_EVENT_DELETE", map[string]any{"event_id": id.Format(e.ID)}, s.stargateRegion())
	}
}

// eventLostTo is who could see the event where it was and cannot where it is now.
func (s *Service) eventLostTo(ctx context.Context, was, now *SpaceEvent) []int64 {
	if now.RoomID == 0 {
		return nil
	}
	viewers, everyone := s.ViewersOf(ctx, now.SpaceID, now.RoomID)
	if everyone {
		return nil
	}
	var before []int64
	all := was.RoomID == 0
	if !all {
		before, all = s.ViewersOf(ctx, was.SpaceID, was.RoomID)
	}
	if all {
		var err error
		if before, err = s.ListSpaceMemberUserIDs(ctx, was.SpaceID); err != nil {
			logger.Err("spaces", err, map[string]any{"space_id": was.SpaceID, "event_id": was.ID})
		}
	}
	keep := make(map[int64]bool, len(viewers))
	for _, uid := range viewers {
		keep[uid] = true
	}
	return slices.DeleteFunc(slices.Clone(before), func(uid int64) bool { return keep[uid] })
}

func (s *Service) fedEventChanged(ctx context.Context, e *SpaceEvent, moved, deleted bool) {
	if s.fed != nil {
		s.fed.AfterSpaceEventChanged(ctx, e, moved, deleted)
	}
}

// announceCounts tells everyone an event's counts shortly after an answer changed them, once
// for all the answers of that moment.
func (s *Service) announceCounts(spaceID, eventID int64) {
	c := &s.eventCounts
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[eventID] {
		return
	}
	if c.pending == nil {
		c.pending = map[int64]bool{}
	}
	c.pending[eventID] = true
	time.AfterFunc(eventCountsDelay, func() {
		safego.Run("spaces", func() {
			c.mu.Lock()
			delete(c.pending, eventID)
			c.mu.Unlock()
			// Not the request's context: it may be a federation request collecting its relays.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			e, err := s.events.GetEvent(ctx, spaceID, eventID)
			if err != nil || e == nil {
				return
			}
			s.publishEvent(ctx, "SPACE_EVENT_UPDATE", e)
			s.fedEventChanged(ctx, e, false, false)
		})
	})
}

// ---- following the space ----------------------------------------------------------------------

// forgetAnswers takes back what a person answered in a space they are no longer in.
func (s *Service) forgetAnswers(ctx context.Context, spaceID, userID int64) error {
	if s.events == nil {
		return nil
	}
	answered, err := s.events.AnsweredEvents(ctx, userID, spaceID)
	if err != nil {
		return err
	}
	hosted := len(answered) > 0 && s.mirrorOrigin(ctx, spaceID) == ""
	for _, p := range answered {
		counts, err := s.events.PutRSVP(ctx, &EventRSVP{SpaceID: spaceID, EventID: p[1], UserID: userID}, hosted)
		if err != nil {
			return err
		}
		if hosted { // on a mirror the origin says what they are now
			if err := s.events.SetEventCounts(ctx, spaceID, p[1], counts); err != nil {
				return err
			}
			s.announceCounts(spaceID, p[1])
		}
	}
	return nil
}

// eventsRoomGone deletes the events of a room about to be deleted. Without their room there
// is nothing left to say who may see them.
func (s *Service) eventsRoomGone(ctx context.Context, spaceID, roomID int64) {
	if s.events == nil {
		return
	}
	list, err := s.events.ListEvents(ctx, spaceID)
	for i := range list {
		if err == nil && list[i].RoomID == roomID {
			err = s.dropEvent(ctx, &list[i])
		}
	}
	if err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "room_id": roomID, "stage": "events of a deleted room"})
	}
}

// deleteEvents deletes a space's events without a word: the space is going.
func (s *Service) deleteEvents(ctx context.Context, spaceID int64) error {
	if s.events == nil {
		return nil
	}
	list, err := s.events.ListEvents(ctx, spaceID)
	if err != nil {
		return err
	}
	for i := range list {
		if err := s.events.DeleteEvent(ctx, spaceID, list[i].ID); err != nil {
			return err
		}
		s.releaseEventCover(ctx, spaceID, list[i].Cover, false)
	}
	return s.events.DeleteMirrorEventAbsences(ctx, spaceID)
}

// ---- mirrors ------------------------------------------------------------------------------------

// HostedEvents is every event of a space, no caller check (for the origin's snapshot).
func (s *Service) HostedEvents(ctx context.Context, spaceID int64) ([]SpaceEvent, error) {
	if s.events == nil {
		return nil, nil
	}
	return s.events.ListEvents(ctx, spaceID)
}

// ApplyMirrorEvent stores an event as the origin described it, unless a newer description is
// already here, and tells this instance's members what changed.
func (s *Service) ApplyMirrorEvent(ctx context.Context, e *SpaceEvent) error {
	_, err := s.ApplyMirrorEventAt(ctx, e, time.Time{})
	return err
}

// ApplyMirrorEventAt returns false when an origin withdrawal supersedes this
// copy. snapshotAsked is nonzero only for a snapshot fetched by this mirror;
// the sender cannot choose that time. A stale snapshot is no more authoritative
// than a stale relay.
func (s *Service) ApplyMirrorEventAt(ctx context.Context, e *SpaceEvent, snapshotAsked time.Time) (bool, error) {
	if err := e.validate(); err != nil {
		return false, err
	}
	accepted := false
	err := s.events.WithMirrorEvent(ctx, e.SpaceID, e.ID, func(ctx context.Context, was *SpaceEvent, mark *MirrorEventAbsence) error {
		if mark != nil {
			freshSnapshot := snapshotAsked.Truncate(time.Millisecond).After(mark.Observed)
			newerEdit := !mark.Revision.IsZero() && e.UpdatedAt.After(mark.Revision)
			// A later snapshot can restore access after a room permission
			// change, even if the event description did not itself change.
			if mark.Final || !(newerEdit || freshSnapshot && !e.UpdatedAt.Before(mark.Revision)) {
				return nil
			}
		}
		if err := s.applyMirrorEventLocked(ctx, e, was); err != nil {
			return err
		}
		if mark != nil {
			if err := s.events.SetMirrorEventAbsence(ctx, e.SpaceID, e.ID, nil); err != nil {
				return err
			}
		}
		accepted = true
		return nil
	})
	return accepted, err
}

func (s *Service) applyMirrorEventLocked(ctx context.Context, e, was *SpaceEvent) error {
	now := s.nowUTC()
	if was == nil {
		if err := s.queueEvent(ctx, e, now); err != nil {
			return err
		}
		if err := s.events.InsertEvent(ctx, e); err != nil {
			return err
		}
		s.publishEvent(ctx, "SPACE_EVENT_CREATE", e)
		return nil
	}
	if e.Counts.Rev > was.Counts.Rev {
		if err := s.events.SetEventCounts(ctx, e.SpaceID, e.ID, e.Counts); err != nil {
			return err
		}
	} else {
		e.Counts = was.Counts
	}
	if e.UpdatedAt.After(was.UpdatedAt) {
		if err := s.queueEvent(ctx, e, now); err != nil {
			return err
		}
		applied, err := s.events.UpdateEvent(ctx, e)
		if err != nil || !applied {
			// A concurrent delete owns the cleanup and notification.
			return err
		}
		if e.RoomID != was.RoomID {
			s.publishEventGone(ctx, e, s.eventLostTo(ctx, was, e))
		}
		if was.Cover != e.Cover {
			s.releaseEventCover(ctx, e.SpaceID, was.Cover, true)
		}
	} else if e.Counts == was.Counts {
		*e = *was // a forwarded operation must return the current description
		return nil
	} else {
		counts := e.Counts
		*e = *was
		e.Counts = counts
	}
	s.publishEvent(ctx, "SPACE_EVENT_UPDATE", e)
	return nil
}

// DropMirrorEvent handles an older origin's ambiguous, id-only withdrawal.
func (s *Service) DropMirrorEvent(ctx context.Context, spaceID, eventID int64) error {
	return s.WithdrawMirrorEvent(ctx, spaceID, eventID, time.Time{}, false)
}

// WithdrawMirrorEvent records the origin's decision even when nothing is here
// yet. Final deletions dominate every revision; moves remove only an older or
// equal description. A receiver must understand both before trusting an upsert.
func (s *Service) WithdrawMirrorEvent(ctx context.Context, spaceID, eventID int64, revision time.Time, final bool) error {
	return s.withdrawMirrorEvent(ctx, spaceID, eventID, revision, final, false)
}

// PruneMirrorEvent withdraws the row observed missing in a complete snapshot.
// Check the observed revision again under the lease: a newer relay may have
// arrived between listing the rows and acquiring the lease.
func (s *Service) PruneMirrorEvent(ctx context.Context, spaceID, eventID int64, revision time.Time) error {
	return s.withdrawMirrorEvent(ctx, spaceID, eventID, revision, false, true)
}

func (s *Service) withdrawMirrorEvent(ctx context.Context, spaceID, eventID int64, rev time.Time, final, prune bool) error {
	terminal := false
	err := s.events.WithMirrorEvent(ctx, spaceID, eventID, func(ctx context.Context, was *SpaceEvent, prior *MirrorEventAbsence) error {
		if prune && (was == nil || !was.UpdatedAt.Equal(rev)) {
			return nil
		}
		if !final && !rev.IsZero() && (was != nil && was.UpdatedAt.After(rev) || prior != nil && prior.Revision.After(rev)) {
			return nil
		}
		mark := MirrorEventAbsence{Revision: rev, Observed: s.nowUTC().Truncate(time.Millisecond), Final: final}
		if prune || prior != nil && !prior.Final && prior.Revision.IsZero() && !final {
			// A snapshot omission or a legacy deletion has no origin revision.
			// Never infer a new lower bound from an older relay.
			mark.Revision = time.Time{}
		}
		if prior != nil && prior.Final {
			mark = *prior
		}
		// Record first. A failed cleanup can then be retried without a stale
		// upsert slipping into the gap, including after a process restart.
		if err := s.events.SetMirrorEventAbsence(ctx, spaceID, eventID, &mark); err != nil {
			return err
		}
		if err := s.events.HideMirrorEvent(ctx, spaceID, eventID); err != nil {
			return err
		}
		terminal = mark.Final
		if was != nil {
			s.releaseEventCover(ctx, spaceID, was.Cover, true)
			s.publishEvent(ctx, "SPACE_EVENT_DELETE", was)
		}
		return nil
	})
	if err != nil || !terminal {
		return err
	}
	// A terminal id can never reappear. The potentially large RSVP sweep
	// need not fit in the short write lease; retries finish partial cleanup.
	return s.events.DeleteEventAnswers(ctx, spaceID, eventID)
}

// ---- time passing ------------------------------------------------------------------------------

// queueEvent queues what the event has coming up. Rows queued for an earlier version of it
// stay and are dropped when due.
func (s *Service) queueEvent(ctx context.Context, e *SpaceEvent, now time.Time) error {
	queue := func(kind string, at time.Time) error {
		if !at.After(now) {
			return nil
		}
		return s.events.QueueEvent(ctx, EventDue{At: at, SpaceID: e.SpaceID, EventID: e.ID, Kind: kind})
	}
	start, end := e.Occurrence(now)
	var next time.Time
	if e.Recurrence == RecurrenceWeekly {
		next, _ = e.Occurrence(end)
	}
	for _, m := range EventReminders {
		offset := time.Duration(m) * time.Minute
		if err := queue(reminderKind(m), start.Add(-offset)); err != nil {
			return err
		}
		// The end sweep normally schedules next week. A long event can still
		// be running when next week's reminder is due, even at the same hour.
		if !next.IsZero() && !next.Add(-offset).After(end.Add(eventSweepEvery)) {
			if err := queue(reminderKind(m), next.Add(-offset)); err != nil {
				return err
			}
		}
	}
	if e.Recurrence == "" {
		return queue(eventPurge, end.Add(EventKeep))
	}
	return queue(eventEnds, end)
}

// StartEventWorker sends the reminders people asked for, moves weekly events on to their next
// week and deletes events that are long over. notify is a word to an account from the instance.
func (s *Service) StartEventWorker(ctx context.Context, notify func(ctx context.Context, userID int64, text string) error) {
	if s.events == nil || s.redis == nil {
		return
	}
	s.notify = notify
	safego.Go("spaces", func() {
		t := time.NewTicker(eventSweepEvery)
		defer t.Stop()
		from := s.nowUTC().Add(-eventCatchUp)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if cluster.Claim(ctx, s.redis, s.redisKeyPrefix(), "space-events", eventSweepEvery) {
					from = s.sweepEvents(ctx, from)
				}
			}
		}
	})
}

// sweepEvents does what fell due since the hour of from, and returns where the next sweep
// starts: from again when something could not be read, so that nothing is skipped.
func (s *Service) sweepEvents(ctx context.Context, from time.Time) time.Time {
	now := s.nowUTC()
	for h := from.Truncate(time.Hour); !h.After(now); h = h.Add(time.Hour) {
		due, err := s.events.ListEventsDue(ctx, eventBucket(h), now)
		for _, d := range due {
			if err == nil {
				err = s.eventDue(ctx, d, now)
			}
		}
		if err != nil {
			logger.Err("spaces", err, map[string]any{"stage": "event sweep"})
			return from
		}
	}
	// The hour before as well next time, for a process whose clock is a little behind.
	return now.Add(-time.Hour)
}

func (s *Service) eventDue(ctx context.Context, d EventDue, now time.Time) error {
	e, err := s.events.GetEvent(ctx, d.SpaceID, d.EventID)
	if err != nil {
		return err
	}
	if e != nil && d.Kind == eventEnds && e.Recurrence != "" {
		// Before the row goes, or a crash here would leave the series without reminders.
		if err := s.queueEvent(ctx, e, now); err != nil {
			return err
		}
	}
	mine, err := s.events.TakeEventDue(ctx, d)
	if err != nil || !mine || e == nil {
		return err
	}
	switch d.Kind {
	case eventEnds:
		if e.Recurrence != "" {
			s.publishEvent(ctx, "SPACE_EVENT_UPDATE", e)
		}
	case eventPurge:
		if e.Recurrence == "" && !e.EndAt.Add(EventKeep).After(now) {
			return s.dropEvent(ctx, e)
		}
	default:
		s.remindOfEvent(ctx, e, d, now)
	}
	return nil
}

// remindOfEvent sends one reminder to everyone here who asked for it.
func (s *Service) remindOfEvent(ctx context.Context, e *SpaceEvent, d EventDue, now time.Time) {
	minutes, start, ok := reminderOf(e, d, now)
	if !ok || s.notify == nil {
		return
	}
	sp, err := s.repo.GetByID(ctx, e.SpaceID)
	if err != nil || sp == nil {
		return
	}
	link := ""
	if s.cfg != nil && s.cfg.App.WebURL != "" {
		link = strings.TrimRight(s.cfg.App.WebURL, "/") + "/spaces/" + id.Format(e.SpaceID) + "/events"
	}
	text := reminderText(e, sp.Name, link, start.Sub(now))
	for after := int64(0); ; {
		list, err := s.events.ListRSVPs(ctx, e.SpaceID, e.ID, after, 500)
		if err != nil {
			logger.Err("spaces", err, map[string]any{"space_id": e.SpaceID, "event_id": e.ID, "stage": "event reminder"})
			return
		}
		for _, a := range list {
			after = a.UserID
			if a.Remind == nil || *a.Remind != minutes || a.Status == RSVPDeclined {
				continue
			}
			if v, err := s.eventViewer(ctx, a.UserID, e.SpaceID); err != nil || !v.sees(e.RoomID) {
				continue
			}
			if err := s.notify(ctx, a.UserID, text); err != nil {
				logger.Err("spaces", err, map[string]any{"user_id": a.UserID, "event_id": e.ID, "stage": "event reminder"})
			}
		}
		if len(list) < 500 {
			return
		}
	}
}
