package voice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/webhook"
	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

var (
	ErrDisabled            = errors.New("voice is not configured on this instance")
	ErrNotVoiceRoom        = errors.New("this room has no voice")
	ErrNotInVoice          = errors.New("not connected to a voice room")
	ErrTargetNotInVoice    = errors.New("that member is not in a voice room of this space")
	ErrRoomFull            = errors.New("voice room is full")
	ErrMissingPerm         = errors.New("missing permission")
	ErrNoCall              = errors.New("no call in this room")
	ErrInvalidTarget       = errors.New("invalid target room")
	ErrCannotModerateOwner = errors.New("cannot moderate the space owner")
	ErrOfficialNoCalls     = errors.New("this is an official conversation and cannot hold a call")
	// ErrRecipientDeleted refuses a call in a PM whose other account no longer exists.
	ErrRecipientDeleted = errors.New("this account no longer exists")
	// ErrBotRoom refuses a bot a PM call, which has no place for one. A space voice room is
	// open to it wherever the space is hosted; its media keys go only to people this
	// instance has in the same voice room (the key gate in routes/devices.go).
	ErrBotRoom = errors.New("bots can only join the voice rooms of spaces")
)

// Gateway event names.
const (
	EventVoiceStateUpdate = "VOICE_STATE_UPDATE"
	EventCallCreate       = "CALL_CREATE"
	EventCallUpdate       = "CALL_UPDATE"
	EventCallDelete       = "CALL_DELETE"
)

// System message types posted in PM / group PM rooms.
const (
	SystemCallStarted = "call_started"
	SystemCallEnded   = "call_ended"
)

// reconcileEvery is how often abandoned states (a token that never connected, a
// LiveKit restart, a lost webhook) are swept; reconcileGrace is how long a fresh token
// gets to show up before it counts as abandoned.
const (
	reconcileEvery = 30 * time.Second
	reconcileGrace = 45 * time.Second
)

type Service struct {
	store  *Store
	lk     *LiveKit
	pool   *LiveKitPool
	router *cluster.ScyllaVoiceRouter
	rooms  *rooms.Service
	spaces *spaces.Service
	users  auth.UserRepository
	redis  *redis.Client
	cfg    *config.Config
	// onSystemEvent posts "call started" / "call ended" messages in PM rooms.
	onSystemEvent rooms.OnRoomSystemEvent
	// fed is the federation engine; nil when this instance doesn't federate.
	fed Federator
}

func NewService(store *Store, lk *LiveKit, roomSvc *rooms.Service, spaceSvc *spaces.Service, users auth.UserRepository, rdb *redis.Client, cfg *config.Config, onSystemEvent rooms.OnRoomSystemEvent) *Service {
	s := &Service{
		store:         store,
		lk:            lk,
		router:        cluster.ScyllaVoiceRoutingAuthority(),
		rooms:         roomSvc,
		spaces:        spaceSvc,
		users:         users,
		redis:         rdb,
		cfg:           cfg,
		onSystemEvent: onSystemEvent,
	}
	if cfg != nil && cfg.Voice.Enabled {
		s.pool = NewLiveKitPool(cfg.Voice, s.region())
		if s.lk == nil {
			s.lk = s.pool.Default()
		}
	}
	return s
}

// SetRouter overrides the Scylla voice router (used in tests).
func (s *Service) SetRouter(r *cluster.ScyllaVoiceRouter) { s.router = r }

// SetPool overrides the regional LiveKit pool (used in tests).
func (s *Service) SetPool(p *LiveKitPool) {
	s.pool = p
	if s.lk == nil && p != nil {
		s.lk = p.Default()
	}
}

func (s *Service) defaultLK() *LiveKit {
	if s.pool != nil && s.pool.Default() != nil {
		return s.pool.Default()
	}
	return s.lk
}

func (s *Service) lkForRegion(region string) (*LiveKit, bool) {
	if s.pool != nil {
		return s.pool.ForRegion(region)
	}
	return s.lk, s.lk != nil
}

func (s *Service) lkForRoom(ctx context.Context, roomID int64) (*LiveKit, *cluster.VoiceRoomRoute, error) {
	if s.router != nil {
		route, err := s.router.Get(ctx, roomID)
		if err != nil {
			return nil, nil, err
		}
		if route != nil {
			lk, ok := s.lkForRegion(route.Region)
			if !ok {
				return nil, route, ErrVoiceRegionUnavailable
			}
			return lk, route, nil
		}
	}
	lk := s.defaultLK()
	if lk == nil {
		return nil, nil, ErrDisabled
	}
	return lk, nil, nil
}

func (s *Service) releaseRouteIfEmpty(ctx context.Context, roomID int64) {
	if s.router == nil {
		return
	}
	states, err := s.store.RoomStates(ctx, roomID)
	if err != nil || len(states) > 0 {
		return
	}
	route, err := s.router.Get(ctx, roomID)
	if err != nil || route == nil {
		return
	}
	if _, err := s.router.Release(ctx, roomID, route.Generation); err != nil {
		logger.Warn("voice", "release voice route for room %d: %v", roomID, err)
	}
}

func (s *Service) receiveWebhook(r *http.Request) (*livekit.WebhookEvent, error) {
	if s.pool != nil {
		return s.pool.ReceiveWebhook(r)
	}
	if s.lk == nil {
		return nil, ErrDisabled
	}
	return s.lk.ReceiveWebhook(r)
}

func (s *Service) region() string {
	if s.cfg == nil || s.cfg.Stargate.Region == "" {
		return "default"
	}
	return s.cfg.Stargate.Region
}

func newSessionID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// PermsFor is the voice slice of userID's effective permissions in room. PM and group
// PM participants can always connect, speak and share video; nobody moderates there.
func (s *Service) PermsFor(ctx context.Context, userID int64, room *rooms.Room) (Perms, error) {
	if room.SpaceID == nil {
		return Perms{Connect: true, Speak: true, Video: true, VAD: true}, nil
	}
	mask, err := s.spaces.EffectiveChannelPermissions(ctx, userID, *room.SpaceID, room.ID)
	if err != nil {
		return Perms{}, err
	}
	return voicePerms(mask), nil
}

func voicePerms(mask int64) Perms {
	has := func(bit int64) bool { return permissions.Has(mask, bit) }
	return Perms{
		Connect:       has(permissions.PermConnect),
		Speak:         has(permissions.PermSpeak),
		Video:         has(permissions.PermVideo),
		MuteMembers:   has(permissions.PermMuteMembers),
		DeafenMembers: has(permissions.PermDeafenMembers),
		MoveMembers:   has(permissions.PermMoveMembers),
		VAD:           has(permissions.PermUseVAD),
		Priority:      has(permissions.PermPrioritySpeaker),
	}
}

// isOfficialPM reports whether room is a 1:1 PM with the instance's official account. That
// conversation is one-way (messages.ErrSystemReadOnly refuses replies): nobody is there to
// answer a call, and the account holds no E2EE keys a call could be encrypted to.
func (s *Service) isOfficialPM(ctx context.Context, room *rooms.RoomWithParticipants, userID int64) bool {
	if room.Type != rooms.TypePM || s.users == nil {
		return false
	}
	for _, pid := range room.ParticipantIDs {
		if pid == userID {
			continue
		}
		if u, err := s.users.GetByID(ctx, pid); err == nil && u != nil && u.System {
			return true
		}
	}
	return false
}

// pmPartnerDeleted reports whether room is a 1:1 PM whose other participant no longer
// exists (no row - a local account an administrator deleted - or a tombstoned shadow). The
// PM stays readable, but nobody is there to call, as nobody is there to message.
func (s *Service) pmPartnerDeleted(ctx context.Context, room *rooms.RoomWithParticipants, userID int64) bool {
	if room.Type != rooms.TypePM || s.users == nil {
		return false
	}
	for _, pid := range room.ParticipantIDs {
		if pid == userID {
			continue
		}
		if u, err := s.users.GetByID(ctx, pid); err == nil && (u == nil || u.IsDeleted()) {
			return true
		}
	}
	return false
}

// checkCapacity applies the same limit to joins and moderator moves. The
// member being moved must be able to rejoin and get a token in the new room.
func (s *Service) checkCapacity(ctx context.Context, room *rooms.RoomWithParticipants, userID int64, perms Perms) (int, error) {
	others, err := s.store.RoomStates(ctx, room.ID)
	if err != nil {
		return 0, err
	}
	othersCount := 0
	for _, st := range others {
		if st.UserID != userID {
			othersCount++
		}
	}
	// The member's own Move Members permission bypasses the room limit.
	if room.Type == rooms.TypeSpaceVoice && room.UserLimit > 0 && othersCount >= room.UserLimit && !perms.MoveMembers {
		return 0, ErrRoomFull
	}
	return othersCount, nil
}

// Join issues a token for room and records the user's voice state there. Joining while
// connected elsewhere leaves that room first (one voice connection per user, like
// Discord); joining the room one is already in re-issues the token (used after a
// reconnect is refused, and after a moderator move).
func (s *Service) Join(ctx context.Context, user *auth.User, roomID int64, in JoinInput) (*JoinResult, error) {
	room, err := s.rooms.GetRoom(ctx, user.ID, roomID)
	if err != nil {
		return nil, err
	}
	if !room.IsVoice() {
		return nil, ErrNotVoiceRoom
	}
	if user.Bot && room.Type != rooms.TypeSpaceVoice {
		return nil, ErrBotRoom
	}
	if s.isOfficialPM(ctx, room, user.ID) {
		return nil, ErrOfficialNoCalls
	}
	if s.pmPartnerDeleted(ctx, room, user.ID) {
		return nil, ErrRecipientDeleted
	}
	// A call across a block is refused like a message across one: the blocked side must
	// not be able to ring, or even be listed as connected to, the person who blocked them.
	if room.Type == rooms.TypePM {
		for _, pid := range room.ParticipantIDs {
			if pid == user.ID {
				continue
			}
			if blocked, err := s.rooms.BlockedBetween(ctx, user.ID, pid); err != nil {
				return nil, err
			} else if blocked {
				return nil, rooms.ErrBlocked
			}
		}
	}
	perms, err := s.PermsFor(ctx, user.ID, &room.Room)
	if err != nil {
		return nil, err
	}
	if !perms.Connect {
		return nil, ErrMissingPerm
	}
	if origin := s.remoteOrigin(room); origin != "" {
		// Not our call to host: the origin instance mints the token and owns the state.
		return s.joinViaOrigin(ctx, user, room, origin, in)
	}
	prev, err := s.store.GetState(ctx, roomID, user.ID)
	if err != nil {
		return nil, err
	}
	othersCount, err := s.checkCapacity(ctx, room, user.ID, perms)
	if err != nil {
		return nil, err
	}
	if cur, ok, _ := s.store.UserRoom(ctx, user.ID); ok && cur != roomID {
		if err := s.leave(ctx, user.ID, cur, true); err != nil {
			logger.Err("voice", err, map[string]any{"user_id": user.ID, "room_id": cur})
		}
	}

	now := time.Now().UTC()
	session := newSessionID()
	st := &State{
		UserID:    user.ID,
		RoomID:    roomID,
		SessionID: session,
		Ident:     s.identityFor(room, user, session),
		SelfMute:  in.SelfMute,
		SelfDeaf:  in.SelfDeaf,
		Priority:  perms.Priority,
		JoinedAt:  now,
		IssuedAt:  now,
		User:      summaryOf(user),
	}
	if room.SpaceID != nil {
		st.SpaceID = *room.SpaceID
	}
	lk := s.defaultLK()
	var route *cluster.VoiceRoomRoute
	if s.router != nil {
		var assignErr error
		route, _, assignErr = s.router.AssignOrGet(ctx, roomID, s.region())
		if assignErr != nil {
			return nil, assignErr
		}
		var ok bool
		lk, ok = s.lkForRegion(route.Region)
		if !ok {
			if othersCount == 0 && route.Region != s.region() {
				if nextRoute, moved, ferr := s.router.Failover(ctx, roomID, route.Generation, s.region()); ferr == nil && moved {
					route = nextRoute
					lk, ok = s.lkForRegion(route.Region)
				}
			}
			if !ok {
				return nil, ErrVoiceRegionUnavailable
			}
		}
	}
	if lk == nil {
		return nil, ErrDisabled
	}

	if prev != nil {
		// Same room again: keep what a moderator did to them and when they arrived, and
		// drop the old LiveKit participant so there is one connection per person.
		st.Mute, st.Deaf, st.JoinedAt = prev.Mute, prev.Deaf, prev.JoinedAt
		st.SelfVideo, st.SelfStream = false, false
		_ = lk.RemoveParticipant(ctx, RoomName(roomID), prev.Identity())
	} else if room.SpaceID != nil {
		// A server mute or deafen outlives the connection it was applied in: it is the
		// moderator's to lift, not the member's to escape by disconnecting and rejoining
		// (or by hopping through another voice room).
		if mute, deaf, err := s.store.ModFlags(ctx, *room.SpaceID, user.ID); err == nil {
			st.Mute, st.Deaf = mute, deaf
		}
	}
	if room.IsStage() && perms.Speak {
		if prev != nil {
			st.Speaker, st.Invited, st.HandRaisedAt = prev.Speaker, prev.Invited, prev.HandRaisedAt
		} else if s.store.TakeSeat(ctx, roomID, user.ID) {
			// Back within moments of losing their connection: still on stage, but muted, as
			// anyone is who goes on it.
			st.Speaker, st.SelfMute = true, st.SelfMute || !user.Bot
		}
	}
	st.Suppress = suppressed(&room.Room, st, perms)
	if err := s.store.PutState(ctx, st); err != nil {
		return nil, err
	}
	if prev == nil {
		s.publishChange(ctx, room, st, StateChange{Reason: "joined", ArrivalID: st.SessionID})
	} else {
		s.publishChange(ctx, room, st, StateChange{Reason: "reconnected"})
	}

	roomName := RoomName(roomID)
	if err := lk.EnsureRoom(ctx, roomName); err != nil {
		recovered := false
		if s.router != nil && route != nil && othersCount == 0 && route.Region != s.region() {
			if localLK, ok := s.lkForRegion(s.region()); ok {
				if nextRoute, moved, ferr := s.router.Failover(ctx, roomID, route.Generation, s.region()); ferr == nil && moved {
					if rerr := localLK.EnsureRoom(ctx, roomName); rerr == nil {
						lk = localLK
						route = nextRoute
						recovered = true
					}
				}
			}
		}
		if !recovered {
			_ = s.store.DeleteState(ctx, roomID, user.ID)
			s.publishState(ctx, room, st, true)
			s.releaseRouteIfEmpty(ctx, roomID)
			return nil, err
		}
	}
	token, err := lk.Token(st.Identity(), displayName(user), roomName, !st.Deaf, grantedSources(&room.Room, st, perms))
	if err != nil {
		return nil, err
	}

	var call *Call
	if room.Type == rooms.TypePM || room.Type == rooms.TypeGroupPM {
		call = s.joinCall(ctx, room, user, othersCount == 0 && prev == nil)
	}
	states, _ := s.store.RoomStates(ctx, roomID)
	bitrate := room.Bitrate
	if bitrate == 0 {
		bitrate = rooms.DefaultVoiceBitrate
	}
	voiceRegion := s.region()
	if route != nil && route.Region != "" {
		voiceRegion = route.Region
	}
	return &JoinResult{
		URL:      lk.PublicURL(),
		Token:    token,
		Region:   voiceRegion,
		RoomName: roomName,
		State:    st,
		States:   states,
		Bitrate:  bitrate,
		Call:     call.View(),
	}, nil
}

// OnSpaceMemberRemoved is what the spaces module calls once a member row is gone (kick,
// ban, leave): their voice connection in that space ends - they are no longer entitled to
// hear it, nor to receive the media keys the remaining members rotate to - and the server
// mute/deafen the space kept on them is forgotten.
func (s *Service) OnSpaceMemberRemoved(ctx context.Context, spaceID, userID int64) {
	defer func() {
		if err := s.store.SetModFlags(ctx, spaceID, userID, false, false); err != nil {
			logger.Warn("voice", "clear server mute for %d: %v", userID, err)
		}
	}()
	cur, ok, err := s.store.UserRoom(ctx, userID)
	if err != nil || !ok {
		return
	}
	st, err := s.store.GetState(ctx, cur, userID)
	if err != nil || st == nil {
		return
	}
	// The room decides, not the state: a mirror's older rows say nothing about their space.
	room, err := s.rooms.LoadRoom(ctx, cur)
	switch {
	case err != nil:
		if st.SpaceID != spaceID {
			return
		}
	case room.SpaceID == nil || *room.SpaceID != spaceID:
		return
	case s.remoteOrigin(room) != "":
		// The origin already ended the connection; leave() would ask it to, in the name of a
		// user who may not be this instance's to speak for.
		if err := s.ApplyRemoteVoiceState(ctx, room, st, StateChange{Reason: "left"}, 0); err != nil {
			logger.Err("voice", err, map[string]any{"user_id": userID, "room_id": cur, "stage": "mirror member removed"})
		}
		return
	}
	if err := s.leave(ctx, userID, cur, true); err != nil {
		logger.Err("voice", err, map[string]any{"user_id": userID, "room_id": cur, "stage": "member removed"})
	}
}

// OnSpaceRoomRemoved is what the spaces module calls as a room goes, on the origin and on
// mirrors alike: nobody may stay connected to a room that no longer exists, so the states
// are dropped, everyone is told, and on the instance hosting the call LiveKit lets them go.
func (s *Service) OnSpaceRoomRemoved(ctx context.Context, spaceID, roomID int64) {
	states, err := s.store.ClearRoom(ctx, roomID)
	if err != nil {
		logger.Err("voice", err, map[string]any{"room_id": roomID, "stage": "room removed"})
		return
	}
	if len(states) == 0 {
		return
	}
	room, roomErr := s.rooms.LoadRoom(ctx, roomID)
	hostedHere := roomErr != nil || s.remoteOrigin(room) == ""
	lk, _, lkErr := s.lkForRoom(ctx, roomID)
	for i := range states {
		st := &states[i]
		if hostedHere && lkErr == nil && lk != nil {
			if err := lk.RemoveParticipant(ctx, RoomName(roomID), st.Identity()); err != nil {
				logger.Warn("voice", "remove participant %s from %d: %v", st.Identity(), roomID, err)
			}
		}
		if roomErr == nil {
			s.publishState(ctx, room, st, true)
		}
	}
	s.releaseRouteIfEmpty(ctx, roomID)
}

// OnSpacePermissionsChanged is what the spaces module calls after anything that can change
// someone's permissions in a space's rooms: a role's bits, a member's roles, a room or
// section override, a room's sync. Everyone connected to one of the space's calls hosted here
// gets their permissions applied again at once, as on Discord: losing Connect (or View Room)
// disconnects, losing Speak suppresses the microphone, losing Video stops the camera and
// screen share, and gaining them back lifts the same. Without this a change only took effect
// on the next join. Only the instance hosting the call acts; a mirror hears the result.
func (s *Service) OnSpacePermissionsChanged(ctx context.Context, spaceID int64) {
	roomIDs, err := s.store.ActiveRooms(ctx)
	if err != nil {
		return
	}
	for _, roomID := range roomIDs {
		room, err := s.rooms.LoadRoom(ctx, roomID)
		if err != nil || room == nil || room.SpaceID == nil || *room.SpaceID != spaceID || s.remoteOrigin(room) != "" {
			continue
		}
		states, err := s.store.RoomStates(ctx, roomID)
		if err != nil {
			continue
		}
		for i := range states {
			s.applyPerms(ctx, room, &states[i], true)
		}
	}
}

// applyPerms brings one connected state in line with its user's current permissions in a
// space room. force pushes the LiveKit grant even when nothing visible changed (after a
// permission change, Video may have come or gone with no flag to show it); the reconciler
// calls it unforced, so a sweep only talks to LiveKit for a state that is actually out of
// line.
func (s *Service) applyPerms(ctx context.Context, room *rooms.RoomWithParticipants, st *State, force bool) {
	if room.SpaceID == nil {
		return
	}
	perms, err := s.PermsFor(ctx, st.UserID, &room.Room)
	if err != nil && !errors.Is(err, spaces.ErrNotMember) {
		return // a read that failed says nothing about what they may do
	}
	if err != nil || !perms.Connect {
		if err := s.leave(ctx, st.UserID, room.ID, true); err != nil {
			logger.Err("voice", err, map[string]any{"user_id": st.UserID, "room_id": room.ID, "stage": "permissions changed"})
		}
		return
	}
	// next is what the state should say; it reports whether that differs from what it says.
	next := func(st *State) (out State, stopMic, stopVideo, changed bool) {
		out = *st
		if !perms.Speak {
			out.leaveStage() // the stage is for people who may speak
		}
		out.Suppress, out.Priority = suppressed(&room.Room, &out, perms), perms.Priority
		stopMic = out.Suppress && !st.Suppress
		stopVideo = (!perms.Video || !onAir(&room.Room, &out)) && (st.SelfVideo || st.SelfStream)
		if stopVideo {
			out.SelfVideo, out.SelfStream = false, false
		}
		changed = out.Suppress != st.Suppress || out.Priority != st.Priority || stopVideo ||
			out.Speaker != st.Speaker || out.Invited != st.Invited || (out.HandRaisedAt == nil) != (st.HandRaisedAt == nil)
		return out, stopMic, stopVideo, changed
	}
	if _, _, _, changed := next(st); !changed && !force {
		return
	}
	// Read again under the lock: the list this state came from may be moments old.
	defer s.store.Lock(ctx, room.ID, st.UserID)()
	cur, err := s.store.GetState(ctx, room.ID, st.UserID)
	if err != nil || cur == nil || cur.SessionID != st.SessionID {
		return
	}
	out, stopMic, stopVideo, changed := next(cur)
	st = &out
	s.pushGrant(ctx, room, st, perms, stopMic, stopVideo)
	if !changed {
		return
	}
	if err := s.store.PutState(ctx, st); err != nil {
		logger.Err("voice", err, map[string]any{"user_id": st.UserID, "room_id": room.ID, "stage": "permissions changed"})
		return
	}
	s.publishChange(ctx, room, st, StateChange{Reason: "permissions"})
}

// OnRoomAccessLost is what the spaces module calls with members who can no longer view a room
// after a permission change: any of them connected there is disconnected, as on Discord. A
// room's media and its rotated keys are for the people who may be in it, and a client left
// connected would keep receiving them. A mirror acts for its own people alone and hears of the
// others: the instance hosting the call cannot know who is too young for the room (spaces/age.go).
func (s *Service) OnRoomAccessLost(ctx context.Context, spaceID, roomID int64, userIDs []int64) {
	states, err := s.store.RoomStates(ctx, roomID)
	if err != nil || len(states) == 0 {
		return
	}
	room, err := s.rooms.LoadRoom(ctx, roomID)
	if err != nil {
		return
	}
	hosted := s.remoteOrigin(room) == ""
	lost := make(map[int64]bool, len(userIDs))
	for _, uid := range userIDs {
		lost[uid] = true
	}
	for i := range states {
		if !lost[states[i].UserID] {
			continue
		}
		if !hosted {
			if u, err := s.users.GetByID(ctx, states[i].UserID); err != nil || u == nil || u.IsRemote() {
				continue
			}
		}
		if err := s.leave(ctx, states[i].UserID, roomID, true); err != nil {
			logger.Err("voice", err, map[string]any{"user_id": states[i].UserID, "room_id": roomID, "stage": "access lost"})
		}
	}
}

// OnRoomParticipantRemoved is what the rooms module calls when someone is removed from a
// group PM: they are hung up if they were in its call, and stop ringing if they were.
func (s *Service) OnRoomParticipantRemoved(ctx context.Context, roomID, userID int64) {
	if cur, ok, err := s.store.UserRoom(ctx, userID); err == nil && ok && cur == roomID {
		if err := s.leave(ctx, userID, roomID, true); err != nil {
			logger.Err("voice", err, map[string]any{"user_id": userID, "room_id": roomID, "stage": "participant removed"})
		}
	}
	call, _ := s.store.GetCall(ctx, roomID)
	if call == nil || !call.stopRinging(userID) {
		return
	}
	if err := s.store.PutCall(ctx, call); err != nil {
		return
	}
	if room, err := s.rooms.LoadRoom(ctx, roomID); err == nil {
		s.publishCall(ctx, room, EventCallUpdate, call, nil, false)
	}
}

func displayName(u *auth.User) string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// Leave disconnects the user from whatever voice room they are in.
func (s *Service) Leave(ctx context.Context, userID int64) error {
	cur, ok, err := s.store.UserRoom(ctx, userID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotInVoice
	}
	return s.leave(ctx, userID, cur, true)
}

// EndHosted hangs someone up who is in a call this instance hosts. One hosted elsewhere is not
// this instance's to take a peer's user out of.
func (s *Service) EndHosted(ctx context.Context, userID int64) error {
	cur, ok, err := s.store.UserRoom(ctx, userID)
	if err != nil || !ok {
		return err
	}
	room, err := s.rooms.LoadRoom(ctx, cur)
	if err != nil {
		return err
	}
	if s.remoteOrigin(room) != "" {
		return nil
	}
	return s.leave(ctx, userID, cur, true)
}

// leave removes the state, tells everyone, kicks the LiveKit participant when asked
// (not when LiveKit itself reported them gone), and ends a PM call that emptied out.
// For a call another instance hosts, the local mirror is dropped at once and the origin
// is told; it drops the LiveKit participant and tells everyone else.
func (s *Service) leave(ctx context.Context, userID, roomID int64, removeFromLiveKit bool) error {
	st, err := s.store.GetState(ctx, roomID, userID)
	if err != nil {
		return err
	}
	if st == nil {
		return nil
	}
	room, roomErr := s.rooms.LoadRoom(ctx, roomID)
	origin := ""
	if roomErr == nil {
		origin = s.remoteOrigin(room)
	}
	if err := s.store.DeleteState(ctx, roomID, userID); err != nil {
		return err
	}
	if st.Speaker && !removeFromLiveKit && origin == "" {
		// Their connection went, nobody asked for them to.
		if err := s.store.KeepSeat(ctx, roomID, userID); err != nil {
			logger.Warn("voice", "keep the place on stage of %d in %d: %v", userID, roomID, err)
		}
	}
	if removeFromLiveKit && origin == "" {
		if lk, _, lkErr := s.lkForRoom(ctx, roomID); lkErr == nil && lk != nil {
			if err := lk.RemoveParticipant(ctx, RoomName(roomID), st.Identity()); err != nil {
				logger.Warn("voice", "remove participant %s from %d: %v", st.Identity(), roomID, err)
			}
		}
	}
	if origin == "" {
		s.releaseRouteIfEmpty(ctx, roomID)
	}
	if roomErr != nil {
		// The room is gone (deleted); nobody is left to tell.
		return nil
	}
	s.publishState(ctx, room, st, true)
	if origin != "" {
		if removeFromLiveKit {
			if user, err := s.users.GetByID(ctx, userID); err == nil && user != nil {
				s.fed.LeaveRemoteVoiceSession(ctx, origin, room, user, st.SessionID)
			}
		}
		return nil
	}
	if room.Type == rooms.TypePM || room.Type == rooms.TypeGroupPM {
		s.maybeEndCall(ctx, room)
	}
	return nil
}

// UpdateSelf applies the user's own mute / deafen / camera / screen flags.
func (s *Service) UpdateSelf(ctx context.Context, user *auth.User, in SelfInput) (*State, error) {
	roomID, ok, err := s.store.UserRoom(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotInVoice
	}
	defer s.store.Lock(ctx, roomID, user.ID)()
	st, err := s.store.GetState(ctx, roomID, user.ID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, ErrNotInVoice
	}
	room, err := s.rooms.LoadRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if (in.SelfVideo != nil && *in.SelfVideo) || (in.SelfStream != nil && *in.SelfStream) {
		perms, err := s.PermsFor(ctx, user.ID, &room.Room)
		if err != nil {
			return nil, err
		}
		if !perms.Video || !onAir(&room.Room, st) {
			return nil, ErrMissingPerm
		}
	}
	changed := false
	apply := func(dst *bool, src *bool) {
		if src != nil && *dst != *src {
			*dst = *src
			changed = true
		}
	}
	apply(&st.SelfMute, in.SelfMute)
	apply(&st.SelfDeaf, in.SelfDeaf)
	apply(&st.SelfVideo, in.SelfVideo)
	apply(&st.SelfStream, in.SelfStream)
	if !changed {
		return st, nil
	}
	if err := s.store.PutState(ctx, st); err != nil {
		return nil, err
	}
	s.publishChange(ctx, room, st, StateChange{Reason: "self"})
	if origin := s.remoteOrigin(room); origin != "" {
		// The origin owns the state; it applies the same flags and tells everyone else.
		s.fed.UpdateRemoteVoiceSelf(ctx, origin, room, user, in)
	}
	return st, nil
}

// RoomStates lists the voice states in a room the user can access.
func (s *Service) RoomStates(ctx context.Context, userID, roomID int64) ([]State, *Call, error) {
	room, err := s.rooms.GetRoom(ctx, userID, roomID)
	if err != nil {
		return nil, nil, err
	}
	if !room.IsVoice() {
		return nil, nil, ErrNotVoiceRoom
	}
	states, err := s.store.RoomStates(ctx, roomID)
	if err != nil {
		return nil, nil, err
	}
	call, _ := s.store.GetCall(ctx, roomID)
	return states, call, nil
}

// ---- moderation -----------------------------------------------------------------------

// Moderate server-mutes / deafens a member, or moves them to another voice room. Each
// action needs its own permission, evaluated in the room the target is in, and is
// written to the space's audit log.
func (s *Service) Moderate(ctx context.Context, actor *auth.User, spaceID, targetID int64, in ModerateInput) error {
	if in.Mute == nil && in.Deaf == nil && in.RoomID == nil {
		return spaces.ErrNothingToPatch
	}
	// Ahead of anything read here: a mirror's copy may be stale, and only the origin's
	// LiveKit can act. Its relay is what updates this instance.
	if origin := s.spaceOrigin(ctx, spaceID); origin != "" {
		return s.fed.ModerateRemoteVoice(ctx, origin, spaceID, actor, targetID, in)
	}
	st, room, err := s.targetInSpace(ctx, spaceID, targetID)
	if err != nil {
		return err
	}
	if err := s.canModerate(ctx, actor.ID, spaceID, targetID); err != nil {
		return err
	}
	actorPerms, err := s.PermsFor(ctx, actor.ID, &room.Room)
	if err != nil {
		return err
	}
	// Check every requested change before publishing or persisting any of them.
	mute := in.Mute != nil && *in.Mute != st.Mute
	deaf := in.Deaf != nil && *in.Deaf != st.Deaf
	if (mute && !actorPerms.MuteMembers) || (deaf && !actorPerms.DeafenMembers) || (in.RoomID != nil && !actorPerms.MoveMembers) {
		return ErrMissingPerm
	}
	var dest *rooms.RoomWithParticipants
	var destPerms Perms
	if in.RoomID != nil {
		destID, err := id.Parse(strings.TrimSpace(*in.RoomID))
		if err != nil {
			return ErrInvalidTarget
		}
		if destID != room.ID {
			dest, destPerms, err = s.moveDestination(ctx, actor.ID, spaceID, targetID, destID)
			if err != nil {
				return err
			}
		}
	}
	if mute || deaf {
		release := s.store.Lock(ctx, room.ID, targetID)
		defer release()
		if cur, err := s.store.GetState(ctx, room.ID, targetID); err == nil && cur != nil && cur.SessionID == st.SessionID {
			st = cur
		}
		targetPerms, err := s.PermsFor(ctx, targetID, &room.Room)
		if err != nil {
			return err
		}
		if mute {
			st.Mute = *in.Mute
		}
		if deaf {
			st.Deaf = *in.Deaf
		}
		if err := s.store.PutState(ctx, st); err != nil {
			return err
		}
		if err := s.store.SetModFlags(ctx, spaceID, targetID, st.Mute, st.Deaf); err != nil {
			logger.Warn("voice", "persist moderation flags for %d: %v", targetID, err)
		}
		s.pushGrant(ctx, room, st, targetPerms, mute && st.Mute, false)
		s.publishChange(ctx, room, st, StateChange{Reason: "moderation"})
		if mute {
			s.spaces.RecordAudit(ctx, spaceID, actor.ID, spaces.AuditMemberVoiceMute, id.Format(targetID), map[string]spaces.AuditChange{
				"mute": {Old: !st.Mute, New: st.Mute},
			}, "")
		}
		if deaf {
			s.spaces.RecordAudit(ctx, spaceID, actor.ID, spaces.AuditMemberVoiceDeafen, id.Format(targetID), map[string]spaces.AuditChange{
				"deaf": {Old: !st.Deaf, New: st.Deaf},
			}, "")
		}
	}
	if dest != nil {
		if err := s.move(ctx, st, room, dest, destPerms); err != nil {
			return err
		}
		s.spaces.RecordAudit(ctx, spaceID, actor.ID, spaces.AuditMemberVoiceMove, id.Format(targetID), map[string]spaces.AuditChange{
			"room_id": {Old: id.Format(room.ID), New: id.Format(dest.ID)},
		}, "")
	}
	return nil
}

func (s *Service) moveDestination(ctx context.Context, actorID, spaceID, targetID, destID int64) (*rooms.RoomWithParticipants, Perms, error) {
	dest, err := s.rooms.LoadRoom(ctx, destID)
	if err != nil || dest == nil || dest.Type != rooms.TypeSpaceVoice || dest.SpaceID == nil || *dest.SpaceID != spaceID {
		return nil, Perms{}, ErrInvalidTarget
	}
	actor, err := s.spaces.EffectiveChannelPermissions(ctx, actorID, spaceID, destID)
	if err != nil || !permissions.Has(actor, permissions.PermViewRoom) {
		// Do not reveal a private destination to the moderator.
		return nil, Perms{}, ErrInvalidTarget
	}
	if !permissions.Has(actor, permissions.PermMoveMembers) {
		return nil, Perms{}, ErrMissingPerm
	}
	target, err := s.spaces.EffectiveChannelPermissions(ctx, targetID, spaceID, destID)
	if err != nil || !permissions.Has(target, permissions.PermViewRoom|permissions.PermConnect) {
		return nil, Perms{}, ErrInvalidTarget
	}
	perms := voicePerms(target)
	if dest.UserLimit > 0 {
		if _, err := s.checkCapacity(ctx, dest, targetID, perms); err != nil {
			return nil, Perms{}, err
		}
	}
	return dest, perms, nil
}

// move re-homes a state into dest. The old room's "left" event carries moved_to, which
// is the client's cue to rejoin there (it asks for a fresh token like any join); the
// old LiveKit participant is dropped so audio stops at once. The new state is written
// before anything is published, so a client that rejoins immediately finds it.
func (s *Service) move(ctx context.Context, st *State, from, dest *rooms.RoomWithParticipants, perms Perms) error {
	old := *st
	st.RoomID = dest.ID
	st.Connected = false
	st.SelfVideo, st.SelfStream = false, false
	st.IssuedAt = time.Now().UTC()
	st.leaveStage() // into a stage as anyone arrives there: in the audience
	st.Suppress = suppressed(&dest.Room, st, perms)
	st.Priority = perms.Priority
	if err := s.store.PutState(ctx, st); err != nil {
		return err
	}
	// DeleteState only clears the user pointer when it still names the old room; it
	// now names dest, so this just drops the old room's entry.
	if err := s.store.DeleteState(ctx, from.ID, st.UserID); err != nil {
		return err
	}
	s.publishMove(ctx, from, &old, dest)
	if lk, _, lkErr := s.lkForRoom(ctx, from.ID); lkErr == nil && lk != nil {
		_ = lk.RemoveParticipant(ctx, RoomName(from.ID), old.Identity())
	}
	s.releaseRouteIfEmpty(ctx, from.ID)
	change := StateChange{Reason: "moved", ArrivalID: newSessionID()}
	if from.SpaceID != nil && s.spaces.OpenToEveryone(ctx, *from.SpaceID, from.ID) {
		change.PreviousRoomID = from.ID
	}
	s.publishChange(ctx, dest, st, change)
	return nil
}

// Disconnect kicks a member out of voice. Needs Move Members in their room.
func (s *Service) Disconnect(ctx context.Context, actor *auth.User, spaceID, targetID int64) error {
	if origin := s.spaceOrigin(ctx, spaceID); origin != "" {
		return s.fed.DisconnectRemoteVoice(ctx, origin, spaceID, actor, targetID)
	}
	st, room, err := s.targetInSpace(ctx, spaceID, targetID)
	if err != nil {
		return err
	}
	if err := s.canModerate(ctx, actor.ID, spaceID, targetID); err != nil {
		return err
	}
	perms, err := s.PermsFor(ctx, actor.ID, &room.Room)
	if err != nil {
		return err
	}
	if !perms.MoveMembers {
		return ErrMissingPerm
	}
	if err := s.leave(ctx, st.UserID, room.ID, true); err != nil {
		return err
	}
	s.spaces.RecordAudit(ctx, spaceID, actor.ID, spaces.AuditMemberVoiceDisconnect, id.Format(targetID), nil, "")
	return nil
}

// targetInSpace finds the target's voice state and checks it is in a voice room of the
// space being moderated.
func (s *Service) targetInSpace(ctx context.Context, spaceID, targetID int64) (*State, *rooms.RoomWithParticipants, error) {
	roomID, ok, err := s.store.UserRoom(ctx, targetID)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, ErrTargetNotInVoice
	}
	st, err := s.store.GetState(ctx, roomID, targetID)
	if err != nil {
		return nil, nil, err
	}
	if st == nil || st.SpaceID != spaceID {
		return nil, nil, ErrTargetNotInVoice
	}
	room, err := s.rooms.LoadRoom(ctx, roomID)
	if err != nil {
		return nil, nil, ErrTargetNotInVoice
	}
	return st, room, nil
}

// canModerate: the owner may act on anyone; nobody else may act on the owner.
func (s *Service) canModerate(ctx context.Context, actorID, spaceID, targetID int64) error {
	sp, err := s.spaces.GetSpace(ctx, spaceID)
	if err != nil {
		return err
	}
	if sp == nil {
		return spaces.ErrSpaceNotFound
	}
	if targetID == sp.OwnerID && actorID != sp.OwnerID {
		return ErrCannotModerateOwner
	}
	return nil
}

// ---- PM calls --------------------------------------------------------------------------

// joinCall records the caller in the room's call: starting one (and ringing everyone
// else) when the room was empty, otherwise just answering.
func (s *Service) joinCall(ctx context.Context, room *rooms.RoomWithParticipants, user *auth.User, fresh bool) *Call {
	call, _ := s.store.GetCall(ctx, room.ID)
	if call == nil || fresh {
		if call != nil {
			// A stale call object with nobody in the room: end it quietly first.
			_ = s.store.DeleteCall(ctx, room.ID)
		}
		call = &Call{RoomID: room.ID, StartedBy: user.ID, StartedAt: time.Now().UTC()}
		for _, pid := range room.ParticipantIDs {
			if pid == user.ID {
				continue
			}
			if blocked, _ := s.rooms.BlockedBetween(ctx, user.ID, pid); blocked {
				continue
			}
			call.Ringing = append(call.Ringing, pid)
		}
		if err := s.store.PutCall(ctx, call); err != nil {
			logger.Err("voice", err, map[string]any{"room_id": room.ID})
			return nil
		}
		s.publishCall(ctx, room, EventCallCreate, call, user, false)
		s.systemMessage(ctx, room, SystemCallStarted, map[string]interface{}{"actor_id": id.Format(user.ID)})
		return call
	}
	if call.stopRinging(user.ID) {
		if err := s.store.PutCall(ctx, call); err == nil {
			s.publishCall(ctx, room, EventCallUpdate, call, nil, false)
		}
	}
	return call
}

// maybeEndCall ends the room's call once nobody is connected.
func (s *Service) maybeEndCall(ctx context.Context, room *rooms.RoomWithParticipants) {
	states, err := s.store.RoomStates(ctx, room.ID)
	if err != nil || len(states) > 0 {
		return
	}
	call, _ := s.store.GetCall(ctx, room.ID)
	if call == nil {
		return
	}
	_ = s.store.DeleteCall(ctx, room.ID)
	s.publishCall(ctx, room, EventCallDelete, nil, nil, false)
	s.systemMessage(ctx, room, SystemCallEnded, map[string]interface{}{
		"actor_id":         id.Format(call.StartedBy),
		"duration_seconds": int(time.Since(call.StartedAt).Seconds()),
	})
}

// Ring calls (again) the given participants of a group call, or everyone not yet in
// it when no one is named. Only someone in the call can ring.
func (s *Service) Ring(ctx context.Context, user *auth.User, roomID int64, userIDs []int64) (*Call, error) {
	room, err := s.rooms.GetRoom(ctx, user.ID, roomID)
	if err != nil {
		return nil, err
	}
	if room.Type != rooms.TypePM && room.Type != rooms.TypeGroupPM {
		return nil, ErrNotVoiceRoom
	}
	if s.pmPartnerDeleted(ctx, room, user.ID) {
		return nil, ErrRecipientDeleted
	}
	call, err := s.store.GetCall(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if call == nil {
		return nil, ErrNoCall
	}
	if st, _ := s.store.GetState(ctx, roomID, user.ID); st == nil {
		return nil, ErrNotInVoice
	}
	if origin := s.remoteOrigin(room); origin != "" {
		// The origin owns the call: it rings and relays the update back to this mirror.
		s.fed.RingRemoteCall(ctx, origin, room, user, userIDs)
		return call, nil
	}
	states, _ := s.store.RoomStates(ctx, roomID)
	connected := make(map[int64]struct{}, len(states))
	for _, st := range states {
		connected[st.UserID] = struct{}{}
	}
	member := make(map[int64]struct{}, len(room.ParticipantIDs))
	for _, pid := range room.ParticipantIDs {
		member[pid] = struct{}{}
	}
	targets := userIDs
	if len(targets) == 0 {
		targets = room.ParticipantIDs
	}
	changed := false
	for _, uid := range targets {
		if _, ok := member[uid]; !ok {
			continue
		}
		if _, ok := connected[uid]; ok || uid == user.ID || call.isRinging(uid) {
			continue
		}
		if blocked, _ := s.rooms.BlockedBetween(ctx, user.ID, uid); blocked {
			continue
		}
		call.Ringing = append(call.Ringing, uid)
		changed = true
	}
	if changed {
		if err := s.store.PutCall(ctx, call); err != nil {
			return nil, err
		}
	}
	// Publish even when nothing changed: a re-ring restarts the ringtone on the
	// callee's devices.
	s.publishCall(ctx, room, EventCallUpdate, call, nil, true)
	return call, nil
}

// Decline stops ringing the user for the room's call (on every device).
func (s *Service) Decline(ctx context.Context, user *auth.User, roomID int64) error {
	room, err := s.rooms.GetRoom(ctx, user.ID, roomID)
	if err != nil {
		return err
	}
	call, err := s.store.GetCall(ctx, roomID)
	if err != nil {
		return err
	}
	if call == nil {
		return ErrNoCall
	}
	if !call.stopRinging(user.ID) {
		return nil
	}
	if err := s.store.PutCall(ctx, call); err != nil {
		return err
	}
	s.publishCall(ctx, room, EventCallUpdate, call, nil, false)
	if origin := s.remoteOrigin(room); origin != "" {
		s.fed.DeclineRemoteCall(ctx, origin, room, user)
	}
	return nil
}

// callData is the wire form of a call event.
func callData(call *Call, starter *auth.User, rerung bool) map[string]interface{} {
	data := call.toMap()
	if starter != nil {
		data["starter"] = summaryOf(starter)
	}
	if rerung {
		data["rerung"] = true
	}
	return data
}

// publishCall sends a call event to the room's participants and, when this instance
// hosts the call, to the other instances in the room. A nil call is a CALL_DELETE.
func (s *Service) publishCall(ctx context.Context, room *rooms.RoomWithParticipants, event string, call *Call, starter *auth.User, rerung bool) {
	var data map[string]interface{}
	if call != nil {
		data = callData(call, starter, rerung)
	} else {
		data = map[string]interface{}{"room_id": id.Format(room.ID)}
	}
	s.publishCallLocal(ctx, room, event, data)
	s.pushCall(ctx, room, event, call, rerung)
	if s.hosting(room) {
		s.fed.AfterCallChanged(ctx, room, event, call, starter, rerung)
	}
}

// pushCall mirrors a call event to the devices of this instance's participants with the
// app closed: an incoming call for whoever started ringing (everyone, for a new call or a
// re-ring), "stopped ringing" for whoever no longer is. The push module diffs the ringing
// set itself, so the same event applied twice (a mirror's own update, then the origin's
// relay of it) announces nothing twice.
func (s *Service) pushCall(ctx context.Context, room *rooms.RoomWithParticipants, event string, call *Call, rerung bool) {
	if call == nil || event == EventCallDelete {
		push.EnqueueCallEnded(ctx, s.redis, room.ID, room.Type)
		return
	}
	push.EnqueueCall(ctx, s.redis, push.Call{
		RoomID: room.ID, RoomType: room.Type, CallerID: call.StartedBy,
		Ringing: call.Ringing, RingAll: rerung || event == EventCallCreate,
	})
}

func (s *Service) publishCallLocal(ctx context.Context, room *rooms.RoomWithParticipants, event string, data map[string]interface{}) {
	if s.redis == nil {
		return
	}
	stargate.PublishToUsersIn(ctx, s.redis, room.ParticipantIDs, stargate.InRoom(room.SpaceID, room.ID), event, data, s.region())
}

func (s *Service) systemMessage(ctx context.Context, room *rooms.RoomWithParticipants, typ string, payload map[string]interface{}) {
	if s.onSystemEvent == nil {
		return
	}
	raw, _ := json.Marshal(payload)
	if _, err := s.onSystemEvent(ctx, room.ID, room.ParticipantIDs, typ, string(raw)); err != nil {
		logger.Err("voice", err, map[string]any{"room_id": room.ID, "system_type": typ})
	}
}

// ---- events ---------------------------------------------------------------------------

// publishState tells this instance's clients and, when this instance hosts the call, the
// other instances in the room. A leave carries left=true with the room it left, so clients
// can drop it.
func (s *Service) publishState(ctx context.Context, room *rooms.RoomWithParticipants, st *State, left bool) {
	change := StateChange{}
	if left {
		change.Reason = "left"
	}
	s.publishChange(ctx, room, st, change)
}

func (s *Service) publishChange(ctx context.Context, room *rooms.RoomWithParticipants, st *State, change StateChange) {
	s.publishLocal(ctx, room, st, change, 0)
	if s.hosting(room) {
		s.fed.AfterVoiceStateChanged(ctx, room, st, change)
	}
}

// publishMove is publishState's left for a moderator's move: it also names the room the user
// was moved to, in each instance's own ids.
func (s *Service) publishMove(ctx context.Context, room *rooms.RoomWithParticipants, st *State, dest *rooms.RoomWithParticipants) {
	s.publishLocal(ctx, room, st, StateChange{Reason: "left"}, dest.ID)
	if s.hosting(room) {
		s.fed.AfterVoiceStateMoved(ctx, room, st, dest)
	}
}

// publishLocal fans a state out to this instance's clients: to each participant for PMs and
// group PMs; for a space room to the space channel when everyone may view it, and otherwise
// to the room's own channel, which the gateway lets only its viewers subscribe to - so who is
// in a private room reaches nobody else, with no member list to read. The state's own user
// also hears it on theirs: one who just lost View still needs their left. Where a moved user
// went is the destination's occupancy, so it goes in the room's event only when everyone may
// see the destination; otherwise the user alone hears it, first, so their client rejoins
// there before the plain left reaches it.
func (s *Service) publishLocal(ctx context.Context, room *rooms.RoomWithParticipants, st *State, change StateChange, movedTo int64) {
	if s.redis == nil {
		return
	}
	data := stateMap(st)
	data["change"] = change.reason()
	if (change.Reason == "joined" || change.Reason == "moved") && change.ArrivalID != "" {
		data["arrival_id"] = change.ArrivalID
	}
	if change.Reason == "moved" && change.PreviousRoomID != 0 && room.SpaceID != nil && s.spaces.OpenToEveryone(ctx, *room.SpaceID, change.PreviousRoomID) {
		data["previous_room_id"] = id.Format(change.PreviousRoomID)
	}
	if change.Reason == "left" {
		data["change"] = "left"
		data["left"] = true
	}
	sc := stargate.InRoom(room.SpaceID, room.ID)
	if room.SpaceID == nil {
		if movedTo != 0 {
			data["moved_to"] = id.Format(movedTo)
		}
		stargate.PublishToUsersIn(ctx, s.redis, room.ParticipantIDs, sc, EventVoiceStateUpdate, data, s.region())
		return
	}
	spaceID := *room.SpaceID
	userTold := false
	if movedTo != 0 {
		moved := maps.Clone(data)
		moved["moved_to"] = id.Format(movedTo)
		if s.spaces.OpenToEveryone(ctx, spaceID, movedTo) {
			data = moved
		} else {
			stargate.PublishToUserIn(ctx, s.redis, st.UserID, sc, EventVoiceStateUpdate, moved, s.region())
			userTold = true
		}
	}
	if s.spaces.OpenToEveryone(ctx, spaceID, room.ID) {
		stargate.PublishToSpaceChannel(ctx, s.redis, sc, EventVoiceStateUpdate, data, s.region())
		return
	}
	stargate.PublishToRoom(ctx, s.redis, sc, EventVoiceStateUpdate, data, s.region())
	if !userTold {
		stargate.PublishToUserIn(ctx, s.redis, st.UserID, sc, EventVoiceStateUpdate, data, s.region())
	}
}

// stateMap is the wire form of a state - the same JSON the struct produces, as a map so
// the publisher can add fields.
func stateMap(st *State) map[string]interface{} {
	raw, _ := json.Marshal(st)
	var m map[string]interface{}
	_ = json.Unmarshal(raw, &m)
	return m
}

// ---- LiveKit webhooks -----------------------------------------------------------------

// parseIdentity splits "<user>.<session>".
func parseIdentity(identity string) (int64, string, bool) {
	i := strings.IndexByte(identity, '.')
	if i <= 0 {
		return 0, "", false
	}
	uid, err := id.Parse(identity[:i])
	if err != nil {
		return 0, "", false
	}
	return uid, identity[i+1:], true
}

func roomIDFromName(name string) (int64, bool) {
	if !strings.HasPrefix(name, "strafe_") {
		return 0, false
	}
	rid, err := id.Parse(strings.TrimPrefix(name, "strafe_"))
	return rid, err == nil
}

// HandleWebhook applies what LiveKit reports: a participant that connected (state
// confirmed), one that left (state removed), a room that ended (all states removed),
// and camera / screen tracks coming and going (the truthful source for the video and
// stream flags, whatever the client claimed).
func (s *Service) HandleWebhook(ctx context.Context, ev *livekit.WebhookEvent) {
	if ev == nil || ev.Room == nil {
		return
	}
	roomID, ok := roomIDFromName(ev.Room.Name)
	if !ok {
		return
	}
	switch ev.Event {
	case webhook.EventRoomFinished:
		states, err := s.store.ClearRoom(ctx, roomID)
		if err != nil || len(states) == 0 {
			return
		}
		room, err := s.rooms.LoadRoom(ctx, roomID)
		if err != nil {
			return
		}
		for i := range states {
			s.publishState(ctx, room, &states[i], true)
		}
		if room.Type == rooms.TypePM || room.Type == rooms.TypeGroupPM {
			s.maybeEndCall(ctx, room)
		}
	case webhook.EventParticipantJoined, webhook.EventParticipantLeft, webhook.EventTrackPublished, webhook.EventTrackUnpublished:
		if ev.Participant == nil {
			return
		}
		uid, session, ok := s.userOfIdentity(ctx, ev.Participant.Identity)
		if !ok {
			return
		}
		defer s.store.Lock(ctx, roomID, uid)()
		st, err := s.store.GetState(ctx, roomID, uid)
		if err != nil || st == nil || st.SessionID != session {
			if err == nil && ev.Event == webhook.EventParticipantJoined {
				// Connected with no state here, or an older session's: someone a moderator
				// disconnected (or who was replaced by their own rejoin) coming back on a
				// token that is still valid. The state is the authority - remove them.
				logger.Info("voice", "removing participant %s without a state from room %d", ev.Participant.Identity, roomID)
				if lk, _, lkErr := s.lkForRoom(ctx, roomID); lkErr == nil && lk != nil {
					if rerr := lk.RemoveParticipant(ctx, ev.Room.Name, ev.Participant.Identity); rerr != nil {
						logger.Warn("voice", "remove ghost %s: %v", ev.Participant.Identity, rerr)
					}
				}
			}
			return
		}
		switch ev.Event {
		case webhook.EventParticipantLeft:
			if err := s.leave(ctx, uid, roomID, false); err != nil {
				logger.Err("voice", err, map[string]any{"room_id": roomID, "user_id": uid})
			}
			return
		case webhook.EventParticipantJoined:
			if st.Connected {
				return
			}
			st.Connected = true
		default:
			if ev.Track == nil {
				return
			}
			on := ev.Event == webhook.EventTrackPublished
			switch ev.Track.Source {
			case livekit.TrackSource_CAMERA:
				if st.SelfVideo == on {
					return
				}
				st.SelfVideo = on
			case livekit.TrackSource_SCREEN_SHARE:
				if st.SelfStream == on {
					return
				}
				st.SelfStream = on
			default:
				return
			}
		}
		if err := s.store.PutState(ctx, st); err != nil {
			return
		}
		if room, err := s.rooms.LoadRoom(ctx, roomID); err == nil {
			if ev.Event == webhook.EventParticipantJoined && room.SpaceID != nil {
				// A token carries what they could do when it was made and stays valid for hours.
				// What changed since - on stage or off it, a server mute - is applied now.
				if perms, err := s.PermsFor(ctx, uid, &room.Room); err == nil {
					s.pushGrant(ctx, room, st, perms, false, false)
				}
			}
			s.publishChange(ctx, room, st, StateChange{Reason: "media"})
		}
	}
}

// ---- reconciliation -------------------------------------------------------------------

// RunReconciler sweeps states LiveKit no longer backs: a token that was issued but
// never used, a participant whose leave webhook was lost, a LiveKit restart. Rooms another
// instance hosts have no LiveKit here to ask, so their origins are asked instead (mirror.go).
// Runs until ctx ends; safe to run in every API replica.
func (s *Service) RunReconciler(ctx context.Context) {
	safego.Go("voice-reconcile", func() {
		t := time.NewTicker(reconcileEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.reconcile(ctx)
			}
		}
	})
}

func (s *Service) reconcile(ctx context.Context) {
	roomIDs, err := s.store.ActiveRooms(ctx)
	if err != nil {
		return
	}
	remote := map[string][]*rooms.RoomWithParticipants{}
	for _, roomID := range roomIDs {
		room, err := s.rooms.LoadRoom(ctx, roomID)
		if err != nil && !errors.Is(err, rooms.ErrRoomNotFound) {
			continue // a read that failed says nothing about who is there
		}
		if origin := s.remoteOrigin(room); origin != "" {
			remote[origin] = append(remote[origin], room) // another instance's LiveKit backs these
			continue
		}
		s.sweepRoom(ctx, roomID, room)
	}
	// After the sweep, so an origin that does not answer cannot hold it up.
	s.pullOrigins(ctx, remote)
}

// sweepRoom checks a room this instance hosts against LiveKit. room is nil once the room is
// deleted, when the states only have to go.
func (s *Service) sweepRoom(ctx context.Context, roomID int64, room *rooms.RoomWithParticipants) {
	states, err := s.store.RoomStates(ctx, roomID)
	if err != nil {
		return
	}
	if s.fed != nil && room != nil && room.Federation == nil && hasFederatedIdentity(states) {
		// A federated identity in a room with no mapping: the mapping could not be read, and
		// if this is a mirror the local LiveKit would report everyone gone.
		return
	}
	lk, _, lkErr := s.lkForRoom(ctx, roomID)
	if lkErr != nil || lk == nil {
		if lkErr != nil {
			logger.Warn("voice", "reconcile: resolve livekit for %d: %v", roomID, lkErr)
		}
		return
	}
	present, err := lk.ListIdentities(ctx, RoomName(roomID))
	if err != nil {
		logger.Warn("voice", "reconcile: list participants for %d: %v", roomID, err)
		return
	}
	// The other direction: a LiveKit participant no state accounts for is someone who
	// was disconnected or replaced and reconnected on a token that is still valid. The
	// state is the authority, so a ghost lasts at most one sweep.
	known := make(map[string]struct{}, len(states))
	for i := range states {
		known[states[i].Identity()] = struct{}{}
	}
	for ident := range present {
		if _, ok := known[ident]; ok {
			continue
		}
		logger.Info("voice", "reconcile: removing ghost participant %s room=%d", ident, roomID)
		if err := lk.RemoveParticipant(ctx, RoomName(roomID), ident); err != nil {
			logger.Warn("voice", "reconcile: remove ghost %s: %v", ident, err)
		}
	}
	if len(states) == 0 {
		if room, err := s.rooms.LoadRoom(ctx, roomID); err == nil && room != nil {
			s.maybeEndCall(ctx, room)
		}
		_ = s.store.UntrackRoom(ctx, roomID)
		s.releaseRouteIfEmpty(ctx, roomID)
		return
	}
	for i := range states {
		st := &states[i]
		if _, ok := present[st.Identity()]; ok {
			// Connected: the backstop for a permission change whose hook did not run (another
			// process made it, or it failed). Talks to LiveKit only when the state is out of line.
			if room != nil {
				s.applyPerms(ctx, room, st, false)
			}
			continue
		}
		if time.Since(st.IssuedAt) < reconcileGrace {
			continue
		}
		logger.Info("voice", "reconcile: dropping stale state user=%d room=%d", st.UserID, roomID)
		if err := s.leave(ctx, st.UserID, roomID, false); err != nil {
			logger.Err("voice", err, map[string]any{"room_id": roomID, "user_id": st.UserID})
		}
	}
}

func hasFederatedIdentity(states []State) bool {
	for i := range states {
		if strings.HasPrefix(states[i].Ident, "@") {
			return true
		}
	}
	return false
}
