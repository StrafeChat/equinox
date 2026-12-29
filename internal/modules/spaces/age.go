package spaces

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Age-restricted rooms and spaces (issue #90): for adults only. The mark is on a room, whose
// threads follow it, or on a space, where it covers every room. It is part of the one rule for who
// views a room (Snapshot.roomPermissions): someone whose account says they are younger than
// auth.AdultAge holds nothing there, whatever their roles, the owner included.
//
// Each instance judges its own people only (auth.User.Underage). A birthday never leaves it, and
// nothing tells a space's moderators whom the mark keeps out. The confirmation adults see first is
// the client's.
//
// All of it is the operator's to allow (AGE_RESTRICTED_ROOMS, off by default). On an instance that
// has it off nobody sees such a room, wherever it is hosted, and nothing here can be marked.

var (
	ErrUnderage         = errors.New("this is for people aged 18 and over")
	ErrUnderageManager  = errors.New("only someone aged 18 or over can change an age restriction")
	ErrAgeRestrictedOff = errors.New("this instance does not show age-restricted rooms or spaces")
)

type ageUsers interface {
	GetByIDs(ctx context.Context, ids []int64) ([]*auth.User, error)
}

// ShowsAgeRestricted reports whether the operator allows age-restricted rooms at all.
func (s *Service) ShowsAgeRestricted() bool { return s.cfg != nil && s.cfg.Flags.AgeRestricted }

// ages answers whether people are kept out of age-restricted rooms, reading each once. It outlives the request it was made
// for, since a snapshot does: republishViewChanges uses the one from before a change afterwards.
type ages struct {
	ctx   context.Context
	off   bool // everyone is
	users ageUsers
	mu    sync.Mutex
	known map[int64]bool
}

func (s *Service) ages(ctx context.Context) *ages {
	return &ages{ctx: context.WithoutCancel(ctx), off: !s.ShowsAgeRestricted(), users: s.userRepo, known: map[int64]bool{}}
}

// keepsOut is true for anyone who cannot be read: a restricted room stays closed on any doubt.
func (a *ages) keepsOut(userID int64) bool {
	if a == nil || a.off {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.known[userID]; !ok {
		a.read([]int64{userID})
	}
	is, ok := a.known[userID]
	return is || !ok
}

func (a *ages) load(members []SpaceMember) {
	if a == nil || a.off {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var missing []int64
	for i := range members {
		if _, ok := a.known[members[i].UserID]; !ok {
			missing = append(missing, members[i].UserID)
		}
	}
	a.read(missing)
}

func (a *ages) read(ids []int64) {
	if len(ids) == 0 || a.users == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	list, err := a.users.GetByIDs(ctx, ids)
	if err != nil {
		logger.Warn("spaces", "could not read ages, treating %d people as underage: %v", len(ids), err)
		return
	}
	for _, u := range list {
		if u != nil {
			a.known[u.ID] = u.Underage()
		}
	}
}

// ageRestricted reports whether a room is for adults only: marked itself, a marked room's thread,
// or in a marked space.
func (snap *Snapshot) ageRestricted(roomID int64) bool {
	if snap.AgeRestricted {
		return true
	}
	m := snap.Meta[roomID]
	return m.AgeRestricted || (m.Thread && snap.Meta[m.ParentID].AgeRestricted)
}

// ageKeepsOut reports whether a room's age restriction keeps someone out.
func (snap *Snapshot) ageKeepsOut(roomID, userID int64) bool {
	return snap.ageRestricted(roomID) && snap.ages.keepsOut(userID)
}

func (snap *Snapshot) restrictsAnything() bool {
	if snap.AgeRestricted {
		return true
	}
	for _, m := range snap.Meta {
		if m.AgeRestricted {
			return true
		}
	}
	return false
}

// RoomAgeRestricted is ageRestricted for a caller without a snapshot.
func (s *Service) RoomAgeRestricted(ctx context.Context, room *rooms.Room) (bool, error) {
	if room == nil || room.SpaceID == nil {
		return false, nil
	}
	if room.IsAgeRestricted() {
		return true, nil
	}
	if room.Type == rooms.TypeThread && room.ParentID != nil {
		parent, err := s.roomRepo.GetByID(ctx, *room.ParentID)
		if err != nil || parent.IsAgeRestricted() {
			return err == nil, err
		}
	}
	sp, err := s.repo.GetByID(ctx, *room.SpaceID)
	if err != nil || sp == nil {
		return false, err
	}
	return sp.AgeRestricted, nil
}

// checkAge refuses to let someone into an age-restricted space.
func (s *Service) checkAge(ctx context.Context, userID int64) error {
	if !s.ShowsAgeRestricted() {
		return ErrAgeRestrictedOff
	}
	return s.refuseUnderage(ctx, userID, ErrUnderage)
}

// checkAgeMark refuses someone who may not set or remove an age restriction. Removing one is
// allowed where they are off, or a space marked before would stay closed. Asked before anything is
// forwarded to a space's origin, which cannot know.
func (s *Service) checkAgeMark(ctx context.Context, actorID int64, on bool) error {
	if on && !s.ShowsAgeRestricted() {
		return ErrAgeRestrictedOff
	}
	return s.refuseUnderage(ctx, actorID, ErrUnderageManager)
}

// refuseUnderage is refusal when the account is one of this instance's and too young.
func (s *Service) refuseUnderage(ctx context.Context, userID int64, refusal error) error {
	u, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	if u.Underage() {
		return refusal
	}
	return nil
}
