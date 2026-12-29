package rooms

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// SpaceMemberChecker allows rooms to grant access when the user is a space member (for space channels).
type SpaceMemberChecker interface {
	IsMember(ctx context.Context, spaceID, userID int64) (bool, error)
	// EffectiveChannelPermissions resolves the user's permission bits in one space room,
	// honouring role and per-room overrides. Access to an individual space room is gated on
	// PermViewRoom through this, not on space membership alone - otherwise every member
	// would reach a private channel they have no permission to see.
	EffectiveChannelPermissions(ctx context.Context, userID, spaceID, roomID int64) (int64, error)
}

// SharedSpaceChecker answers whether two accounts are members of at least one common space -
// the "people you share a server with" half of the direct-message policy.
type SharedSpaceChecker interface {
	ShareSpace(ctx context.Context, userA, userB int64) (bool, error)
}

// SetSharedSpaceChecker wires the shared-space lookup used by PM_POLICY=shared. Without it,
// only friendship opens a conversation under that policy.
func (s *Service) SetSharedSpaceChecker(c SharedSpaceChecker) { s.sharedSpace = c }

// SetParticipantRemovedHook is called with every (room, user) removed from a group PM,
// locally or by relay; the voice module uses it to end the person's call connection.
func (s *Service) SetParticipantRemovedHook(h func(ctx context.Context, roomID, userID int64)) {
	s.participantRemoved = h
}

// PMAllowed is checkPMAllowed for callers outside the module: may actorID start (or pull
// targetID into) a conversation - never across a block, and under PM_POLICY=shared only
// between friends or people sharing a space.
func (s *Service) PMAllowed(ctx context.Context, actorID, targetID int64) error {
	return s.checkPMAllowed(ctx, actorID, targetID)
}

// BlockedBetween reports whether either user blocks the other, or this instance blocks one of them.
func (s *Service) BlockedBetween(ctx context.Context, a, b int64) (bool, error) {
	ua, err := s.user.GetByID(ctx, a)
	if err != nil {
		return false, err
	}
	ub, err := s.user.GetByID(ctx, b)
	if err != nil {
		return false, err
	}
	if ua == nil || ub == nil {
		return false, nil
	}
	if auth.Suspended(ctx, ua) || auth.Suspended(ctx, ub) {
		return true, nil
	}
	for _, v := range ua.Blocks {
		if v == b {
			return true, nil
		}
	}
	for _, v := range ub.Blocks {
		if v == a {
			return true, nil
		}
	}
	return false, nil
}

func containsID(list []int64, id int64) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

// checkPMAllowed is the gate on STARTING a direct conversation with someone (or pulling them
// into a group DM): never across a block in either direction, and under PM_POLICY=shared only
// with friends or people who share a space. Existing conversations are not re-checked here;
// sending into one across a block is refused by the messages service instead.
func (s *Service) checkPMAllowed(ctx context.Context, actorID, targetID int64) error {
	if actorID == targetID {
		return nil
	}
	actor, err := s.user.GetByID(ctx, actorID)
	if err != nil {
		return err
	}
	target, err := s.user.GetByID(ctx, targetID)
	if err != nil {
		return err
	}
	if actor == nil || target == nil {
		return ErrUserNotFound
	}
	if containsID(actor.Blocks, targetID) || containsID(target.Blocks, actorID) || auth.Suspended(ctx, actor) || auth.Suspended(ctx, target) {
		return ErrBlocked
	}
	if actor.Bot || target.Bot {
		if err := s.checkBotPM(ctx, actor, target); err != nil {
			return err
		}
	}
	if s.cfg != nil && s.cfg.Flags.PMPolicy == "open" {
		return nil
	}
	if containsID(actor.Relationships, targetID) || containsID(target.Relationships, actorID) {
		return nil
	}
	if s.sharedSpace != nil {
		ok, err := s.sharedSpace.ShareSpace(ctx, actorID, targetID)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return ErrPMNotAllowed
}

// checkBotPM is the extra gate on a PM with a bot, Discord's rules: never bot to bot; a bot
// starts one only with someone it shares a space with (whatever PM_POLICY says - an
// instance with open PMs must not let a bot message every account on it) who has not
// turned PMs from bots off. A person starting a PM with a bot goes on to the usual rules.
// When the two live on different instances both run this, each with what it knows: only the
// person's home has their setting and their blocks, so it has the last word
// (announceBotPM).
func (s *Service) checkBotPM(ctx context.Context, actor, target *auth.User) error {
	if actor.Bot && target.Bot {
		return ErrBotToBot
	}
	if !actor.Bot {
		return nil
	}
	if target.BlockBotPMs {
		return ErrBotPMsOff
	}
	if s.sharedSpace == nil {
		return ErrPMNotAllowed
	}
	ok, err := s.sharedSpace.ShareSpace(ctx, actor.ID, target.ID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPMNotAllowed
	}
	return nil
}

// isBotPM reports whether a 1:1 PM between a and b has a bot on one side, and whether one
// of the two lives on another instance. Such a PM is plaintext: a bot has no keys for text
// rooms (clients leave bots out of Megolm shares), so an encrypted one could never be read or
// answered. For an account from elsewhere the flag is its home's word, and it is settled
// when this instance first meets the account: a person here has been talking to cannot be
// declared a bot later (federation.EnsureShadow), which would open their encrypted PMs.
func (s *Service) isBotPM(ctx context.Context, a, b int64) (botPM, remote bool, err error) {
	if a == b {
		return false, false, nil
	}
	users, err := s.user.GetByIDs(ctx, []int64{a, b})
	if err != nil {
		return false, false, err
	}
	for _, u := range users {
		if u == nil {
			continue
		}
		botPM = botPM || u.Bot
		remote = remote || u.IsRemote()
	}
	return botPM, remote, nil
}

// PMIsPlaintext is isBotPM for federation: whether this instance, by its own records, keeps
// a PM between these two in plaintext. What a peer says about it is never asked.
func (s *Service) PMIsPlaintext(ctx context.Context, a, b int64) (bool, error) {
	botPM, _, err := s.isBotPM(ctx, a, b)
	return botPM, err
}

// refuseBotsInGroups keeps bots out of group PMs, as Discord does: a group PM is end-to-end
// encrypted for its people, and a bot could neither read it nor be given the keys.
func (s *Service) refuseBotsInGroups(ctx context.Context, ids []int64) error {
	users, err := s.user.GetByIDs(ctx, ids)
	if err != nil {
		return err
	}
	for _, u := range users {
		if u != nil && u.Bot {
			return ErrBotGroupPM
		}
	}
	return nil
}

var (
	ErrRoomNotFound   = errors.New("room not found")
	ErrNotParticipant = errors.New("not a participant of this room")
	ErrBlocked        = errors.New("you cannot message this user")
	ErrPMNotAllowed   = errors.New("you can only message friends and people you share a space with")
	ErrBotToBot       = errors.New("bots cannot message other bots")
	// ErrBotPMUnsupported and ErrBotPMUnreachable: the other account's instance could not be
	// asked to open a PM with a bot, being too old to or not answering.
	ErrBotPMUnsupported    = errors.New("the other instance does not support PMs with bots from other instances yet")
	ErrBotPMUnreachable    = errors.New("the other instance could not be reached - try again later")
	ErrBotPMsOff           = errors.New("this user does not accept messages from bots")
	ErrBotGroupPM          = errors.New("bots cannot be in group PMs")
	ErrNotGroupRoom        = errors.New("not a group room")
	ErrAlreadyInGroup      = errors.New("user already in group")
	ErrMinParticipants     = errors.New("group must have at least 2 participants")
	ErrTooManyParticipants = errors.New("group cannot have more than 50 participants")
	ErrNotCreator          = errors.New("only the group creator can do this")
	ErrCannotRemoveSelf    = errors.New("creator cannot remove themselves")
	ErrUserNotFound        = errors.New("user not found")
	ErrInvalidName         = errors.New("name must be at most 100 characters")
	ErrInvalidNotifyMode   = errors.New("invalid notify mode")
)

const (
	// MaxGroupParticipants caps a group PM. Every message fans out a Megolm key share to
	// each member's devices, so unbounded groups would make sends arbitrarily slow.
	MaxGroupParticipants = 50
	// MaxRoomNameRunes caps a group PM name.
	MaxRoomNameRunes = 100
)

// validName reports whether a (trimmed) room name fits the limit.
func validName(name string) bool {
	return utf8.RuneCountInString(name) <= MaxRoomNameRunes
}

// OnRoomSystemEvent is called when a group room has a system event (member added/removed, room renamed).
// It should create a system message and return its ID so the room's last_message_id can be updated.
// If nil, system messages are not created.
type OnRoomSystemEvent func(ctx context.Context, roomID int64, participantIDs []int64, eventType, payload string) (messageID int64, err error)

// FederationInfo answers "is this room federated, and what is its global identity" -
// read-only, safe for any process (the gateway's READY provider uses it too).
type FederationInfo interface {
	RoomFederation(ctx context.Context, roomID int64) *Federation
}

// Federator receives room lifecycle events so they can be relayed to the other
// instances whose users are in the room. Implemented by internal/federation; nil when
// this instance doesn't federate. Every hook is best-effort and must not block.
type Federator interface {
	FederationInfo
	AfterRoomCreated(ctx context.Context, room *RoomWithParticipants)
	// AnnounceBotPM asks the other participant's instance to open a PM with a bot, before it
	// exists here. It answers with the identity the PM goes by - the other side's own when it
	// had one already - and the id this instance is to give the room, or with a PM refusal.
	AnnounceBotPM(ctx context.Context, room *RoomWithParticipants) (roomID int64, fed *Federation, err error)
	AfterParticipantsChanged(ctx context.Context, room *RoomWithParticipants, removed []int64)
	AfterRoomUpdated(ctx context.Context, room *RoomWithParticipants)
	AfterTyping(ctx context.Context, roomID, userID int64)
}

type Service struct {
	repo          Repository
	user          auth.UserRepository
	redis         *redis.Client
	cfg           *config.Config
	onSystemEvent OnRoomSystemEvent
	spaceChecker  SpaceMemberChecker
	fedInfo       FederationInfo
	federator     Federator
	sharedSpace   SharedSpaceChecker
	// participantRemoved: see SetParticipantRemovedHook.
	participantRemoved func(ctx context.Context, roomID, userID int64)
}

func NewService(repo Repository, user auth.UserRepository, redis *redis.Client, cfg *config.Config, onSystemEvent OnRoomSystemEvent, spaceChecker SpaceMemberChecker) *Service {
	return &Service{repo: repo, user: user, redis: redis, cfg: cfg, onSystemEvent: onSystemEvent, spaceChecker: spaceChecker}
}

// SetFederator wires outbound federation (API process).
func (s *Service) SetFederator(f Federator) {
	s.federator = f
	s.fedInfo = f
}

// SetFederationInfo wires read-only federation metadata (gateway process).
func (s *Service) SetFederationInfo(f FederationInfo) {
	s.fedInfo = f
}

// FindLocalUser looks a local user up by username (case-insensitive).
func (s *Service) FindLocalUser(ctx context.Context, username string) (*auth.User, error) {
	return s.user.GetByUsername(ctx, username)
}

// localDomain is this instance's federation domain ("" when federation is off).
func (s *Service) localDomain() string {
	if s.cfg == nil {
		return ""
	}
	return s.cfg.Federation.Domain
}

// participantOf is the wire form of a user in a room. With federation on, every
// participant carries home_domain/origin_id so clients derive @origin:domain for E2EE.
func participantOf(u *auth.User, localDomain string) Participant {
	if u.IsDeleted() {
		// A tombstoned shadow: no profile, but still the same federated identity.
		p := Participant{ID: id.Format(u.ID), Deleted: true, Presence: auth.PublicPresence{Status: "offline"}}
		if localDomain != "" {
			p.HomeDomain = u.HomeDomain
			p.OriginID = id.Format(u.OriginID())
		}
		return p
	}
	p := Participant{
		ID:          id.Format(u.ID),
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Avatar:      u.Avatar,
		Banner:      u.Banner,
		Bio:         u.Bio,
		AboutMe:     u.AboutMe,
		PublicFlags: auth.PublicFlags(u),
		Bot:         u.Bot,
		System:      u.System,
		Presence:    auth.ToPublicPresence(u.Presence, true),
	}
	if localDomain != "" {
		p.HomeDomain = localDomain
		if u.IsRemote() {
			p.HomeDomain = u.HomeDomain
		}
		p.OriginID = id.Format(u.OriginID())
	}
	return p
}

// participantOrDeleted is participantOf, or - for an id whose user row is gone (a local
// account an administrator deleted; ids are never reused) - the deleted placeholder, so a
// PM keeps showing who it was with instead of silently losing a participant. Only call it
// when the user read succeeded: a failed read is not a deletion.
func participantOrDeleted(pid int64, u *auth.User, localDomain string) Participant {
	if u != nil {
		return participantOf(u, localDomain)
	}
	p := Participant{ID: id.Format(pid), Deleted: true, Presence: auth.PublicPresence{Status: "offline"}}
	if localDomain != "" {
		// A missing row is always one of ours (a shadow is a row too): same identity as
		// participantOf gives a local account, so clients keep the @id:domain they had.
		p.HomeDomain = localDomain
		p.OriginID = id.Format(pid)
	}
	return p
}

// enrich fills Participants (and the room's federation identity) for display.
func (s *Service) enrich(ctx context.Context, rwp *RoomWithParticipants) {
	if len(rwp.ParticipantIDs) > 0 {
		users, err := s.user.GetByIDs(ctx, rwp.ParticipantIDs)
		if err == nil {
			for i, pid := range rwp.ParticipantIDs {
				var u *auth.User
				if i < len(users) {
					u = users[i]
				}
				rwp.Participants = append(rwp.Participants, participantOrDeleted(pid, u, s.localDomain()))
			}
		}
	}
	if s.fedInfo != nil && rwp.Federation == nil {
		rwp.Federation = s.fedInfo.RoomFederation(ctx, rwp.ID)
	}
}

// LoadRoom returns a room with enriched participants (used by federation to build
// payloads and local events for rooms it just touched).
func (s *Service) LoadRoom(ctx context.Context, roomID int64) (*RoomWithParticipants, error) {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrRoomNotFound
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return nil, err
	}
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: ids}
	s.enrich(ctx, rwp)
	return rwp, nil
}

// RoomEventPayload is the ROOM_CREATE/ROOM_UPDATE shape clients expect.
func (s *Service) RoomEventPayload(rwp *RoomWithParticipants) map[string]interface{} {
	recipients := make([]string, len(rwp.ParticipantIDs))
	for i, pid := range rwp.ParticipantIDs {
		recipients[i] = id.Format(pid)
	}
	payload := map[string]interface{}{
		"id":           id.Format(rwp.ID),
		"type":         rwp.Type,
		"recipients":   recipients,
		"created_at":   rwp.CreatedAt,
		"participants": rwp.Participants,
	}
	if rwp.Name != "" {
		payload["name"] = rwp.Name
	}
	if rwp.Type == TypeGroupPM || rwp.CreatorID != 0 {
		payload["creator_id"] = id.Format(rwp.CreatorID)
	}
	payload["e2ee_enabled"] = rwp.E2EEOn()
	if rwp.Federation != nil {
		payload["federation"] = rwp.Federation
	}
	return payload
}

// PublishRoomEvent pushes a room event to the given local users. ROOM_CREATE gives them the
// room (roomCreateScope).
func (s *Service) PublishRoomEvent(ctx context.Context, rwp *RoomWithParticipants, eventType string, userIDs []int64) {
	if s.redis == nil || s.cfg == nil {
		return
	}
	sc := stargate.InRoom(rwp.SpaceID, rwp.ID)
	if eventType == "ROOM_CREATE" {
		sc = roomCreateScope(rwp.SpaceID, rwp.ID)
	}
	stargate.PublishToUsersIn(ctx, s.redis, userIDs, sc, eventType, s.RoomEventPayload(rwp), s.stargateRegion())
}

// roomCreateScope is ROOM_CREATE's scope: the event subscribes its recipients' sockets to the
// room as the gateway delivers it, so the room's next events (the official message, the
// "added" notice, the first reply) reach them without waiting for their client to subscribe.
func roomCreateScope(spaceID *int64, roomID int64) stargate.Scope {
	return stargate.InRoom(spaceID, roomID).Subscribing(roomID)
}

// PublishTypingFrom pushes TYPING_START for a (possibly remote) user without the
// per-user rate limit - the origin instance already applied it.
func (s *Service) PublishTypingFrom(ctx context.Context, roomID, userID int64) {
	if s.redis == nil || s.cfg == nil {
		return
	}
	payload := map[string]interface{}{
		"room_id":   id.Format(roomID),
		"user_id":   id.Format(userID),
		"timestamp": time.Now().Unix(),
	}
	// The relay names only the room; its space is one read away. A failed read still
	// delivers the event, without a space.
	sc := stargate.InRoom(nil, roomID)
	if room, err := s.repo.GetByID(ctx, roomID); err == nil && room != nil {
		sc = stargate.InRoom(room.SpaceID, roomID)
	}
	stargate.PublishToRoom(ctx, s.redis, sc, "TYPING_START", payload, s.cfg.Stargate.Region)
}

// CreateMirror stores a room announced by another instance, with the given local
// participant ids, and notifies them. No system messages: the origin relays its own.
func (s *Service) CreateMirror(ctx context.Context, room *Room, participantIDs []int64, fed *Federation) (*RoomWithParticipants, error) {
	if err := s.repo.Create(ctx, room, participantIDs); err != nil {
		return nil, err
	}
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: participantIDs, Federation: fed}
	s.enrich(ctx, rwp)
	s.PublishRoomEvent(ctx, rwp, "ROOM_CREATE", participantIDs)
	return rwp, nil
}

// ApplyParticipants reconciles a room's member set with `target` (adds/removes as
// needed) and notifies local users. Used for participant changes relayed by peers.
func (s *Service) ApplyParticipants(ctx context.Context, roomID int64, target []int64) (*RoomWithParticipants, error) {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrRoomNotFound
	}
	current, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return nil, err
	}
	want := make(map[int64]struct{}, len(target))
	for _, t := range target {
		want[t] = struct{}{}
	}
	have := make(map[int64]struct{}, len(current))
	for _, c := range current {
		have[c] = struct{}{}
	}
	var added, removed []int64
	for _, t := range target {
		if _, ok := have[t]; !ok {
			if err := s.repo.AddParticipant(ctx, roomID, t); err != nil {
				return nil, err
			}
			added = append(added, t)
		}
	}
	for _, c := range current {
		if _, ok := want[c]; !ok {
			if err := s.repo.RemoveParticipant(ctx, roomID, c); err != nil {
				return nil, err
			}
			removed = append(removed, c)
		}
	}
	rwp, err := s.LoadRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if len(added) > 0 || len(removed) > 0 {
		s.PublishRoomEvent(ctx, rwp, "ROOM_CREATE", added)
		var remaining []int64
		for _, pid := range rwp.ParticipantIDs {
			isNew := false
			for _, a := range added {
				if a == pid {
					isNew = true
					break
				}
			}
			if !isNew {
				remaining = append(remaining, pid)
			}
		}
		s.PublishRoomEvent(ctx, rwp, "ROOM_UPDATE", remaining)
		if s.redis != nil && s.cfg != nil {
			region := s.stargateRegion()
			sc := stargate.InRoom(room.SpaceID, roomID)
			for _, uid := range removed {
				stargate.PublishToUserIn(ctx, s.redis, uid, sc, "ROOM_LEAVE", map[string]interface{}{"room_id": id.Format(roomID)}, region)
				if s.participantRemoved != nil {
					s.participantRemoved(ctx, roomID, uid)
				}
			}
			if len(removed) > 0 && (room.E2EEEnabled == nil || *room.E2EEEnabled) {
				rotate := map[string]interface{}{"room_id": id.Format(roomID)}
				stargate.PublishToUsersIn(ctx, s.redis, rwp.ParticipantIDs, sc, "SESSION_ROTATE", rotate, region)
			}
		}
	}
	return rwp, nil
}

// ApplyRoomPatch updates name/E2EE for a mirrored room and notifies local users.
func (s *Service) ApplyRoomPatch(ctx context.Context, roomID int64, name *string, e2ee *bool) (*RoomWithParticipants, error) {
	if e2ee != nil {
		// A relayed change can do no more than a local one: encryption is a group setting
		// (UpdateRoomE2EEEnabled), and a 1:1 PM is never switched to plaintext from the wire.
		room, err := s.repo.GetByID(ctx, roomID)
		if err != nil {
			return nil, err
		}
		if room == nil {
			return nil, ErrRoomNotFound
		}
		if room.Type != TypeGroupPM {
			return nil, ErrNotGroupRoom
		}
	}
	if name != nil {
		if err := s.repo.UpdateRoomName(ctx, roomID, *name); err != nil {
			return nil, err
		}
	}
	if e2ee != nil {
		if err := s.repo.UpdateRoomE2EEEnabled(ctx, roomID, *e2ee); err != nil {
			return nil, err
		}
	}
	rwp, err := s.LoadRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	s.PublishRoomEvent(ctx, rwp, "ROOM_UPDATE", rwp.ParticipantIDs)
	if e2ee != nil && *e2ee && s.redis != nil && s.cfg != nil {
		rotate := map[string]interface{}{"room_id": id.Format(roomID)}
		stargate.PublishToUsersIn(ctx, s.redis, rwp.ParticipantIDs, stargate.InRoom(rwp.SpaceID, roomID), "SESSION_ROTATE", rotate, s.stargateRegion())
	}
	return rwp, nil
}

func (s *Service) fedRoomCreated(ctx context.Context, rwp *RoomWithParticipants) {
	if s.federator != nil {
		s.federator.AfterRoomCreated(ctx, rwp)
		// The hook registers the room's global identity (when it has remote members);
		// reflect it in the response so the creating client keys E2EE by it right away.
		rwp.Federation = s.federator.RoomFederation(ctx, rwp.ID)
	}
}

func (s *Service) fedParticipantsChanged(ctx context.Context, rwp *RoomWithParticipants, removed []int64) {
	if s.federator != nil {
		s.federator.AfterParticipantsChanged(ctx, rwp, removed)
	}
}

func (s *Service) fedRoomUpdated(ctx context.Context, rwp *RoomWithParticipants) {
	if s.federator != nil {
		s.federator.AfterRoomUpdated(ctx, rwp)
	}
}

func (s *Service) stargateRegion() string {
	if s.cfg == nil || s.cfg.Stargate.Region == "" {
		return "default"
	}
	return s.cfg.Stargate.Region
}

// usersExist returns ErrUserNotFound unless every id names a user row. Without this a
// client could create rooms with phantom participants (a typo'd id, or one guessed at).
func (s *Service) usersExist(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	users, err := s.user.GetByIDs(ctx, ids)
	if err != nil {
		return err
	}
	for _, u := range users {
		if u == nil {
			return ErrUserNotFound
		}
	}
	return nil
}

// CreatePM finds or creates a 1:1 PM room between actor and target.
// When actorID == targetID, creates a "notes" room (one-person PM for personal notes).
// Returns (room, true) when created, (room, false) when existing.
func (s *Service) CreatePM(ctx context.Context, actorID, targetID int64) (*RoomWithParticipants, bool, error) {
	if actorID != targetID {
		if err := s.usersExist(ctx, []int64{targetID}); err != nil {
			return nil, false, err
		}
	}
	existing, err := s.repo.GetPMRoom(ctx, actorID, targetID)
	if err != nil {
		return nil, false, err
	}
	botPM, remote, err := s.isBotPM(ctx, actorID, targetID)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		ids, _ := s.repo.GetParticipants(ctx, existing.ID)
		rwp := &RoomWithParticipants{Room: *existing, ParticipantIDs: ids}
		if botPM && existing.E2EEOn() {
			// A PM with a bot opened before bot PMs became plaintext: it could never be
			// answered. Switch it now, and tell both sides so the client shows the notice
			// and sends in the clear. Messages already in it stay encrypted. Across instances
			// both copies switch or neither does.
			if remote {
				off := false
				ask := *rwp
				ask.E2EEEnabled = &off
				if _, _, err := s.announceBotPM(ctx, &ask); err != nil {
					logger.Warn("rooms", "bot PM %d stays encrypted: %v", existing.ID, err)
					s.enrich(ctx, rwp)
					return rwp, false, nil
				}
			}
			if err := s.SwitchBotPM(ctx, rwp); err != nil {
				return nil, false, err
			}
			return rwp, false, nil
		}
		s.enrich(ctx, rwp)
		return rwp, false, nil
	}
	if err := s.checkPMAllowed(ctx, actorID, targetID); err != nil {
		return nil, false, err
	}
	roomID := id.Next()
	room := &Room{
		ID:       roomID,
		Type:     TypePM,
		SpaceID:  nil,
		ParentID: nil,
		Name:     "",
		Topic:    "",
	}
	if botPM {
		off := false
		room.E2EEEnabled = &off
	}
	participantIDs := []int64{actorID, targetID}
	if actorID == targetID {
		participantIDs = []int64{actorID}
	}
	rwp := &RoomWithParticipants{
		Room:           *room,
		ParticipantIDs: participantIDs,
	}
	announced := botPM && remote
	if announced {
		// Asked first and waited for, unlike a PM between people: the person's own instance
		// holds their "PMs from bots" setting and their blocks, and a bot must be told no
		// rather than be left posting into a room nobody else has.
		roomID, fed, err := s.announceBotPM(ctx, rwp)
		if err != nil {
			return nil, false, err
		}
		room.ID, rwp.ID, rwp.Federation = roomID, roomID, fed
	}
	if err := s.repo.Create(ctx, room, participantIDs); err != nil {
		return nil, false, err
	}
	rwp.Room = *room // Create stamps it
	s.enrich(ctx, rwp)
	if actorID != targetID && !announced {
		s.fedRoomCreated(ctx, rwp)
	}
	// Real-time: the new PM with the full room goes to both participants - the creator's
	// other sessions learn of it too, as Discord sends CHANNEL_CREATE to the creator - or to
	// the creator alone for their notes room.
	s.PublishRoomEvent(ctx, rwp, "ROOM_CREATE", participantIDs)
	return rwp, true, nil
}

func (s *Service) announceBotPM(ctx context.Context, rwp *RoomWithParticipants) (int64, *Federation, error) {
	if s.federator == nil {
		return 0, nil, ErrBotPMUnreachable
	}
	return s.federator.AnnounceBotPM(ctx, rwp)
}

// SwitchBotPM turns an encrypted PM with a bot to plaintext and tells its people. The caller
// has established that it is one (isBotPM).
func (s *Service) SwitchBotPM(ctx context.Context, rwp *RoomWithParticipants) error {
	if err := s.repo.UpdateRoomE2EEEnabled(ctx, rwp.ID, false); err != nil {
		return err
	}
	off := false
	rwp.E2EEEnabled = &off
	if len(rwp.Participants) == 0 {
		s.enrich(ctx, rwp)
	}
	s.PublishRoomEvent(ctx, rwp, "ROOM_UPDATE", rwp.ParticipantIDs)
	return nil
}

// ExistingPM is the 1:1 PM between two users, or nil.
func (s *Service) ExistingPM(ctx context.Context, a, b int64) (*Room, error) {
	return s.repo.GetPMRoom(ctx, a, b)
}

// EnsureSystemPM returns the plain-text direct message between the instance's official
// account (systemID) and a user, creating it if it does not exist. Unlike CreatePM it skips
// the PM-policy and block checks - the official account may always reach a user - and flags
// the room plain-text, because that account has no encryption keys. A freshly created room
// is announced to the user so their client shows it right away.
func (s *Service) EnsureSystemPM(ctx context.Context, systemID, userID int64) (*RoomWithParticipants, bool, error) {
	existing, err := s.repo.GetPMRoom(ctx, systemID, userID)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		ids, _ := s.repo.GetParticipants(ctx, existing.ID)
		rwp := &RoomWithParticipants{Room: *existing, ParticipantIDs: ids}
		s.enrich(ctx, rwp)
		return rwp, false, nil
	}
	off := false
	room := &Room{ID: id.Next(), Type: TypePM, E2EEEnabled: &off}
	participantIDs := []int64{systemID, userID}
	if err := s.repo.Create(ctx, room, participantIDs); err != nil {
		return nil, false, err
	}
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: participantIDs}
	s.enrich(ctx, rwp)
	if s.redis != nil && s.cfg != nil {
		payload := map[string]interface{}{
			"id":           id.Format(room.ID),
			"type":         TypePM,
			"recipients":   []string{id.Format(systemID), id.Format(userID)},
			"created_at":   room.CreatedAt,
			"participants": rwp.Participants,
			"e2ee_enabled": false,
		}
		stargate.PublishToUserIn(ctx, s.redis, userID, roomCreateScope(nil, room.ID), "ROOM_CREATE", payload, s.stargateRegion())
	}
	return rwp, true, nil
}

// CreateGroupPM creates a group PM with the given name and participants (actor is always included).
// All participant IDs must be friends of the actor (not enforced here; can be added).
func (s *Service) CreateGroupPM(ctx context.Context, actorID int64, name string, participantIDs []int64) (*RoomWithParticipants, error) {
	seen := map[int64]struct{}{actorID: {}}
	allIDs := []int64{actorID}
	for _, pid := range participantIDs {
		if pid == actorID {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		allIDs = append(allIDs, pid)
	}
	if len(allIDs) < 2 {
		return nil, ErrMinParticipants
	}
	if len(allIDs) > MaxGroupParticipants {
		return nil, ErrTooManyParticipants
	}
	if !validName(name) {
		return nil, ErrInvalidName
	}
	if err := s.usersExist(ctx, allIDs[1:]); err != nil {
		return nil, err
	}
	if err := s.refuseBotsInGroups(ctx, allIDs); err != nil {
		return nil, err
	}
	for _, pid := range allIDs[1:] {
		if err := s.checkPMAllowed(ctx, actorID, pid); err != nil {
			return nil, err
		}
	}
	roomID := id.Next()
	room := &Room{
		ID:        roomID,
		Type:      TypeGroupPM,
		SpaceID:   nil,
		ParentID:  nil,
		Name:      name,
		Topic:     "",
		CreatorID: actorID,
	}
	if err := s.repo.Create(ctx, room, allIDs); err != nil {
		return nil, err
	}
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: allIDs}
	s.enrich(ctx, rwp)
	s.fedRoomCreated(ctx, rwp)
	s.PublishRoomEvent(ctx, rwp, "ROOM_CREATE", allIDs)
	return rwp, nil
}

// AddParticipant adds a user to a group PM. Caller must be a participant; room must be TypeGroupPM.
func (s *Service) AddParticipant(ctx context.Context, actorID, roomID, targetID int64) error {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return ErrRoomNotFound
	}
	if room.Type != TypeGroupPM {
		return ErrNotGroupRoom
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return err
	}
	actorIn := false
	for _, pid := range ids {
		if pid == actorID {
			actorIn = true
			break
		}
	}
	if !actorIn {
		return ErrNotParticipant
	}
	for _, pid := range ids {
		if pid == targetID {
			return ErrAlreadyInGroup
		}
	}
	if len(ids) >= MaxGroupParticipants {
		return ErrTooManyParticipants
	}
	if err := s.usersExist(ctx, []int64{targetID}); err != nil {
		return err
	}
	if err := s.refuseBotsInGroups(ctx, []int64{actorID, targetID}); err != nil {
		return err
	}
	if err := s.checkPMAllowed(ctx, actorID, targetID); err != nil {
		return err
	}
	if err := s.repo.AddParticipant(ctx, roomID, targetID); err != nil {
		return err
	}
	newIDs, _ := s.repo.GetParticipants(ctx, roomID)
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: newIDs}
	s.enrich(ctx, rwp)
	// The room before the notice: ROOM_CREATE subscribes the person added as it reaches them,
	// so "X added Y" below arrives live on every socket they have.
	if s.redis != nil && s.cfg != nil {
		payload := s.RoomEventPayload(rwp)
		region := s.stargateRegion()
		stargate.PublishToUserIn(ctx, s.redis, targetID, roomCreateScope(room.SpaceID, room.ID), "ROOM_CREATE", payload, region)
		stargate.PublishToUsersIn(ctx, s.redis, ids, stargate.InRoom(room.SpaceID, room.ID), "ROOM_UPDATE", payload, region)
	}
	// System message: X added Y
	if s.onSystemEvent != nil {
		payload := `{"actor_id":"` + id.Format(actorID) + `","user_id":"` + id.Format(targetID) + `"}`
		if msgID, err := s.onSystemEvent(ctx, roomID, newIDs, "member_added", payload); err == nil {
			_ = s.repo.UpdateLastMessageID(ctx, roomID, newIDs, msgID)
		}
	}
	s.fedParticipantsChanged(ctx, rwp, nil)
	return nil
}

// RemoveParticipant removes a user from a group PM.
// - If targetID == actorID: "leave group" — any participant can remove themselves.
// - Otherwise: only the group creator can remove another member; at least 2 participants must remain.
func (s *Service) RemoveParticipant(ctx context.Context, actorID, roomID, targetID int64) error {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return ErrRoomNotFound
	}
	if room.Type != TypeGroupPM {
		return ErrNotGroupRoom
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return err
	}
	actorIn := false
	targetIn := false
	for _, pid := range ids {
		if pid == actorID {
			actorIn = true
		}
		if pid == targetID {
			targetIn = true
		}
	}
	if !actorIn {
		return ErrNotParticipant
	}
	if !targetIn {
		return ErrRoomNotFound
	}
	leaveSelf := targetID == actorID
	if !leaveSelf {
		if room.CreatorID != 0 && room.CreatorID != actorID {
			return ErrNotCreator
		}
		if targetID == room.CreatorID {
			return ErrCannotRemoveSelf
		}
		if len(ids) <= 2 {
			return ErrMinParticipants
		}
	}
	if err := s.repo.RemoveParticipant(ctx, roomID, targetID); err != nil {
		return err
	}
	remaining, _ := s.repo.GetParticipants(ctx, roomID)
	if s.onSystemEvent != nil {
		var eventType, payload string
		if leaveSelf {
			eventType = "member_left"
			payload = `{"user_id":"` + id.Format(targetID) + `"}`
		} else {
			eventType = "member_removed"
			payload = `{"actor_id":"` + id.Format(actorID) + `","user_id":"` + id.Format(targetID) + `"}`
		}
		if msgID, err := s.onSystemEvent(ctx, roomID, remaining, eventType, payload); err == nil {
			_ = s.repo.UpdateLastMessageID(ctx, roomID, remaining, msgID)
		}
	}
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: remaining}
	s.enrich(ctx, rwp)
	if s.redis != nil && s.cfg != nil {
		payload := s.RoomEventPayload(rwp)
		region := s.stargateRegion()
		sc := stargate.InRoom(room.SpaceID, roomID)
		stargate.PublishToUsersIn(ctx, s.redis, remaining, sc, "ROOM_UPDATE", payload, region)
		stargate.PublishToUserIn(ctx, s.redis, targetID, sc, "ROOM_LEAVE", map[string]interface{}{"room_id": id.Format(roomID)}, region)
		if s.participantRemoved != nil {
			s.participantRemoved(ctx, roomID, targetID)
		}
		// A Megolm group session has no cryptographic revocation on its own - anyone who
		// had the session key can still decrypt anything encrypted under it. Removing a
		// member only matters in practice if the remaining members rotate to a fresh
		// outbound session afterward; this tells their clients to do that.
		if room.E2EEEnabled == nil || *room.E2EEEnabled {
			rotatePayload := map[string]interface{}{"room_id": id.Format(roomID)}
			stargate.PublishToUsersIn(ctx, s.redis, remaining, sc, "SESSION_ROTATE", rotatePayload, region)
		}
	}
	s.fedParticipantsChanged(ctx, rwp, []int64{targetID})
	return nil
}

// UpdateRoomName updates a group PM's name. Only the group creator can rename.
func (s *Service) UpdateRoomName(ctx context.Context, actorID, roomID int64, name string) error {
	if !validName(name) {
		return ErrInvalidName
	}
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return ErrRoomNotFound
	}
	if room.Type != TypeGroupPM {
		return ErrNotGroupRoom
	}
	if room.CreatorID != 0 && room.CreatorID != actorID {
		return ErrNotCreator
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return err
	}
	actorIn := false
	for _, pid := range ids {
		if pid == actorID {
			actorIn = true
			break
		}
	}
	if !actorIn {
		return ErrNotParticipant
	}
	oldName := room.Name
	if err := s.repo.UpdateRoomName(ctx, roomID, name); err != nil {
		return err
	}
	room.Name = name
	// System message: X renamed the group to Y
	if s.onSystemEvent != nil {
		payload, _ := json.Marshal(map[string]string{
			"actor_id": id.Format(actorID),
			"old_name": oldName,
			"new_name": name,
		})
		if msgID, err := s.onSystemEvent(ctx, roomID, ids, "room_renamed", string(payload)); err == nil {
			_ = s.repo.UpdateLastMessageID(ctx, roomID, ids, msgID)
		}
	}
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: ids}
	s.enrich(ctx, rwp)
	s.PublishRoomEvent(ctx, rwp, "ROOM_UPDATE", ids)
	s.fedRoomUpdated(ctx, rwp)
	return nil
}

// UpdateRoomE2EEEnabled sets whether messages in the group are E2EE. Only the group creator can change.
func (s *Service) UpdateRoomE2EEEnabled(ctx context.Context, actorID, roomID int64, enabled bool) error {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return ErrRoomNotFound
	}
	if room.Type != TypeGroupPM {
		return ErrNotGroupRoom
	}
	if room.CreatorID != 0 && room.CreatorID != actorID {
		return ErrNotCreator
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return err
	}
	actorIn := false
	for _, pid := range ids {
		if pid == actorID {
			actorIn = true
			break
		}
	}
	if !actorIn {
		return ErrNotParticipant
	}
	wasOn := room.E2EEEnabled == nil || *room.E2EEEnabled
	if err := s.repo.UpdateRoomE2EEEnabled(ctx, roomID, enabled); err != nil {
		return err
	}
	room.E2EEEnabled = &enabled
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: ids}
	s.enrich(ctx, rwp)
	// Every participant's client must learn the new setting right away: it decides
	// whether the next send goes out as ciphertext or plaintext, and a client that missed
	// the change would populate the wrong column and be rejected.
	s.PublishRoomEvent(ctx, rwp, "ROOM_UPDATE", ids)
	if enabled && !wasOn && s.redis != nil && s.cfg != nil {
		// Same reasoning as spaces.Service.UpdateRoom: a Megolm session left over from an
		// earlier E2EE stint may still be shared with people who have since left.
		rotate := map[string]interface{}{"room_id": id.Format(roomID)}
		stargate.PublishToUsersIn(ctx, s.redis, ids, stargate.InRoom(room.SpaceID, roomID), "SESSION_ROTATE", rotate, s.stargateRegion())
	}
	s.fedRoomUpdated(ctx, rwp)
	return nil
}

// participantFetchConcurrency bounds the parallel room_participants reads in ListRooms.
const participantFetchConcurrency = 8

// ListRooms returns rooms the user participates in (PMs first, ordered by recency).
//
// The room rows come from one batched read; the per-room participant partitions are
// read concurrently. This used to be two sequential queries per room, which made READY
// (which calls this) grow linearly with the number of conversations a user has.
// ListVisibleRooms is ListRooms for GET /rooms: a space room is listed only when the user
// may view it. A rooms_by_user row says a message once fanned out to them, not that they
// may see the room - a private channel hidden from a member, or the rooms of a space they
// have since left, would otherwise be listed with name, topic and activity. (READY does
// this filtering itself, per space, from the permission snapshot.)
func (s *Service) ListVisibleRooms(ctx context.Context, userID int64) ([]RoomWithParticipants, error) {
	all, err := s.ListRooms(ctx, userID)
	if err != nil || s.spaceChecker == nil {
		return all, err
	}
	out := all[:0]
	for _, r := range all {
		if r.SpaceID != nil {
			perms, err := s.spaceChecker.EffectiveChannelPermissions(ctx, userID, *r.SpaceID, r.ID)
			if err != nil || !permissions.Has(perms, permissions.PermViewRoom) {
				continue
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Service) ListRooms(ctx context.Context, userID int64) ([]RoomWithParticipants, error) {
	rows, err := s.repo.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	mentionCounts, _ := s.repo.GetMentionCounts(ctx, userID)
	roomIDs := make([]int64, 0, len(rows))
	for _, row := range rows {
		roomIDs = append(roomIDs, row.RoomID)
	}
	roomObjs, err := s.repo.GetByIDs(ctx, roomIDs)
	if err != nil {
		return nil, err
	}
	participants := make([][]int64, len(rows))
	var wg sync.WaitGroup
	sem := make(chan struct{}, participantFetchConcurrency)
	for i := range rows {
		if roomObjs[i] == nil {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go safego.Run("rooms", func() {
			defer wg.Done()
			defer func() { <-sem }()
			participants[i], _ = s.repo.GetParticipants(ctx, rows[i].RoomID)
		})
	}
	wg.Wait()
	out := make([]RoomWithParticipants, 0, len(rows))
	for i, row := range rows {
		room := roomObjs[i]
		if room == nil {
			continue
		}

		canonicalPrivate := s.cfg != nil && s.cfg.Stargate.RoomPreviewRecovery && isPrivatePreviewRoom(room) && room.LastMessageRevision != nil
		if canonicalPrivate && !s.canAccessLoaded(ctx, userID, room, participants[i]) {
			continue
		}
		rwp := RoomWithParticipants{Room: *room, ParticipantIDs: participants[i]}
		// Space rooms carry their tail on the room itself (space messages do not
		// update every rooms_by_user row). Legacy private rooms fall back to the
		// per-user index until RoomPreviewRecovery stamps LastMessageRevision.
		if isPrivatePreviewRoom(room) && !canonicalPrivate && row.LastMessageID != nil {
			rwp.LastMessageID = row.LastMessageID
		}
		rwp.LastReadMessageID = row.LastReadMessageID
		rwp.MentionCount = row.DisplayMentionCount(mentionCounts[row.RoomID])
		rwp.Muted = row.Muted
		rwp.MutedUntil = row.MutedUntil
		rwp.NotifyMode = row.NotifyMode
		out = append(out, rwp)
	}
	sort.Slice(out, func(i, j int) bool {
		ida, idb := int64(0), int64(0)
		if out[i].LastMessageID != nil {
			ida = *out[i].LastMessageID
		}
		if out[j].LastMessageID != nil {
			idb = *out[j].LastMessageID
		}
		return ida > idb
	})

	// Enrich with participant details for display (PM names, etc.)
	allIDs := make(map[int64]struct{})
	for _, r := range out {
		for _, pid := range r.ParticipantIDs {
			allIDs[pid] = struct{}{}
		}
	}
	ids := make([]int64, 0, len(allIDs))
	for pid := range allIDs {
		ids = append(ids, pid)
	}
	if len(ids) > 0 {
		users, err := s.user.GetByIDs(ctx, ids)
		if err == nil {
			byID := make(map[int64]*auth.User)
			for i := range ids {
				if i < len(users) && users[i] != nil {
					byID[ids[i]] = users[i]
				}
			}
			localDomain := s.localDomain()
			for i := range out {
				for _, pid := range out[i].ParticipantIDs {
					out[i].Participants = append(out[i].Participants, participantOrDeleted(pid, byID[pid], localDomain))
				}
			}
		}
	}
	if s.fedInfo != nil {
		for i := range out {
			out[i].Federation = s.fedInfo.RoomFederation(ctx, out[i].ID)
		}
	}
	return out, nil
}

const typingRateLimitSec = 5

// Typing publishes TYPING_START to the room. No persistence. Rate-limited per user/room.
func (s *Service) Typing(ctx context.Context, userID, roomID int64) error {
	// Reserve the window before reading the room. A duplicate is a silent
	// no-op. Only the caller that checks current access can publish or relay.
	if s.redis != nil && s.cfg != nil {
		key := "typing:" + strconv.FormatInt(userID, 10) + ":" + strconv.FormatInt(roomID, 10)
		if set, _ := s.redis.SetNX(ctx, key, "1", typingRateLimitSec*time.Second).Result(); !set {
			return nil
		}
	}
	room, allowed, err := s.CheckAccess(ctx, userID, roomID)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrNotParticipant
	}
	if s.redis == nil || s.cfg == nil {
		return nil
	}
	payload := map[string]interface{}{
		"room_id":   id.Format(roomID),
		"user_id":   id.Format(userID),
		"timestamp": time.Now().Unix(),
	}
	stargate.PublishToRoom(ctx, s.redis, stargate.InRoom(room.SpaceID, roomID), "TYPING_START", payload, s.cfg.Stargate.Region)
	if s.federator != nil {
		s.federator.AfterTyping(ctx, roomID, userID)
	}
	return nil
}

// canAccessLoaded is the pure access rule shared by every call site: either a
// room participant (PM/group PM), or - for space text/voice rooms - a member
// of the owning space. Takes already-loaded room + participants so callers
// that need that data anyway (GetRoom, Ack) don't fetch it twice.
func (s *Service) canAccessLoaded(ctx context.Context, userID int64, room *Room, participantIDs []int64) bool {
	if room.SpaceID != nil {
		// A space room is reachable only if the user can actually view it. Space
		// membership is not enough: a private channel denies PermViewRoom to the roles
		// that must not see it, and this is the one gate the realtime gateway shares with
		// REST message access, so the two cannot drift. Fail closed on any error.
		if s.spaceChecker == nil {
			return false
		}
		perms, err := s.spaceChecker.EffectiveChannelPermissions(ctx, userID, *room.SpaceID, room.ID)
		return err == nil && permissions.Has(perms, permissions.PermViewRoom)
	}
	for _, pid := range participantIDs {
		if pid == userID {
			return true
		}
	}
	return false
}

// CanAccess reports whether userID may access roomID. Used by callers (e.g. the
// Stargate channel authorizer) that don't already have the room/participants
// loaded; the REST handlers use canAccessLoaded directly to avoid refetching. Unlike
// canAccessLoaded, a space room's permission error comes back as the error (a member who
// is not one is spaces.ErrNotMember), so a caller can tell a refusal from a failed read.
func (s *Service) CanAccess(ctx context.Context, userID, roomID int64) (bool, error) {
	_, ok, err := s.CheckAccess(ctx, userID, roomID)
	return ok, err
}

// CheckAccess is CanAccess that also returns the room it read, so the gateway learns which
// space a channel belongs to from the same read (nil when the room is missing or unread).
func (s *Service) CheckAccess(ctx context.Context, userID, roomID int64) (*Room, bool, error) {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil {
		return nil, false, err
	}
	if room == nil {
		return nil, false, ErrRoomNotFound
	}
	if room.SpaceID != nil && s.spaceChecker != nil {
		// Keep a failed authority read distinct from a denial. Gateway reconciliation
		// uses the error to fence uncertain access rather than treating it as allowed.
		perms, err := s.spaceChecker.EffectiveChannelPermissions(ctx, userID, *room.SpaceID, room.ID)
		if err != nil {
			return room, false, err
		}
		return room, permissions.Has(perms, permissions.PermViewRoom), nil
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return room, false, err
	}
	return room, s.canAccessLoaded(ctx, userID, room, ids), nil
}

// GetRoom returns a room by ID if the user is a participant or (for space rooms) a space member.
func (s *Service) GetRoom(ctx context.Context, userID, roomID int64) (*RoomWithParticipants, error) {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return nil, ErrRoomNotFound
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if !s.canAccessLoaded(ctx, userID, room, ids) {
		return nil, ErrNotParticipant
	}
	rwp := &RoomWithParticipants{Room: *room, ParticipantIDs: ids}
	row, _ := s.repo.GetRoomRow(ctx, userID, roomID)
	rawMentions, _ := s.repo.GetMentionCount(ctx, userID, roomID)
	if row != nil {
		rwp.LastReadMessageID = row.LastReadMessageID
		rwp.Muted = row.Muted
		rwp.MutedUntil = row.MutedUntil
		rwp.NotifyMode = row.NotifyMode
	}
	rwp.MentionCount = row.DisplayMentionCount(rawMentions)
	s.enrich(ctx, rwp)
	return rwp, nil
}

// GetUserRoomRow returns the rooms_by_user row for (userID, roomID), if any.
func (s *Service) GetUserRoomRow(ctx context.Context, userID, roomID int64) (*RoomRow, error) {
	return s.repo.GetRoomRow(ctx, userID, roomID)
}

// UserRoomRows returns every rooms_by_user row of a user keyed by room id in one read.
func (s *Service) UserRoomRows(ctx context.Context, userID int64) (map[int64]*RoomRow, error) {
	rows, err := s.repo.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*RoomRow, len(rows))
	for i := range rows {
		out[rows[i].RoomID] = &rows[i]
	}
	return out, nil
}

// Ack marks messages up to messageID as read for the user in the room.
// Publishes MESSAGE_ACK to the user's channel (for multi-session sync).
func (s *Service) Ack(ctx context.Context, userID, roomID, messageID int64) error {
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return ErrRoomNotFound
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return err
	}
	if !s.canAccessLoaded(ctx, userID, room, ids) {
		return ErrNotParticipant
	}
	// Clamp to the room's actual last message: snowflakes encode time, so an unvalidated
	// ack would let a client permanently suppress unread state by acking an id that
	// doesn't exist yet.
	// A recovered empty room has no message a client can acknowledge.
	if s.cfg != nil && s.cfg.Stargate.RoomPreviewRecovery && isRegionalReadRoom(room) && room.LastMessageID == nil {
		return nil
	}
	if room.LastMessageID != nil && messageID > *room.LastMessageID {
		messageID = *room.LastMessageID
	}
	// A viewport ACK can stop in older history. The counter has no per-message
	// positions, so keep its baseline until the reader reaches the live tail;
	// resetting it for a partial ACK loses mentions they have not seen yet.
	caughtUp := room.LastMessageID == nil || messageID >= *room.LastMessageID
	if row, err := s.repo.GetRoomRow(ctx, userID, roomID); err == nil && row != nil && row.LastReadMessageID != nil {
		// ACK cursor is monotonic; ignore stale backwards ACKs - but a non-advancing ack must
		// still be able to clear a STRANDED mention badge. A mention whose message was later
		// deleted leaves room_mention_counts above the baseline with nothing newer to ack (the
		// read cursor was healed down to a surviving message), so the room reads as "caught up"
		// yet the badge never clears. Reset the baseline here (what a normal ack does) so opening
		// the room finally clears it - this is what retires ghosts that predate the delete-time
		// rollback.
		if messageID <= *row.LastReadMessageID {
			if messageID == *row.LastReadMessageID && caughtUp {
				s.clearStrandedMentions(ctx, userID, room, row)
			}
			return nil
		}
	}
	ctx, readReceipt := BeginReadMutation(ctx, s.repo, room)
	if err := s.repo.UpdateReadState(ctx, userID, roomID, messageID); err != nil {
		if errors.Is(err, ErrReadCursorUnchanged) {
			return nil
		}
		return err
	}
	if !readReceipt.HandlesMentionBaseline() && caughtUp {
		if total, ok := s.mentionCountAtCursor(ctx, userID, roomID, messageID); ok {
			if err := s.repo.SetMentionCountBaseline(ctx, userID, roomID, int64(total)); err != nil {
				// non-fatal: read cursor is already persisted; worst case the mention badge
				// stays stale until the next successful ack clears it.
			}
		}
	}
	if s.redis != nil && s.cfg != nil {
		region := s.cfg.Stargate.Region
		if region == "" {
			region = "default"
		}
		payload := map[string]interface{}{
			"room_id":              id.Format(roomID),
			"message_id":           id.Format(messageID),
			"last_read_message_id": id.Format(messageID),
		}
		publishErr := stargate.PublishToUserIn(ctx, s.redis, userID, stargate.InRoom(room.SpaceID, roomID), "MESSAGE_ACK", payload, region)
		readReceipt.Complete(ctx, userID, roomID, publishErr)
	}
	// Read on one device: clear what a closed app is still showing on the others.
	var spaceID int64
	if room.SpaceID != nil {
		spaceID = *room.SpaceID
	}
	push.EnqueueRead(ctx, s.redis, userID, roomID, room.Type, spaceID, messageID)
	return nil
}

// Read the counter before rechecking the tail. A message can arrive between the
// initial room read and the counter read; its increment must not be acknowledged
// by an older viewport position. Increments after this snapshot stay above it.
func (s *Service) mentionCountAtCursor(ctx context.Context, userID, roomID, messageID int64) (int, bool) {
	total, err := s.repo.GetMentionCount(ctx, userID, roomID)
	if err != nil {
		return 0, false
	}
	latest, err := s.repo.GetByID(ctx, roomID)
	if err != nil || latest == nil || (latest.LastMessageID != nil && *latest.LastMessageID > messageID) {
		return 0, false
	}
	return total, true
}

// clearStrandedMentions resets a user's mention baseline to the current raw total (so the
// displayed badge becomes zero) when the total is ahead of the baseline, and tells the user's
// other sessions. Only an equal-cursor ACK at the live tail may clear these counts;
// the counter snapshot is followed by another tail check to preserve newer mentions.
func (s *Service) clearStrandedMentions(ctx context.Context, userID int64, room *Room, row *RoomRow) {
	roomID := room.ID
	if row == nil || row.LastReadMessageID == nil {
		return
	}
	total, ok := s.mentionCountAtCursor(ctx, userID, roomID, *row.LastReadMessageID)
	if !ok {
		return
	}
	baseline := int64(0)
	if row != nil && row.MentionCountBaseline != nil {
		baseline = *row.MentionCountBaseline
	}
	if int64(total) <= baseline {
		return
	}
	ctx, readReceipt := BeginReadMutation(ctx, s.repo, room)
	if err := s.repo.SetMentionCountBaseline(ctx, userID, roomID, int64(total)); err != nil {
		return
	}
	if s.redis != nil && s.cfg != nil {
		region := s.cfg.Stargate.Region
		if region == "" {
			region = "default"
		}
		publishErr := stargate.PublishToUserIn(ctx, s.redis, userID, stargate.InRoom(room.SpaceID, roomID), "MESSAGE_MENTION_UPDATE", map[string]interface{}{
			"room_id":       id.Format(roomID),
			"mention_count": int64(0),
		}, region)
		readReceipt.Complete(ctx, userID, roomID, publishErr)
	}
}

// SetRoomNotifySettings updates the caller's own mute/notify-mode override for a room.
// This is purely personal state (not visible to anyone else in the room), so the only
// access check is "can this user see the room at all" - the same rule as Ack. Publishes to
// the user's own channel (not the room) so muting on one device is reflected on every
// other session immediately, matching how MESSAGE_ACK already keeps read state in sync.
func (s *Service) SetRoomNotifySettings(ctx context.Context, userID, roomID int64, muted bool, mutedUntil *time.Time, notifyMode int) error {
	if !ValidNotifyMode(notifyMode) {
		return ErrInvalidNotifyMode
	}
	room, err := s.repo.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return ErrRoomNotFound
	}
	ids, err := s.repo.GetParticipants(ctx, roomID)
	if err != nil {
		return err
	}
	if !s.canAccessLoaded(ctx, userID, room, ids) {
		return ErrNotParticipant
	}
	// A timed mute already in the past is the same as no mute - store it as such rather
	// than persisting a value every future read has to re-decide is expired.
	if mutedUntil != nil && !mutedUntil.After(time.Now().UTC()) {
		mutedUntil = nil
	}
	if err := s.repo.SetRoomNotifySettings(ctx, userID, roomID, muted, mutedUntil, notifyMode); err != nil {
		return err
	}
	if s.redis != nil && s.cfg != nil {
		region := s.cfg.Stargate.Region
		if region == "" {
			region = "default"
		}
		payload := map[string]interface{}{
			"room_id":     id.Format(roomID),
			"muted":       muted,
			"notify_mode": notifyMode,
		}
		if mutedUntil != nil {
			payload["muted_until"] = *mutedUntil
		}
		stargate.PublishToUserIn(ctx, s.redis, userID, stargate.InRoom(room.SpaceID, roomID), "ROOM_NOTIFY_SETTINGS_UPDATE", payload, region)
	}
	return nil
}

// GetMentionCounts returns every room's mention count for a user (one query).
func (s *Service) GetMentionCounts(ctx context.Context, userID int64) (map[int64]int, error) {
	return s.repo.GetMentionCounts(ctx, userID)
}
