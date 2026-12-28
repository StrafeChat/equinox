package threads

import (
	"context"
	"errors"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Who is in a thread, across instances. The space's origin decides: a mirror asks it on behalf
// of its members and keeps a copy of the answer, because the view rule (a private thread is for
// its members), the thread's notifications and "joined" all read the local rows.

// The changes of membership a mirror asks an origin for.
const (
	OpJoin   = "thread.join"
	OpLeave  = "thread.leave"
	OpAdd    = "thread.member_add"
	OpRemove = "thread.member_remove"
)

// Federation is what other instances have to do with threads.
type Federation interface {
	// RemoteSpaceOrigin is the instance hosting a space, "" for one hosted here.
	RemoteSpaceOrigin(ctx context.Context, spaceID int64) string
	// AfterThreadMembersChanged tells the mirrors of a space hosted here who came and went.
	AfterThreadMembersChanged(ctx context.Context, room *rooms.Room, added []rooms.ThreadMember, removed []int64)
	// RemoteThreadMember asks the origin for one of the changes above as actorID, and applies
	// it here. spaces.ErrOriginLacksOperation from an origin that predates them.
	RemoteThreadMember(ctx context.Context, origin, op string, room *rooms.Room, actorID, targetID int64) error
}

// askOrigin does a change of membership at the thread's origin. asked is false when it is ours
// to make: a space hosted here, or an origin that keeps no account of a mirror's members, where
// the row here is all there is.
func (s *Service) askOrigin(ctx context.Context, op string, room *rooms.Room, actorID, targetID int64) (asked bool, err error) {
	if s.fed == nil {
		return false, nil
	}
	origin := s.fed.RemoteSpaceOrigin(ctx, *room.SpaceID)
	if origin == "" {
		return false, nil
	}
	err = s.fed.RemoteThreadMember(ctx, origin, op, room, actorID, targetID)
	if errors.Is(err, spaces.ErrOriginLacksOperation) {
		return false, nil
	}
	return true, err
}

// relayMembers tells the mirrors, if this space has any and is hosted here.
func (s *Service) relayMembers(ctx context.Context, room *rooms.Room, added []rooms.ThreadMember, removed []int64) {
	if s.fed == nil || len(added)+len(removed) == 0 || s.fed.RemoteSpaceOrigin(ctx, *room.SpaceID) != "" {
		return
	}
	s.fed.AfterThreadMembersChanged(ctx, room, added, removed)
}

func (s *Service) addMembers(ctx context.Context, room *rooms.Room, userIDs []int64) error {
	now := time.Now().UTC()
	add := make([]rooms.ThreadMember, 0, len(userIDs))
	for _, uid := range userIDs {
		add = append(add, rooms.ThreadMember{RoomID: room.ID, UserID: uid, JoinedAt: now})
	}
	added, _, err := s.changeMembers(ctx, room, add, nil)
	s.relayMembers(ctx, room, added, nil)
	return err
}

func (s *Service) removeMember(ctx context.Context, room *rooms.Room, userID int64) error {
	_, removed, err := s.changeMembers(ctx, room, nil, []int64{userID})
	s.relayMembers(ctx, room, nil, removed)
	return err
}

// ApplyMirrorMembers makes the copy of a mirrored thread's members what its origin says.
// complete: add is everyone in it, and whoever else is here has left.
func (s *Service) ApplyMirrorMembers(ctx context.Context, spaceID, threadID int64, add []rooms.ThreadMember, remove []int64, complete bool) error {
	room, err := s.loadThread(ctx, threadID)
	if err != nil {
		return err
	}
	if *room.SpaceID != spaceID {
		return ErrNotFound
	}
	if complete {
		have, err := s.rooms.ListThreadMemberIDs(ctx, threadID)
		if err != nil {
			return err
		}
		stay := make(map[int64]bool, len(add))
		for _, m := range add {
			stay[m.UserID] = true
		}
		for _, uid := range have {
			if !stay[uid] {
				remove = append(remove, uid)
			}
		}
	}
	_, _, err = s.changeMembers(ctx, room, add, remove)
	return err
}

// changeMembers writes who came and went and tells the clients here, and reports who that was:
// someone already in, or already gone, is no change.
func (s *Service) changeMembers(ctx context.Context, room *rooms.Room, add []rooms.ThreadMember, remove []int64) (added []rooms.ThreadMember, removed []int64, err error) {
	for _, m := range add {
		if member, _ := s.rooms.IsThreadMember(ctx, room.ID, m.UserID); member {
			continue
		}
		if err = s.rooms.AddThreadMember(ctx, room.ID, m.UserID, m.JoinedAt); err != nil {
			break
		}
		added = append(added, m)
	}
	leaving := make([]int64, 0, len(remove))
	for _, uid := range remove {
		member, merr := s.rooms.IsThreadMember(ctx, room.ID, uid)
		if merr != nil && err == nil {
			err = merr
		}
		if member {
			leaving = append(leaving, uid)
		}
	}
	// A private thread's events go to its members: newcomers count already, and those leaving
	// still do.
	var recipients recipientSet
	if len(added)+len(leaving) > 0 {
		recipients = s.recipients(ctx, room)
	}
	for _, uid := range leaving {
		if rerr := s.rooms.RemoveThreadMember(ctx, room.ID, uid); rerr != nil {
			if err == nil {
				err = rerr
			}
			continue
		}
		removed = append(removed, uid)
	}
	if len(added)+len(removed) == 0 {
		return nil, nil, err
	}
	n, _ := s.rooms.CountThreadMembers(ctx, room.ID)
	newcomers := make([]map[string]interface{}, 0, len(added))
	for _, m := range added {
		newcomers = append(newcomers, map[string]interface{}{"user_id": id.Format(m.UserID), "joined_at": m.JoinedAt})
		s.tellNewcomer(ctx, room, m.UserID)
	}
	gone := make([]string, 0, len(removed))
	for _, uid := range removed {
		gone = append(gone, id.Format(uid))
	}
	s.publishTo(ctx, room, recipients, "THREAD_MEMBERS_UPDATE", map[string]interface{}{
		"added_members": newcomers, "removed_member_ids": gone, "member_count": n,
	})
	for _, uid := range removed {
		s.publishToUser(ctx, uid, room, "THREAD_MEMBER_UPDATE", map[string]interface{}{"joined": false})
		if room.ThreadIsPrivate() {
			// Without Manage Threads, leaving a private thread is losing sight of it.
			if p, err := s.spaces.EffectiveChannelPermissions(ctx, uid, *room.SpaceID, room.ID); err == nil && !permissions.Has(p, permissions.PermViewRoom) {
				s.spaces.RoomClosedTo(ctx, *room.SpaceID, room.ID, uid)
			}
		}
	}
	return added, removed, err
}

// tellNewcomer gives someone the thread they are in now.
func (s *Service) tellNewcomer(ctx context.Context, room *rooms.Room, userID int64) {
	if room.ThreadIsPrivate() {
		// The origin says who is in a thread, and this instance's copy of the space who sees it.
		if _, err := s.viewerPerms(ctx, userID, room); err != nil {
			return
		}
		// Being added is how someone first learns of a private thread - Discord sends
		// THREAD_CREATE to the person added, so the client has the room to show. An archived one
		// is in nobody's live list.
		if t, err := s.thread(ctx, userID, room); err == nil && !room.ThreadIsArchived() {
			payload := s.threadJSON(t)
			// A client on a mirror keys an encrypted room by its identity at the origin.
			spaces.AttachFederation(payload, s.spaces.RoomFederations(ctx, []int64{room.ID})[room.ID])
			s.publishToUser(ctx, userID, room, "THREAD_CREATE", payload)
		}
	}
	s.publishToUser(ctx, userID, room, "THREAD_MEMBER_UPDATE", map[string]interface{}{"joined": true})
}

// MembersOf is who is in a thread, for relaying it.
func (s *Service) MembersOf(ctx context.Context, threadID int64) ([]rooms.ThreadMember, error) {
	return s.rooms.ListThreadMembers(ctx, threadID)
}

// ChangeMember is a change of membership asked for by another instance's member, of a thread in
// a space hosted here: every check a member here gets.
func (s *Service) ChangeMember(ctx context.Context, op string, actor *auth.User, spaceID, threadID, targetID int64) error {
	room, err := s.loadThread(ctx, threadID)
	if err != nil {
		return err
	}
	if *room.SpaceID != spaceID {
		return ErrNotFound
	}
	switch op {
	case OpJoin:
		return s.Join(ctx, actor.ID, threadID)
	case OpLeave:
		return s.Leave(ctx, actor.ID, threadID)
	case OpAdd:
		return s.AddMember(ctx, actor.ID, threadID, targetID)
	case OpRemove:
		return s.RemoveMember(ctx, actor.ID, threadID, targetID)
	}
	logger.Warn("threads", "unknown change of membership %q", op)
	return ErrNotFound
}
