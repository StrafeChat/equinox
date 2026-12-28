package spaces

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // the container image has no timezone database of its own
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

const (
	MaxEventTitleRunes       = 100
	MaxEventDescriptionRunes = 2000
	MaxEventLocationRunes    = 300
	MaxEventCapacity         = 100_000
	// MaxUpcomingEvents bounds a space's events that are not over.
	MaxUpcomingEvents = 100
	// MaxEventLength is how long a one-off event may last; a weekly one ends before the next.
	MaxEventLength = 31 * 24 * time.Hour
	// MaxEventAhead is how far away an event may start.
	MaxEventAhead = 2 * 366 * 24 * time.Hour
	// EventKeep is how long an event stays, with who answered, once it is over.
	EventKeep = 14 * 24 * time.Hour

	RecurrenceWeekly = "weekly"

	RSVPGoing      = "going"
	RSVPInterested = "interested"
	RSVPDeclined   = "declined"

	week = 7 * 24 * time.Hour
)

// EventReminders are the choices of how many minutes before the start to be reminded.
var EventReminders = []int{0, 10, 60, 1440}

var (
	ErrEventNotFound    = errors.New("event not found")
	ErrEventTitle       = errors.New("an event needs a title of up to 100 characters")
	ErrEventDescription = errors.New("an event's description can be up to 2000 characters")
	ErrEventTimes       = errors.New("an event must end after it starts and not be over, start within two years and last at most 31 days (7 if it repeats weekly)")
	ErrEventTimezone    = errors.New("unknown timezone")
	ErrEventRecurrence  = errors.New("an event repeats weekly or not at all")
	ErrEventLocation    = errors.New("an event takes place in one text, voice or forum room, or at a link or place of up to 300 characters")
	ErrEventCapacity    = errors.New("an event's capacity is between 1 and 100000")
	ErrTooManyEvents    = errors.New("this space already has the maximum of 100 upcoming events")
	ErrEventFull        = errors.New("this event is full")
	ErrEventOver        = errors.New("this event is over")
	ErrInvalidRSVP      = errors.New("the answer must be going, interested or declined, with a reminder 0, 10, 60 or 1440 minutes before")
	ErrBotRSVP          = errors.New("bots cannot answer an event")
)

// SpaceEvent maps to space_events. StartAt and EndAt are the first occurrence; Occurrence is
// the one that matters now.
type SpaceEvent struct {
	SpaceID     int64
	ID          int64
	CreatorID   int64
	Title       string
	Description string
	StartAt     time.Time
	EndAt       time.Time
	Timezone    string
	Recurrence  string
	RoomID      int64  // 0: it takes place at Location
	Location    string // a link or a place in words
	Cover       string
	Capacity    int // 0: no limit
	OnDiscover  bool
	Counts      RSVPCounts
	CreatedAt   time.Time
	UpdatedAt   time.Time

	// Mine is the asking person's own answer, where there is one asking.
	Mine *EventRSVP
}

// RSVPCounts is how many people gave each answer; Rev orders two states of it.
type RSVPCounts struct{ Going, Interested, Declined, Rev int }

func (c *RSVPCounts) add(status string, n int) {
	switch status {
	case RSVPGoing:
		c.Going += n
	case RSVPInterested:
		c.Interested += n
	case RSVPDeclined:
		c.Declined += n
	}
}

// EventRSVP is one person's answer. Remind is known only on their own instance.
type EventRSVP struct {
	SpaceID, EventID, UserID int64
	Status                   string
	Remind                   *int
	AnsweredAt               time.Time
}

func (r *EventRSVP) JSON() map[string]any {
	if r == nil {
		return nil
	}
	return map[string]any{"status": r.Status, "remind_minutes": r.Remind}
}

// EventInput creates or changes an event; a nil field is left as it is. It is the REST body
// and what a mirror passes to the origin (RoomID then being the origin's).
type EventInput struct {
	Title       *string    `json:"title,omitempty"`
	Description *string    `json:"description,omitempty"`
	StartAt     *time.Time `json:"start_at,omitempty"`
	EndAt       *time.Time `json:"end_at,omitempty"`
	Timezone    *string    `json:"timezone,omitempty"`
	Recurrence  *string    `json:"recurrence,omitempty"` // "" or "weekly"
	RoomID      *string    `json:"room_id,omitempty"`    // "" for none
	Location    *string    `json:"location,omitempty"`
	Capacity    *int       `json:"capacity,omitempty"` // 0 for none
	OnDiscover  *bool      `json:"on_discover,omitempty"`
}

// apply writes the input over e and checks the result, but not the room.
func (in *EventInput) apply(e *SpaceEvent, now time.Time) error {
	text := func(p *string, into *string) {
		if p != nil {
			*into = strings.TrimSpace(strings.ToValidUTF8(*p, ""))
		}
	}
	// Of a weekly event people see and edit the current occurrence, not the first.
	start, end := e.Occurrence(now)
	text(in.Title, &e.Title)
	text(in.Description, &e.Description)
	text(in.Timezone, &e.Timezone)
	text(in.Recurrence, &e.Recurrence)
	e.Title = strings.Join(strings.Fields(e.Title), " ")
	timed := in.StartAt != nil || in.EndAt != nil || in.Recurrence != nil
	if timed {
		if in.StartAt != nil {
			start = in.StartAt.UTC().Truncate(time.Second)
		}
		if in.EndAt != nil {
			end = in.EndAt.UTC().Truncate(time.Second)
		}
		e.StartAt, e.EndAt = start, end
	}
	if in.RoomID != nil {
		e.RoomID = 0
		if v := strings.TrimSpace(*in.RoomID); v != "" {
			rid, err := id.Parse(v)
			if err != nil {
				return ErrEventLocation
			}
			e.RoomID, e.Location = rid, ""
		}
	}
	if in.Location != nil {
		text(in.Location, &e.Location)
		if e.Location != "" && in.RoomID == nil {
			e.RoomID = 0
		}
	}
	if in.Capacity != nil {
		e.Capacity = *in.Capacity
	}
	if in.OnDiscover != nil {
		e.OnDiscover = *in.OnDiscover
	}
	if err := e.validate(); err != nil {
		return err
	}
	if timed {
		// Check the submitted occurrence. Rolling an expired weekly date forward
		// here would silently accept a schedule whose first event is already over.
		if !e.EndAt.After(now) || e.StartAt.After(now.Add(MaxEventAhead)) {
			return ErrEventTimes
		}
	}
	return nil
}

// validate checks everything that does not depend on the time of day or the space's rooms. A
// mirror runs it over what the origin sends, too.
func (e *SpaceEvent) validate() error {
	if n := utf8.RuneCountInString(e.Title); n == 0 || n > MaxEventTitleRunes {
		return ErrEventTitle
	}
	if utf8.RuneCountInString(e.Description) > MaxEventDescriptionRunes {
		return ErrEventDescription
	}
	if e.Recurrence != "" && e.Recurrence != RecurrenceWeekly {
		return ErrEventRecurrence
	}
	if e.Timezone == "" {
		e.Timezone = "UTC"
	}
	// "Local" is this server's timezone, which means nothing to anyone else.
	if _, err := time.LoadLocation(e.Timezone); err != nil || e.Timezone == "Local" {
		return ErrEventTimezone
	}
	long := MaxEventLength
	if e.Recurrence == RecurrenceWeekly {
		long = week
	}
	if length := e.EndAt.Sub(e.StartAt); e.StartAt.IsZero() || length <= 0 || length > long {
		return ErrEventTimes
	}
	if (e.RoomID == 0) == (e.Location == "") || utf8.RuneCountInString(e.Location) > MaxEventLocationRunes || strings.ContainsAny(e.Location, "\r\n") {
		return ErrEventLocation
	}
	if e.Capacity < 0 || e.Capacity > MaxEventCapacity {
		return ErrEventCapacity
	}
	return nil
}

func eventRoomType(t int) bool {
	return t == rooms.TypeSpaceText || t == rooms.TypeSpaceVoice || t == rooms.TypeForum
}

// Occurrence is the event's current or next occurrence, or a one-off event's only one. A
// weekly event keeps its hour in its own timezone when the clocks change, which is why the
// weeks are counted from the first occurrence and not by adding to the last.
func (e *SpaceEvent) Occurrence(now time.Time) (start, end time.Time) {
	if e.Recurrence != RecurrenceWeekly || e.EndAt.After(now) {
		return e.StartAt.UTC(), e.EndAt.UTC()
	}
	loc, err := time.LoadLocation(e.Timezone)
	if err != nil {
		loc = time.UTC
	}
	first, length := e.StartAt.In(loc), e.EndAt.Sub(e.StartAt)
	// One week early, for a change of the clocks in between.
	for n := max(int(now.Sub(e.EndAt)/week)-1, 0); ; n++ {
		start = first.AddDate(0, 0, 7*n).UTC()
		if end = start.Add(length); end.After(now) {
			return start, end
		}
	}
}

// Over is whether the event has ended for good.
func (e *SpaceEvent) Over(now time.Time) bool {
	_, end := e.Occurrence(now)
	return !end.After(now)
}

// JSON is an event as clients get it, with the occurrence that matters at now.
func (e *SpaceEvent) JSON(now time.Time) map[string]any {
	start, end := e.Occurrence(now)
	orNil := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	m := map[string]any{
		"id": id.Format(e.ID), "space_id": id.Format(e.SpaceID), "creator_id": id.Format(e.CreatorID),
		"title": e.Title, "description": e.Description, "start_at": start, "end_at": end,
		"timezone": e.Timezone, "recurrence": orNil(e.Recurrence), "room_id": nil, "location": orNil(e.Location),
		"cover": orNil(e.Cover), "capacity": nil, "on_discover": e.OnDiscover,
		"going_count": e.Counts.Going, "interested_count": e.Counts.Interested, "declined_count": e.Counts.Declined,
		"created_at": e.CreatedAt.UTC(), "updated_at": e.UpdatedAt.UTC(),
	}
	if e.RoomID != 0 {
		m["room_id"] = id.Format(e.RoomID)
	}
	if e.Capacity > 0 {
		m["capacity"] = e.Capacity
	}
	return m
}

func (e *SpaceEvent) marshal(now time.Time) json.RawMessage {
	b, _ := json.Marshal(e.JSON(now))
	return b
}

func validReminder(m *int) bool { return m == nil || slices.Contains(EventReminders, *m) }

// PublicEvent is an upcoming event as a Discover card shows it.
type PublicEvent struct {
	Title      string    `json:"title"`
	StartAt    time.Time `json:"start_at"`
	EndAt      time.Time `json:"end_at"`
	Recurrence string    `json:"recurrence,omitempty"`
}

// MaxPublicEvents is how many of them one card has.
const MaxPublicEvents = 3
