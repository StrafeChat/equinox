package voice

import (
	"context"
	"errors"
	"time"

	"github.com/livekit/protocol/livekit"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// A stage room (rooms.Room.Stage) is a voice room where everyone arrives in the audience. The
// audience hears and sees the stage and can send nothing: LiveKit is told so, whatever the
// client does. Someone in the audience raises a hand; a moderator - whoever holds Mute Members
// in the room - brings them on stage, invites someone who did not ask, and moves people back.
//
// The permissions only ever narrow further. Speak is what lets a member ask, be invited and be
// on stage at all, so taking it away takes them off; Video is needed on stage as anywhere.
//
// Nobody's microphone opens because of what somebody else did: a person who did not raise a
// hand has to accept an invitation, and everyone goes on stage muted. A bot has no hand to
// raise and nobody to ask, so a moderator puts it on stage directly.

var (
	ErrNotStage = errors.New("this room is not a stage")
	// ErrNotInvited refuses going on stage without an invitation (and without being a moderator).
	ErrNotInvited = errors.New("a moderator has to bring you on stage")
	// ErrCannotSpeak refuses bringing up a member whose permissions do not let them speak there.
	ErrCannotSpeak = errors.New("that member does not have permission to speak in this room")
)

// onAir reports whether st may publish as far as the kind of room goes: always in an ordinary
// voice room, only on stage in a stage room. Permissions come on top.
func onAir(room *rooms.Room, st *State) bool {
	return !room.IsStage() || st.Speaker
}

// suppressed is what State.Suppress should be: this member has no microphone here.
func suppressed(room *rooms.Room, st *State, perms Perms) bool {
	return !perms.Speak || !onAir(room, st)
}

// grantedSources is what LiveKit lets this member publish.
func grantedSources(room *rooms.Room, st *State, perms Perms) []livekit.TrackSource {
	air := onAir(room, st)
	return sourcesFor(perms.Speak && air, perms.Video && air, st.Mute)
}

// leaveStage puts a state back in the audience with nothing pending.
func (st *State) leaveStage() {
	st.Speaker, st.Invited, st.HandRaisedAt = false, false, nil
}

// pushGrant tells the room's LiveKit what st may send and hear now, and mutes what it is
// sending and may not any more.
func (s *Service) pushGrant(ctx context.Context, room *rooms.RoomWithParticipants, st *State, perms Perms, stopMic, stopVideo bool) {
	lk, _, err := s.lkForRoom(ctx, room.ID)
	if err != nil || lk == nil {
		logger.Warn("voice", "set permission for %s: no media server for room %d: %v", st.Identity(), room.ID, err)
		return
	}
	name := RoomName(room.ID)
	if err := lk.SetPermission(ctx, name, st.Identity(), !st.Deaf, grantedSources(&room.Room, st, perms)); err != nil {
		logger.Warn("voice", "set permission for %s: %v", st.Identity(), err)
	}
	var stop []livekit.TrackSource
	if stopMic {
		stop = append(stop, livekit.TrackSource_MICROPHONE)
	}
	if stopVideo {
		stop = append(stop, livekit.TrackSource_CAMERA, livekit.TrackSource_SCREEN_SHARE, livekit.TrackSource_SCREEN_SHARE_AUDIO)
	}
	for _, src := range stop {
		if err := lk.MuteSource(ctx, name, st.Identity(), src); err != nil {
			logger.Warn("voice", "stop %s of %s: %v", src, st.Identity(), err)
		}
	}
}

// Stage raises or lowers a hand, and moves people between the audience and the stage. The
// target is the actor themselves or, for a moderator, anyone in the room.
func (s *Service) Stage(ctx context.Context, actor *auth.User, roomID, targetID int64, in StageInput) error {
	if in.Hand == nil && in.Speaker == nil {
		return spaces.ErrNothingToPatch
	}
	room, err := s.rooms.GetRoom(ctx, actor.ID, roomID)
	if err != nil {
		return err
	}
	if !room.IsStage() || room.SpaceID == nil {
		return ErrNotStage
	}
	if origin := s.remoteOrigin(room); origin != "" {
		// Ahead of anything read here, as in Moderate: the origin's word is the only one.
		return s.fed.StageRemoteVoice(ctx, origin, room, actor, targetID, in)
	}
	self := actor.ID == targetID
	actorPerms, err := s.PermsFor(ctx, actor.ID, &room.Room)
	if err != nil {
		return err
	}
	moderator := actorPerms.MuteMembers
	if !self && !moderator {
		return ErrMissingPerm
	}
	defer s.store.Lock(ctx, roomID, targetID)()
	st, err := s.store.GetState(ctx, roomID, targetID)
	if err != nil {
		return err
	}
	if st == nil {
		if self {
			return ErrNotInVoice
		}
		return ErrTargetNotInVoice
	}
	perms := actorPerms
	if !self {
		if perms, err = s.PermsFor(ctx, targetID, &room.Room); err != nil {
			return err
		}
	}
	old := *st

	if in.Hand != nil {
		switch {
		case !*in.Hand:
			st.HandRaisedAt = nil
		case !self:
			return ErrMissingPerm // nobody asks to speak for someone else
		case !perms.Speak:
			return ErrMissingPerm
		case !st.Speaker && st.HandRaisedAt == nil:
			now := time.Now().UTC()
			st.HandRaisedAt = &now
		}
	}
	if in.Speaker != nil {
		switch up := *in.Speaker; {
		case !up:
			st.leaveStage()
		case st.Speaker:
		case !perms.Speak && self:
			return ErrMissingPerm
		case !perms.Speak:
			return ErrCannotSpeak
		case self && !st.Invited && !moderator:
			return ErrNotInvited
		case self, st.HandRaisedAt != nil, st.User != nil && st.User.Bot:
			st.leaveStage()
			st.Speaker = true
			if st.User == nil || !st.User.Bot {
				st.SelfMute = true
			}
		default:
			st.Invited = true
		}
	}
	// Sending the owner back to the audience is moderating them; asking them up is not.
	if !self && (old.Speaker && !st.Speaker || old.HandRaisedAt != nil && st.HandRaisedAt == nil && !st.Speaker) {
		if err := s.canModerate(ctx, actor.ID, *room.SpaceID, targetID); err != nil {
			return err
		}
	}
	if old.Speaker == st.Speaker && old.Invited == st.Invited && (old.HandRaisedAt == nil) == (st.HandRaisedAt == nil) {
		return nil
	}

	st.Suppress = suppressed(&room.Room, st, perms)
	if old.Speaker && !st.Speaker {
		st.SelfVideo, st.SelfStream = false, false
		// LiveKit first: whoever reads "in the audience" must be able to rely on it.
		s.pushGrant(ctx, room, st, perms, true, true)
	}
	if err := s.store.PutState(ctx, st); err != nil {
		return err
	}
	if st.Speaker && !old.Speaker {
		// Before the event, so a client told it is on stage can publish at once.
		s.pushGrant(ctx, room, st, perms, false, false)
	}
	s.publishChange(ctx, room, st, StateChange{Reason: "stage"})

	if !self {
		changes := map[string]spaces.AuditChange{"room_id": {New: id.Format(room.ID)}}
		if old.Speaker != st.Speaker {
			changes["speaker"] = spaces.AuditChange{Old: old.Speaker, New: st.Speaker}
		} else if old.Invited != st.Invited {
			changes["invited"] = spaces.AuditChange{Old: old.Invited, New: st.Invited}
		}
		if len(changes) > 1 { // lowering a hand is housekeeping, not something done to a member
			s.spaces.RecordAudit(ctx, *room.SpaceID, actor.ID, spaces.AuditMemberStage, id.Format(targetID), changes, "")
		}
	}
	return nil
}
