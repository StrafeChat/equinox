package spaces

import (
	"context"
	"errors"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// ErrInvalidRetention: not a number of days messages can be kept for.
var ErrInvalidRetention = errors.New("messages can be kept for 1 to 3650 days")

// noteRetention puts the space on the list the deleting job goes through, ahead of the setting itself:
// a space on it with nothing to do is dropped from it later, one missing from it would be overlooked.
func (s *Service) noteRetention(ctx context.Context, spaceID int64, days int) error {
	if days <= 0 {
		return nil
	}
	return s.roomRepo.AddRetentionSpace(ctx, spaceID)
}

// RoomRetention is a room's rule as it stands now, read afresh: people change their minds.
func (s *Service) RoomRetention(ctx context.Context, roomID int64) (*rooms.Room, rooms.Retention, error) {
	room, err := s.roomRepo.GetByID(ctx, roomID)
	if err != nil || room == nil || room.SpaceID == nil {
		return nil, rooms.Retention{}, err
	}
	sp, err := s.repo.GetByID(ctx, *room.SpaceID)
	if err != nil || sp == nil {
		return nil, rooms.Retention{}, err
	}
	var parent *rooms.Room
	if room.Type == rooms.TypeThread && room.ParentID != nil {
		if parent, err = s.roomRepo.GetByID(ctx, *room.ParentID); err != nil {
			return nil, rooms.Retention{}, err
		}
	}
	return room, rooms.RetentionFor(room, parent, rooms.Retention{Days: sp.RetentionDays, Since: sp.RetentionAt}), nil
}

// RetentionRooms are the space's rooms and threads whose old messages are to go. A space that has no
// rule left, was deleted or is hosted elsewhere comes off the list.
func (s *Service) RetentionRooms(ctx context.Context, spaceID int64) ([]*rooms.Room, error) {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if sp == nil || s.mirrorOrigin(ctx, spaceID) != "" {
		return nil, s.roomRepo.DropRetentionSpace(ctx, spaceID)
	}
	rows, err := s.roomRepo.ListBySpace(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.RoomID)
	}
	list, err := s.roomRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*rooms.Room, len(list))
	for _, room := range list {
		if room != nil {
			byID[room.ID] = room
		}
	}
	base := rooms.Retention{Days: sp.RetentionDays, Since: sp.RetentionAt}
	now := time.Now().UTC()
	inUse := sp.RetentionDays > 0 || now.Sub(sp.RetentionAt) < rooms.RetentionGrace
	var out []*rooms.Room
	for _, room := range byID {
		var parent *rooms.Room
		if room.ParentID != nil {
			parent = byID[*room.ParentID]
		}
		// A rule changed only just may be from after this read, so it keeps the space listed too.
		if room.RetentionDays > 0 || (room.RetentionAt != nil && now.Sub(*room.RetentionAt) < rooms.RetentionGrace) {
			inUse = true
		}
		if _, due := rooms.RetentionFor(room, parent, base).Cutoff(now); due {
			out = append(out, room)
		}
	}
	if !inUse {
		return nil, s.roomRepo.DropRetentionSpace(ctx, spaceID)
	}
	return out, nil
}
