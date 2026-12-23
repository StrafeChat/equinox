package export

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Place is a room the person may have written in, as the archive names it.
type Place struct {
	id    int64
	typ   int
	space int64

	ID      string `json:"id"`
	Type    string `json:"type"`
	SpaceID string `json:"space_id,omitempty"`
	Space   string `json:"space,omitempty"`
	// Name is empty for a PM, and for a room the person can no longer see: their messages
	// there are still theirs, its name is not.
	Name string `json:"name,omitempty"`
	// People are the others in a PM or group PM.
	People   []Person   `json:"people,omitempty"`
	JoinedAt *time.Time `json:"joined_at,omitempty"`
	Muted    bool       `json:"muted,omitempty"`
	// Notify is the room's notification setting as the API has it (0 is the default).
	Notify int `json:"notify_mode,omitempty"`
}

// Person is somebody else, by the name they go by in public.
type Person struct {
	ID          string `json:"id"`
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	// Nickname is what the archive's owner calls them.
	Nickname string `json:"nickname,omitempty"`
}

var roomTypes = map[int]string{
	rooms.TypePM: "pm", rooms.TypeGroupPM: "group_pm", rooms.TypeSpaceText: "text",
	rooms.TypeSpaceVoice: "voice", rooms.TypeThread: "thread",
}

// people looks accounts up, in the order given. One that no longer exists keeps its id alone.
func (s *Service) people(ctx context.Context, ids []int64) ([]Person, error) {
	out := make([]Person, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	found, err := s.src.Users.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*auth.User, len(found))
	for _, u := range found {
		if u != nil && !u.IsDeleted() {
			byID[u.ID] = u
		}
	}
	for _, uid := range ids {
		p := Person{ID: id.Format(uid)}
		if u := byID[uid]; u != nil {
			p.Username, p.DisplayName = u.Username, u.DisplayName
			if u.IsRemote() {
				p.Username += "@" + u.HomeDomain
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// places lists every room this instance can still connect the person with: their PMs and group
// PMs, and every room and thread of the spaces they are in or have been active in. A group PM
// they left leaves no trace to find it by.
func (s *Service) places(ctx context.Context, u *auth.User) ([]*Place, error) {
	rows, err := s.src.Rooms.ListByUser(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	rowOf := make(map[int64]rooms.RoomRow, len(rows))
	seen := map[int64]bool{}
	var ids []int64
	add := func(roomID int64) {
		if !seen[roomID] {
			seen[roomID] = true
			ids = append(ids, roomID)
		}
	}
	for _, r := range rows {
		rowOf[r.RoomID] = r
		add(r.RoomID)
	}
	threads, err := s.src.Rooms.ListUserThreadIDs(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	joined := map[int64]bool{}
	for _, t := range threads {
		joined[t] = true
		add(t)
	}
	spaceIDs, err := s.src.Spaces.AccountSpaceIDs(ctx, u.ID, u.Spaces)
	if err != nil {
		return nil, err
	}
	visible := map[int64]bool{}
	names := map[int64]string{}
	for _, sid := range spaceIDs {
		sp, err := s.src.SpaceRows.GetByID(ctx, sid)
		if err != nil {
			return nil, err
		}
		if sp == nil {
			continue // deleted, and still on the account's list
		}
		names[sid] = sp.Name
		list, err := s.src.Rooms.ListBySpace(ctx, sid)
		if err != nil {
			return nil, err
		}
		for _, r := range list {
			add(r.RoomID)
		}
		seeing, _, err := s.src.Spaces.VisibleSpaceRooms(ctx, u.ID, sid)
		if err != nil {
			return nil, err
		}
		for _, r := range seeing {
			visible[r.ID] = true
		}
	}

	found, err := s.src.Rooms.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out []*Place
	for _, r := range found {
		if r == nil || roomTypes[r.Type] == "" {
			continue
		}
		p := &Place{id: r.ID, typ: r.Type, ID: id.Format(r.ID), Type: roomTypes[r.Type]}
		if row, ok := rowOf[r.ID]; ok {
			p.Muted, p.Notify = row.IsMuted(s.now()), row.NotifyMode
			if !row.JoinedAt.IsZero() {
				p.JoinedAt = &row.JoinedAt
			}
		}
		if r.SpaceID != nil {
			p.space, p.SpaceID = *r.SpaceID, id.Format(*r.SpaceID)
			if name, ok := names[p.space]; ok {
				p.Space = name
				// An archived thread is never in the visible list; it shows to whoever sees
				// its parent, or is in it when it is private.
				archived := r.Type == rooms.TypeThread && r.ParentID != nil && visible[*r.ParentID] &&
					(!r.ThreadIsPrivate() || joined[r.ID])
				if visible[r.ID] || archived {
					p.Name = r.Name
				}
			}
		} else {
			p.Name = r.Name
			with, err := s.src.Rooms.GetParticipants(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			others := with[:0:0]
			for _, uid := range with {
				if uid != u.ID {
					others = append(others, uid)
				}
			}
			if p.People, err = s.people(ctx, others); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.space == 0) != (b.space == 0) {
			return a.space == 0
		}
		if a.space != b.space {
			return strings.ToLower(a.Space)+a.SpaceID < strings.ToLower(b.Space)+b.SpaceID
		}
		return a.id < b.id
	})
	return out, nil
}
