package spaces

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

var (
	ErrSpaceNotFound               = errors.New("space not found")
	ErrNotMember                   = errors.New("not a member of this space")
	ErrNotSpaceOwner               = errors.New("only the space owner can do this")
	ErrInviteNotFound              = errors.New("invite not found")
	ErrInsufficientSpacePermission = errors.New("insufficient permissions for this space")
	ErrInvalidSpaceName            = errors.New("space name must be 1-100 characters")
	ErrNothingToPatch              = errors.New("no fields to update")
	ErrBanned                      = errors.New("banned from this space")
	ErrCannotModerateOwner         = errors.New("cannot kick or ban the space owner")
	ErrOwnerCannotLeave            = errors.New("space owner must transfer ownership or delete the space before leaving")
	ErrInvalidDescription          = errors.New("description must be at most 1000 characters")
)

const (
	MaxSpaceNameRunes        = 100
	MaxSpaceDescriptionRunes = 1000
	MaxBanReasonRunes        = 512
)

type Service struct {
	repo         Repository
	roomRepo     rooms.Repository
	userRepo     auth.UserRepository
	redis        *redis.Client
	cfg          *config.Config
	previewReads singleflight.Group
	// systemMessenger is nil until routes wire one in (see SetSystemMessenger).
	systemMessenger SystemMessenger
	// fed relays changes to the other instances in a space and forwards a mirror's
	// member actions to the origin; fedInfo is its read-only part (see federation.go).
	fed     Federator
	fedInfo FederationInfo
	// events keeps the space's events (service_events.go), nil with a repository that has none;
	// notify is a word to an account from the instance, for their reminders.
	events      EventStore
	eventCounts eventCounts
	notify      func(ctx context.Context, userID int64, text string) error
	// commands keeps who may use bots' commands (command_settings.go), nil with a repository
	// that has none; botCache is the bots of each space.
	commands CommandStore
	botCache botCache
	// trust keeps what was approved and reported of each bot, bots what they ask for (bot_trust.go).
	trust BotTrustStore
	// timeouts is nil only in tests whose repository has none.
	timeouts TimeoutStore
	// automod keeps the space's own automod rules, nil likewise; automodSets has them compiled.
	automod     AutomodStore
	automodSets automodCache
	bots        BotDirectory
	// now is time.Now; tests set it.
	now func() time.Time
	// memberRemoved: see SetMemberRemovedHook.
	memberRemoved func(ctx context.Context, spaceID, userID int64)
	// roomRemoved: see SetRoomRemovedHook.
	roomRemoved func(ctx context.Context, spaceID, roomID int64)
	// accessLost: see SetRoomAccessLostHook.
	accessLost func(ctx context.Context, spaceID, roomID int64, userIDs []int64)
	// permsChanged: see SetPermissionsChangedHook.
	permsChanged func(ctx context.Context, spaceID int64)
	// webhooks: see SetWebhookHooks.
	webhooks WebhookHooks
	// announce is told about announcement rooms changing or going; nil without.
	announce AnnouncementHooks
	// runLater runs work that must not hold up the request that caused it; nil is
	// safego.Go. Tests set it to run in place.
	runLater func(func())
}

// SetMemberRemovedHook is called after every removal of a member (kick, ban, leave); the
// voice module uses it to end the person's voice connection in that space.
func (s *Service) SetMemberRemovedHook(h func(ctx context.Context, spaceID, userID int64)) {
	s.memberRemoved = h
}

// SetRoomRemovedHook is called as a room is about to be deleted, while it still loads and
// who may view it can still be read; the voice module uses it to end the room's call.
func (s *Service) SetRoomRemovedHook(h func(ctx context.Context, spaceID, roomID int64)) {
	s.roomRemoved = h
}

// SetRoomAccessLostHook is called with members who can no longer view a room after a
// permission change; the voice module uses it to end the call of any of them connected there,
// as Discord does. Some of them may never have been able to see it.
func (s *Service) SetRoomAccessLostHook(h func(ctx context.Context, spaceID, roomID int64, userIDs []int64)) {
	s.accessLost = h
}

// SetPermissionsChangedHook is called, off the request, after anything that can change what
// members may do in a space's rooms: a role's permissions, a member's roles, a room or section
// override, a room's sync. The voice module uses it to apply Connect, Speak and Video to people
// already in a call, who would otherwise keep what they joined with.
func (s *Service) SetPermissionsChangedHook(h func(ctx context.Context, spaceID int64)) {
	s.permsChanged = h
}

// permissionsChanged runs the permissions-changed hook, if any, off the request.
func (s *Service) permissionsChanged(ctx context.Context, spaceID int64) {
	if s.permsChanged == nil {
		return
	}
	bg := context.WithoutCancel(ctx)
	s.later(func() { s.permsChanged(bg, spaceID) })
}

// WebhookHooks is how the webhooks module follows the rooms its webhooks (and, later,
// bridges) live in. Both calls are best-effort and must not fail the room change.
type WebhookHooks interface {
	// RoomEncryptionChanged: a room's end-to-end encryption was turned on or off. Webhooks
	// stop (403 room_encrypted) while it is on; bridges will be disabled, then paused.
	RoomEncryptionChanged(ctx context.Context, spaceID, roomID int64, on bool)
	// RoomRemoved: the room is about to be deleted (its own delete, or its space's); its
	// webhooks go with it.
	RoomRemoved(ctx context.Context, spaceID, roomID int64)
	// RoomAccessNarrowed: a permission change took some members' View Room away; a room that
	// is no longer open to everyone pauses its bridges until someone acknowledges the audience.
	RoomAccessNarrowed(ctx context.Context, spaceID, roomID int64)
	// MemberRemoved: someone left or was removed; a bot's bridges go with it (consent was for
	// that driver), and a person's bridge consent choice for the space is forgotten.
	MemberRemoved(ctx context.Context, spaceID, userID int64)
}

// SetWebhookHooks wires the webhooks module in.
func (s *Service) SetWebhookHooks(h WebhookHooks) { s.webhooks = h }

// AnnouncementHooks is what an announcement room's changes tell the announcements module.
type AnnouncementHooks interface {
	// AnnouncementChanged: a room became an announcement room or stopped being one (which
	// ends every follow of it).
	AnnouncementChanged(ctx context.Context, spaceID, roomID int64, on bool)
	// RoomRemoved: the room is about to be deleted; its followers lose their follow.
	RoomRemoved(ctx context.Context, spaceID, roomID int64)
}

// SetAnnouncementHooks wires the announcements module in.
func (s *Service) SetAnnouncementHooks(h AnnouncementHooks) { s.announce = h }

// ErrAnnouncementEncrypted: an announcement room is plaintext - turning either on while the
// other is (409 announcement_encrypted).
var ErrAnnouncementEncrypted = errors.New("an announcement room cannot be end-to-end encrypted")

// lostAccess runs the access-lost hook, if any.
func (s *Service) lostAccess(ctx context.Context, spaceID, roomID int64, userIDs []int64) {
	if s.accessLost != nil && len(userIDs) > 0 {
		s.accessLost(ctx, spaceID, roomID, userIDs)
	}
	if s.webhooks != nil && len(userIDs) > 0 {
		s.webhooks.RoomAccessNarrowed(ctx, spaceID, roomID)
	}
}

// later runs fn off the request path: what a change tells every member can take a while in a
// big space, and the person who made it does not wait for that.
func (s *Service) later(fn func()) {
	if s.runLater != nil {
		s.runLater(fn)
		return
	}
	safego.Go("spaces", fn)
}

// roomGoing runs the room-removed hook, if any.
func (s *Service) roomGoing(ctx context.Context, spaceID, roomID int64) {
	s.eventsRoomGone(ctx, spaceID, roomID)
	if s.roomRemoved != nil {
		s.roomRemoved(ctx, spaceID, roomID)
	}
	if s.webhooks != nil {
		s.webhooks.RoomRemoved(ctx, spaceID, roomID)
	}
	if s.announce != nil {
		s.announce.RoomRemoved(ctx, spaceID, roomID)
	}
}

func NewService(repo Repository, roomRepo rooms.Repository, userRepo auth.UserRepository, redis *redis.Client, cfg *config.Config) *Service {
	s := &Service{repo: repo, roomRepo: roomRepo, userRepo: userRepo, redis: redis, cfg: cfg}
	s.events, _ = repo.(EventStore)
	s.commands, _ = repo.(CommandStore)
	s.trust, _ = repo.(BotTrustStore)
	s.timeouts, _ = repo.(TimeoutStore)
	s.automod, _ = repo.(AutomodStore)
	return s
}

func (s *Service) stargateRegion() string {
	if s.cfg == nil || s.cfg.Stargate.Region == "" {
		return "default"
	}
	return s.cfg.Stargate.Region
}

// nameAcronym returns up to 4 uppercase letters from the first letters of words in name.
func nameAcronym(name string) string {
	words := strings.Fields(strings.TrimSpace(name))
	if len(words) == 0 {
		return "SP"
	}
	var b strings.Builder
	for _, w := range words {
		if b.Len() >= 4 {
			break
		}
		for _, r := range w {
			if unicode.IsLetter(r) {
				b.WriteRune(unicode.ToUpper(r))
				break
			}
		}
	}
	if b.Len() == 0 {
		return "SP"
	}
	return b.String()
}

// CreateSpace creates a new space owned by actorID and publishes SPACE_CREATE to the owner.
func (s *Service) CreateSpace(ctx context.Context, actorID int64, in *CreateSpaceInput) (*Space, error) {
	// A template is fetched and checked before anything is written, so a bad code leaves no
	// half-made space behind.
	var plan *templatePlan
	if in.Template != nil {
		p, err := s.fetchTemplate(ctx, in.Template)
		if err != nil {
			return nil, err
		}
		plan = p
	}
	name := strings.TrimSpace(in.Name)
	if name == "" && plan != nil {
		name = plan.name
	}
	if name == "" {
		name = "Unnamed Space"
	}
	if utf8.RuneCountInString(name) > MaxSpaceNameRunes {
		return nil, ErrInvalidSpaceName
	}
	description := strings.TrimSpace(in.Description)
	if description == "" && plan != nil {
		description = plan.description
	}
	if utf8.RuneCountInString(description) > MaxSpaceDescriptionRunes {
		return nil, ErrInvalidDescription
	}
	spaceID := id.Next()
	now := time.Now().UTC()
	space := &Space{
		ID:          spaceID,
		Name:        name,
		NameAcronym: nameAcronym(name),
		Description: description,
		// Icons are set through POST /spaces/:id/icon, which stores the image on this
		// instance's CDN. A client-supplied URL would be loaded by every member.
		Icon:                  "",
		OwnerID:               actorID,
		VerificationLevel:     0,
		DefaultMessageNotif:   0,
		ExplicitContentFilter: 0,
		Features:              nil,
		MaxPresences:          0,
		MaxMembers:            0,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	everyonePerms := permissions.DefaultEveryone
	if plan != nil {
		space.VerificationLevel = plan.verificationLevel
		space.DefaultMessageNotif = plan.defaultNotif
		space.AFKTimeout = plan.afkTimeout
		space.SystemRoomFlags = plan.systemFlags
		everyonePerms = plan.everyonePerms
	}
	if err := s.repo.Create(ctx, space); err != nil {
		return nil, err
	}
	everyoneRID := id.Next()
	roleNow := time.Now().UTC()
	everyoneRole := &SpaceRole{
		SpaceID:     spaceID,
		ID:          everyoneRID,
		Name:        EveryoneRoleName,
		Permissions: everyonePerms,
		Position:    0,
		CreatedAt:   roleNow,
		UpdatedAt:   roleNow,
	}
	if err := s.repo.InsertSpaceRole(ctx, everyoneRole); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateEveryoneRoleID(ctx, spaceID, everyoneRID); err != nil {
		return nil, err
	}
	if err := s.repo.AddMember(ctx, spaceID, actorID, []int64{everyoneRID}, MemberProfile{}); err != nil {
		return nil, err
	}
	if err := s.repo.AddSpaceToUserSet(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	s.invalidateUserCache(ctx, actorID)
	space.EveryoneRoleID = everyoneRID
	if plan != nil {
		if err := s.applyTemplate(ctx, space, plan); err != nil {
			return nil, err
		}
	} else if err := s.createDefaultSpaceRooms(ctx, spaceID); err != nil {
		return nil, err
	}
	// With its roles and rooms, like a join's: the owner's other sessions get the whole space,
	// subscribed as it arrives.
	s.publishSpaceCreate(ctx, space, actorID)
	return space, nil
}

// ListMembers returns members of a space with basic user info. Caller must be a member.
func (s *Service) ListMembers(ctx context.Context, actorID, spaceID int64) ([]struct {
	Member SpaceMember
	User   *auth.User
}, error) {
	ok, err := s.repo.IsMember(ctx, spaceID, actorID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotMember
	}
	rows, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	userIDs := make([]int64, 0, len(rows))
	for _, m := range rows {
		userIDs = append(userIDs, m.UserID)
	}
	users, err := s.userRepo.GetByIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	out := make([]struct {
		Member SpaceMember
		User   *auth.User
	}, 0, len(rows))
	for i, m := range rows {
		var u *auth.User
		if i < len(users) {
			u = users[i]
		}
		if u == nil {
			continue
		}
		out = append(out, struct {
			Member SpaceMember
			User   *auth.User
		}{
			Member: m,
			User:   u,
		})
	}
	return out, nil
}

// createDefaultSpaceRooms creates "Text Rooms" section with General (text), and "Voice Rooms" section with General (voice).
func (s *Service) createDefaultSpaceRooms(ctx context.Context, spaceID int64) error {
	space, _ := s.repo.GetByID(ctx, spaceID)
	ownerID := int64(0)
	if space != nil {
		ownerID = space.OwnerID
	}
	textSectionID := id.Next()
	generalTextID := id.Next()
	voiceSectionID := id.Next()
	generalVoiceID := id.Next()

	textSection := &rooms.Room{
		ID:        textSectionID,
		Type:      rooms.TypeRoomSection,
		SpaceID:   &spaceID,
		Name:      "Text Rooms",
		Position:  0,
		CreatorID: ownerID,
	}
	if err := s.roomRepo.CreateSpaceRoom(ctx, textSection); err != nil {
		return err
	}
	e2eeOff := false // E2EE off by default for space channels (scale; future: space-scale E2EE protocol)
	generalText := &rooms.Room{
		ID:          generalTextID,
		Type:        rooms.TypeSpaceText,
		SpaceID:     &spaceID,
		ParentID:    &textSectionID,
		Name:        "General",
		Position:    1,
		CreatorID:   ownerID,
		E2EEEnabled: &e2eeOff,
	}
	if err := s.roomRepo.CreateSpaceRoom(ctx, generalText); err != nil {
		return err
	}
	voiceSection := &rooms.Room{
		ID:        voiceSectionID,
		Type:      rooms.TypeRoomSection,
		SpaceID:   &spaceID,
		Name:      "Voice Rooms",
		Position:  2,
		CreatorID: ownerID,
	}
	if err := s.roomRepo.CreateSpaceRoom(ctx, voiceSection); err != nil {
		return err
	}
	generalVoice := &rooms.Room{
		ID:          generalVoiceID,
		Type:        rooms.TypeSpaceVoice,
		SpaceID:     &spaceID,
		ParentID:    &voiceSectionID,
		Name:        "General",
		Position:    3,
		CreatorID:   ownerID,
		E2EEEnabled: &e2eeOff,
	}
	return s.roomRepo.CreateSpaceRoom(ctx, generalVoice)
}

// GetSpace returns a space by ID if it exists.
func (s *Service) GetSpace(ctx context.Context, id int64) (*Space, error) {
	return s.repo.GetByID(ctx, id)
}

// GetSpaceForUser returns a space by ID if it exists and the user is a member.
func (s *Service) GetSpaceForUser(ctx context.Context, userID, spaceID int64) (*Space, error) {
	ok, err := s.repo.IsMember(ctx, spaceID, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotMember
	}
	space, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if space == nil {
		return nil, ErrSpaceNotFound
	}
	s.attachFederation(ctx, space)
	return space, nil
}

// ListSpacesForUser returns all spaces the user is a member of (via spaces_by_user).
func (s *Service) ListSpacesForUser(ctx context.Context, userID int64) ([]SpaceMemberRow, error) {
	return s.repo.ListSpacesByUser(ctx, userID)
}

// ListSpaceMemberUserIDs returns every member's user ID in a space (for rooms_by_user fan-out on new messages).
func (s *Service) ListSpaceMemberUserIDs(ctx context.Context, spaceID int64) ([]int64, error) {
	ms, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	out := make([]int64, len(ms))
	for i := range ms {
		out[i] = ms[i].UserID
	}
	return out, nil
}

// ListSpaceMemberUserIDsByRoles returns every member holding at least one of the given
// role IDs, deduped - for expanding a role mention (<@&roleId>) into a mention-count
// notify set. Two roles are deliberately excluded even if present in roleIDs:
//   - the space's own @everyone role, since every member always holds it - expanding it
//     here would silently bypass the same PermMentionEveryone gate the literal
//     "@everyone"/"@here" text path already enforces;
//   - any role with Mentionable == false, so an admin's "don't let this role be pinged"
//     setting can't be worked around by hand-typing (or an old message containing) the
//     raw <@&roleId> syntax.
//
// A message that mentions an excluded role still renders it (Mentions/MentionRoles are
// stored as parsed either way) - it just isn't treated as a notify-worthy mention.
// With includeUnmentionable (the sender holds Mention @everyone, Discord's licence to ping any
// role) each role's own mentionable flag is ignored.
func (s *Service) ListSpaceMemberUserIDsByRoles(ctx context.Context, spaceID int64, roleIDs []int64, includeUnmentionable bool) ([]int64, error) {
	if len(roleIDs) == 0 {
		return nil, nil
	}
	snap, err := s.permissionSnapshot(ctx, spaceID, 0)
	if err != nil {
		return nil, err
	}
	want := make(map[int64]struct{}, len(roleIDs))
	for _, rid := range pingableRoles(snap, roleIDs, includeUnmentionable) {
		want[rid] = struct{}{}
	}
	if len(want) == 0 {
		return nil, nil
	}
	members, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]struct{}, len(members))
	out := make([]int64, 0, len(members))
	for _, m := range members {
		for _, rid := range m.RoleIDs {
			if _, ok := want[rid]; !ok {
				continue
			}
			if _, dup := seen[m.UserID]; !dup {
				seen[m.UserID] = struct{}{}
				out = append(out, m.UserID)
			}
			break
		}
	}
	return out, nil
}

// PingableRoles keeps the roles of roleIDs that a mention in this space reaches, in order and
// once each (see pingableRoles).
func (s *Service) PingableRoles(ctx context.Context, spaceID int64, roleIDs []int64, includeUnmentionable bool) ([]int64, error) {
	if len(roleIDs) == 0 {
		return nil, nil
	}
	snap, err := s.permissionSnapshot(ctx, spaceID, 0)
	if err != nil {
		return nil, err
	}
	return pingableRoles(snap, roleIDs, includeUnmentionable), nil
}

// pingableRoles drops what is not a role of the space, @everyone's own role, and - unless the
// sender may ping any role - the ones not marked mentionable, which must not start notifying
// their holders because someone hand-typed the raw <@&roleId> syntax.
func pingableRoles(snap *Snapshot, roleIDs []int64, includeUnmentionable bool) []int64 {
	var out []int64
	for _, rid := range roleIDs {
		if rid == 0 || rid == snap.EveryoneRoleID || slices.Contains(out, rid) {
			continue
		}
		for _, r := range snap.Roles {
			if r.ID == rid && (r.Mentionable || includeUnmentionable) {
				out = append(out, rid)
				break
			}
		}
	}
	return out
}

// ListSpaceRooms returns rooms in the space (text and voice). User must be a member.
func (s *Service) ListSpaceRooms(ctx context.Context, userID, spaceID int64) ([]*rooms.Room, error) {
	ok, err := s.repo.IsMember(ctx, spaceID, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotMember
	}
	return s.listRooms(ctx, spaceID)
}

// listRooms loads every room in a space in position order: the rooms_by_space index and
// then one batched read of the room rows, instead of one read per room.
func (s *Service) listRooms(ctx context.Context, spaceID int64) ([]*rooms.Room, error) {
	rows, err := s.roomRepo.ListBySpace(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Position < rows[j].Position })
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.RoomID)
	}
	list, err := s.roomRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]*rooms.Room, 0, len(list))
	for _, room := range list {
		if room != nil && room.SpaceID != nil && *room.SpaceID == spaceID {
			out = append(out, room)
		}
	}
	return out, nil
}

// ListSpaceRoomsWithOverrides is ListSpaceRooms plus every room's permission overrides,
// so a client can compute channel permissions locally (the way a Discord client does
// from the permission_overwrites on each channel) instead of fetching them per visit.
func (s *Service) ListSpaceRoomsWithOverrides(ctx context.Context, userID, spaceID int64) ([]*rooms.Room, *Snapshot, error) {
	ok, err := s.repo.IsMember(ctx, spaceID, userID)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, ErrNotMember
	}
	return s.SpaceRoomsWithOverrides(ctx, spaceID)
}

// SpaceRoomsWithOverrides is the unchecked form for callers that already know the user
// is a member (the gateway's READY builder walks spaces_by_user).
func (s *Service) SpaceRoomsWithOverrides(ctx context.Context, spaceID int64) ([]*rooms.Room, *Snapshot, error) {
	list, err := s.listRooms(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	snap, err := s.Snapshot(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	return list, snap, nil
}

// VisibleSpaceRooms is SpaceRoomsWithOverrides filtered to the rooms the user may view
// (PermViewRoom), resolving every room from the one snapshot and a single member lookup
// rather than a permission call per room. READY uses it so a client is never told about -
// and so a bot is never auto-subscribed to - a channel it cannot see; the snapshot is
// still returned whole so the overrides of the visible rooms can be attached. A non-member
// (or a lookup error) yields no rooms, never the full list.
func (s *Service) VisibleSpaceRooms(ctx context.Context, userID, spaceID int64) ([]*rooms.Room, *Snapshot, error) {
	list, snap, err := s.SpaceRoomsWithOverrides(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	var roleIDs []int64
	if snap.OwnerID != userID {
		ids, ok, err := s.repo.MemberRoleIDs(ctx, spaceID, userID)
		if err != nil {
			return nil, snap, err
		}
		if !ok {
			return nil, snap, nil
		}
		roleIDs = ids
	}
	base := snap.basePermissions(roleIDs)
	// Threads, the way Discord syncs them: an archived one is never in the live list (it is
	// fetched on demand), a private one only for its members and Manage Threads holders.
	joined := map[int64]struct{}{}
	for _, r := range list {
		if r.Type == rooms.TypeThread {
			if ids, err := s.roomRepo.ListUserThreadIDs(ctx, userID); err == nil {
				for _, tid := range ids {
					joined[tid] = struct{}{}
				}
			}
			break
		}
	}
	visible := make([]*rooms.Room, 0, len(list))
	for _, r := range list {
		if r.Type == rooms.TypeThread && r.ThreadIsArchived() {
			continue
		}
		// The list is read fresh and the snapshot may have been cached a moment before this room
		// existed. It says nothing of a room it has not seen, whose overrides, parent and thread
		// privacy are all unknown, so that room waits for the next rebuild rather than showing
		// to everyone.
		if _, known := snap.Meta[r.ID]; !known {
			continue
		}
		inThread := func(int64) bool {
			_, ok := joined[r.ID]
			return ok
		}
		if permissions.Has(snap.roomPermissions(r.ID, userID, base, roleIDs, inThread), permissions.PermViewRoom) {
			visible = append(visible, r)
		}
	}
	return visible, snap, nil
}

// GetSpaces batch-loads spaces (nil entries for ids that do not exist).
func (s *Service) GetSpaces(ctx context.Context, ids []int64) ([]*Space, error) {
	list, err := s.repo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	s.attachFederation(ctx, list...)
	return list, nil
}

// markPreJoinHistoryRead marks a newly-joined member's read cursor caught up to each
// room's current last message, so pre-join history isn't shown as unread (matches
// Discord: joining a server doesn't dump its whole history into your unread badge).
// Best-effort: a failure here just leaves one room's unread state wrong until the
// member's next visit or the room's next message - not worth failing the join over.
func (s *Service) markPreJoinHistoryRead(ctx context.Context, spaceID, userID int64) {
	list, err := s.listRooms(ctx, spaceID)
	if err != nil {
		return
	}
	for _, room := range list {
		if room.LastMessageID == nil {
			continue
		}
		if room.Type != rooms.TypeSpaceText && room.Type != rooms.TypeSpaceVoice {
			continue
		}
		rctx, readReceipt := rooms.BeginReadMutation(ctx, s.roomRepo, room)
		if err := s.roomRepo.UpdateReadState(rctx, userID, room.ID, *room.LastMessageID); err == nil {
			// Also snapshot the mention baseline (mirrors AckAll): without this, a member who
			// left while holding an unread mention and then rejoins (or was kicked and
			// re-invited) keeps that stale positive count forever - room_mention_counts is
			// never decremented (see SetMentionCountBaseline's own doc comment), so nothing
			// else would ever clear it for them.
			if !readReceipt.HandlesMentionBaseline() {
				if total, err := s.roomRepo.GetMentionCount(ctx, userID, room.ID); err == nil {
					_ = s.roomRepo.SetMentionCountBaseline(ctx, userID, room.ID, int64(total))
				}
			}
			// Join-time seeding precedes the member's space subscription, so clear the
			// gateway marker immediately rather than triggering a spurious reload.
			readReceipt.Complete(ctx, userID, room.ID, nil)
		}
	}
}

// GetUserRoomRow exposes the rooms_by_user row for a room, for callers (GetRooms) that
// need to merge per-user read-state into an otherwise room-only response.
func (s *Service) GetUserRoomRow(ctx context.Context, userID, roomID int64) (*rooms.RoomRow, error) {
	return s.roomRepo.GetRoomRow(ctx, userID, roomID)
}

// UserRoomRows returns every rooms_by_user row of a user keyed by room id - one partition
// read that replaces a GetUserRoomRow per room when building a room list.
func (s *Service) UserRoomRows(ctx context.Context, userID int64) (map[int64]*rooms.RoomRow, error) {
	rows, err := s.roomRepo.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*rooms.RoomRow, len(rows))
	for i := range rows {
		out[rows[i].RoomID] = &rows[i]
	}
	return out, nil
}

// GetMentionCounts returns every room's mention count for a user (one query).
func (s *Service) GetMentionCounts(ctx context.Context, userID int64) (map[int64]int, error) {
	return s.roomRepo.GetMentionCounts(ctx, userID)
}

// AckAll marks every text/voice room in a space read up to its current last message, for
// the caller - Discord's per-server "Mark As Read". Best-effort per room: one room
// failing to ack doesn't roll back the others.
func (s *Service) AckAll(ctx context.Context, actorID, spaceID int64) error {
	ok, err := s.repo.IsMember(ctx, spaceID, actorID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}
	list, err := s.listRooms(ctx, spaceID)
	if err != nil {
		return err
	}
	for _, room := range list {
		if room.LastMessageID == nil {
			continue
		}
		if room.Type != rooms.TypeSpaceText && room.Type != rooms.TypeSpaceVoice {
			continue
		}
		rctx, readReceipt := rooms.BeginReadMutation(ctx, s.roomRepo, room)
		if err := s.roomRepo.UpdateReadState(rctx, actorID, room.ID, *room.LastMessageID); err != nil {
			continue
		}
		if !readReceipt.HandlesMentionBaseline() {
			if total, err := s.roomRepo.GetMentionCount(ctx, actorID, room.ID); err == nil {
				_ = s.roomRepo.SetMentionCountBaseline(ctx, actorID, room.ID, int64(total))
			}
		}
		if s.redis != nil && s.cfg != nil {
			payload := map[string]interface{}{
				"room_id":              id.Format(room.ID),
				"message_id":           id.Format(*room.LastMessageID),
				"last_read_message_id": id.Format(*room.LastMessageID),
			}
			publishErr := stargate.PublishToUserIn(ctx, s.redis, actorID, stargate.InSpace(spaceID).About(room.ID), "MESSAGE_ACK", payload, s.stargateRegion())
			readReceipt.Complete(ctx, actorID, room.ID, publishErr)
		}
		// Clear the room's notification on the user's phones too (only when one was pushed).
		push.EnqueueRead(ctx, s.redis, actorID, room.ID, room.Type, spaceID, *room.LastMessageID)
	}
	return nil
}

// generateInviteCode returns a short Discord-style invite code (letters + digits).
func (s *Service) generateInviteCode(ctx context.Context) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	const length = 8
	for attempts := 0; attempts < 5; attempts++ {
		var b strings.Builder
		for i := 0; i < length; i++ {
			nBig, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
			if err != nil {
				return "", err
			}
			b.WriteByte(alphabet[nBig.Int64()])
		}
		code := b.String()
		// Best-effort uniqueness check; collisions are extremely unlikely.
		inv, err := s.repo.GetInviteByCode(ctx, code)
		if err != nil {
			return "", err
		}
		if inv == nil {
			// A vanity link is also a path under /invite; never mint an invite that would
			// collide with one (or with a claim whose release is still in flight).
			if _, taken, err := s.repo.GetVanitySpaceID(ctx, strings.ToLower(code)); err != nil {
				return "", err
			} else if taken {
				continue
			}
			return code, nil
		}
	}
	// Fallback to snowflake-based string if we somehow had repeated collisions.
	return id.Format(id.Next()), nil
}

// GetInvitePreview returns public space info for an invite code (no auth required). Does
// not join. A code of the form code@domain is answered by the instance hosting the space.
func (s *Service) GetInvitePreview(ctx context.Context, raw string) (*InvitePreview, error) {
	code, domain, err := s.remoteInviteDomain(raw)
	if err != nil {
		return nil, err
	}
	if domain != "" {
		return s.fed.PreviewRemoteInvite(ctx, domain, code)
	}
	inv, err := s.hostedInvite(ctx, code)
	var spaceID, inviterID int64
	if err == nil {
		spaceID, inviterID = inv.SpaceID, inv.InviterID
	} else if errors.Is(err, ErrInviteNotFound) {
		// A vanity link is a permanent alias for the same preview, with no inviter.
		vid, ok, verr := s.hostedVanity(ctx, code)
		if verr != nil {
			return nil, verr
		}
		if !ok {
			return nil, err
		}
		spaceID = vid
	} else {
		return nil, err
	}
	space, err := s.repo.GetByID(ctx, spaceID)
	if err != nil || space == nil {
		return nil, ErrSpaceNotFound
	}
	out := &InvitePreview{Space: space}
	if inviterID != 0 {
		if inviter, _ := s.userRepo.GetByID(ctx, inviterID); inviter != nil {
			out.InviterName = inviter.DisplayName
			if out.InviterName == "" {
				out.InviterName = inviter.Username
			}
		}
	}
	if counts, err := s.previewCounts(ctx, space.ID, false); err == nil {
		out.MemberCount = counts.Members
	}
	return out, nil
}

// JoinByInvite adds the user to the space referenced by the invite code (idempotent). A
// code of the form code@domain joins a space another instance hosts, through it.
func (s *Service) JoinByInvite(ctx context.Context, actorID int64, raw string) (*Space, error) {
	code, domain, err := s.remoteInviteDomain(raw)
	if err != nil {
		return nil, err
	}
	if domain != "" {
		return s.joinRemote(ctx, actorID, domain, code)
	}
	inv, err := s.hostedInvite(ctx, code)
	var spaceID int64
	if err == nil {
		spaceID = inv.SpaceID
	} else if errors.Is(err, ErrInviteNotFound) {
		// A vanity link joins the same way but has no use limit and no invite row to count.
		vid, ok, verr := s.hostedVanity(ctx, code)
		if verr != nil {
			return nil, verr
		}
		if !ok {
			return nil, err
		}
		spaceID = vid
	} else {
		return nil, err
	}
	ok, err := s.repo.IsMember(ctx, spaceID, actorID)
	if err != nil {
		return nil, err
	}
	if !ok {
		spRow, err := s.repo.GetByID(ctx, spaceID)
		if err != nil || spRow == nil {
			return nil, ErrSpaceNotFound
		}
		if err := s.admits(ctx, spRow, actorID); err != nil {
			return nil, err
		}
		eid, err := s.ensureEveryoneRoleID(ctx, spRow)
		if err != nil {
			return nil, err
		}
		// Claim before writing membership or publishing access. A vanity link
		// has no invite row. Never refund an ambiguous membership write: a
		// timed-out batch may still commit.
		if inv != nil {
			if err := s.consumeInvite(ctx, inv); err != nil {
				return nil, err
			}
		}
		if err := s.addMember(ctx, spRow, actorID, []int64{eid}); err != nil {
			return nil, err
		}
	}
	space, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if space == nil {
		return nil, ErrSpaceNotFound
	}
	s.attachFederation(ctx, space)
	return space, nil
}

// hostedInvite looks up a live invite to a space hosted here. Only a space's origin admits
// anyone, so a code stored for a mirror (a mirror's widget once minted them) leads nowhere:
// redeeming it would add a member the origin never heard of, past its bans.
func (s *Service) hostedInvite(ctx context.Context, code string) (*SpaceInvite, error) {
	inv, err := s.liveInvite(ctx, code)
	if err != nil {
		return nil, err
	}
	if s.mirrorOrigin(ctx, inv.SpaceID) != "" {
		return nil, ErrInviteNotFound
	}
	return inv, nil
}

// canModerateMember checks actorID may kick/ban targetUserID: actor has `need` (or
// Administrator, or is the owner), the target isn't the owner, and - Discord-style
// hierarchy - the target's highest role doesn't outrank the actor's own (the owner is
// exempt from the hierarchy check, same as everywhere else).
func (s *Service) canModerateMember(ctx context.Context, spaceID, actorID, targetUserID int64, need int64) error {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return err
	}
	if sp == nil {
		return ErrSpaceNotFound
	}
	if targetUserID == sp.OwnerID {
		return ErrCannotModerateOwner
	}
	if sp.OwnerID == actorID {
		return nil
	}
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if !permissions.Has(base, need) && !permissions.Has(base, permissions.PermAdministrator) {
		return ErrMissingPerm
	}
	everyoneID, byID, actorHighest, err := s.memberRoleContext(ctx, spaceID, actorID)
	if err != nil {
		return err
	}
	targetRoles, ok, err := s.repo.MemberRoleIDs(ctx, spaceID, targetUserID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}
	if highestRolePosition(targetRoles, everyoneID, byID) >= actorHighest {
		return ErrRoleHierarchy
	}
	return nil
}

// publishMemberRemoved notifies the space (member list updates for everyone else) and the
// removed user directly (so their other sessions drop the space locally), for kick, ban,
// and voluntary leave alike. how is "kicked", "banned", "left" or "" when it is not known; the
// removed user is told when it was a ban, with the space's name and a reference that outlives
// a mirror, so that they can appeal.
func (s *Service) publishMemberRemoved(ctx context.Context, spaceID, userID int64, how string) {
	if s.redis == nil {
		return
	}
	sc := stargate.InSpace(spaceID)
	s.publishToSpaceChannel(ctx, sc, "SPACE_MEMBER_REMOVE", map[string]interface{}{
		"space_id": id.Format(spaceID),
		"user_id":  id.Format(userID),
	})
	leave := map[string]interface{}{"space_id": id.Format(spaceID)}
	if how == "banned" {
		leave["reason"] = how
		leave["space_ref"] = s.SpaceRefOf(ctx, spaceID)
		if sp, err := s.repo.GetByID(ctx, spaceID); err == nil && sp != nil {
			leave["name"] = sp.Name
		}
	}
	stargate.PublishToUserIn(ctx, s.redis, userID, sc, "SPACE_LEAVE", leave, s.stargateRegion())
	// Same reasoning as rooms.Service.RemoveParticipant's SESSION_ROTATE: a Megolm
	// session isn't cryptographically revoked by removing someone from the room list, so
	// this tells remaining members' clients a membership change happened in this space -
	// each client already knows which of its own space channels have E2EE on and decides
	// there whether to rotate its outbound session, rather than the server enumerating
	// every E2EE channel in the space here.
	s.publishToSpaceChannel(ctx, sc, "SESSION_ROTATE", map[string]interface{}{
		"space_id": id.Format(spaceID),
	})
}

// KickMember removes a member from the space. They can rejoin with a new invite.
func (s *Service) KickMember(ctx context.Context, actorID, spaceID, targetUserID int64) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteModerate(ctx, origin, spaceID, actor, "kick", targetUserID, "")
	}
	if err := s.canModerateMember(ctx, spaceID, actorID, targetUserID, permissions.PermKickMembers); err != nil {
		return err
	}
	return s.kick(ctx, actorID, spaceID, targetUserID, nil)
}

// kick is KickMember once the actor has been found allowed to.
func (s *Service) kick(ctx context.Context, actorID, spaceID, targetUserID int64, changes map[string]change) error {
	if err := s.removeMemberRow(ctx, spaceID, targetUserID, nil); err != nil {
		return err
	}
	s.afterMemberRemoved(ctx, spaceID, targetUserID, "kicked")
	s.audit(ctx, spaceID, actorID, AuditMemberKick, id.Format(targetUserID), changes, "")
	s.announceLeave(ctx, spaceID, targetUserID, "kicked")
	s.fedMemberRemoved(ctx, spaceID, targetUserID, "kicked")
	return nil
}

// BanMember removes a member (if present) and blocks them from rejoining via invite until
// unbanned, or for d unless that is 0. Banning someone who is banned replaces the reason and
// how long it lasts.
func (s *Service) BanMember(ctx context.Context, actorID, spaceID, targetUserID int64, d time.Duration, reason string) error {
	if d != 0 && (d < MinBan || d > MaxBan) {
		return ErrInvalidBanDuration
	}
	reason = cleanReason(reason)
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		if d != 0 {
			return s.fed.RemoteTempBan(ctx, origin, spaceID, actor, targetUserID, d, reason)
		}
		return s.fed.RemoteModerate(ctx, origin, spaceID, actor, "ban", targetUserID, reason)
	}
	wasMember := true
	if err := s.canModerateMember(ctx, spaceID, actorID, targetUserID, permissions.PermBanMembers); err != nil {
		if !errors.Is(err, ErrNotMember) {
			return err
		}
		// Not (or no longer) a member: someone who left after a raid, or was kicked, can
		// still be banned so a live invite does not let them straight back in. There is no
		// hierarchy to respect for a person without roles; the actor's own Ban Members (or
		// Administrator, or ownership) still applies.
		sp, serr := s.repo.GetByID(ctx, spaceID)
		if serr != nil {
			return serr
		}
		if sp == nil {
			return ErrSpaceNotFound
		}
		if sp.OwnerID != actorID {
			base, berr := s.SpacePermissionBase(ctx, actorID, spaceID)
			if berr != nil {
				return berr
			}
			if !permissions.Has(base, permissions.PermBanMembers) && !permissions.Has(base, permissions.PermAdministrator) {
				return ErrMissingPerm
			}
		}
		wasMember = false
	}
	ban := &SpaceBan{
		SpaceID:   spaceID,
		UserID:    targetUserID,
		Reason:    reason,
		BannedBy:  actorID,
		CreatedAt: time.Now().UTC(),
	}
	changes := map[string]change{}
	if d != 0 {
		until := ban.CreatedAt.Add(d).Truncate(time.Millisecond)
		ban.ExpiresAt = &until
		changes["until"] = change{New: until}
	}
	if err := s.repo.CreateBan(ctx, ban); err != nil {
		return err
	}
	if wasMember {
		// removeMemberRow, not repo.RemoveMember: it also releases the member's space-profile
		// images, which nothing else would ever delete once the row is gone.
		if err := s.removeMemberRow(ctx, spaceID, targetUserID, nil); err != nil {
			return err
		}
		s.afterMemberRemoved(ctx, spaceID, targetUserID, "banned")
	}
	s.audit(ctx, spaceID, actorID, AuditMemberBanAdd, id.Format(targetUserID), changes, reason)
	if wasMember {
		s.announceLeave(ctx, spaceID, targetUserID, "banned")
	}
	s.fedMemberRemoved(ctx, spaceID, targetUserID, "banned")
	return nil
}

// UnbanMember lifts a ban, allowing the user to rejoin via invite again. Requires Ban Members
// (or Administrator, or owner) - same gate as banning, no hierarchy check needed since the
// target isn't necessarily a current member.
func (s *Service) UnbanMember(ctx context.Context, actorID, spaceID, targetUserID int64) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteModerate(ctx, origin, spaceID, actor, "unban", targetUserID, "")
	}
	if err := s.assertCanBan(ctx, actorID, spaceID); err != nil {
		return err
	}
	ban, err := s.repo.GetBan(ctx, spaceID, targetUserID)
	if err != nil {
		return err
	}
	if err := s.repo.DeleteBan(ctx, spaceID, targetUserID); err != nil {
		return err
	}
	changes := map[string]change{}
	if ban != nil && ban.AppealStatus == BanAppealOpen {
		changes["appeal"] = change{Old: BanAppealOpen, New: "accepted"}
	}
	s.audit(ctx, spaceID, actorID, AuditMemberBanRemove, id.Format(targetUserID), changes, "")
	return nil
}

// ListBans returns the space's ban list plus the profiles of the banned users and the
// moderators who banned them. Requires Ban Members (or Administrator, or owner).
func (s *Service) ListBans(ctx context.Context, actorID, spaceID int64) ([]SpaceBan, map[int64]*auth.User, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	} else if origin != "" {
		return s.fed.RemoteListBans(ctx, origin, spaceID, actor)
	}
	if err := s.assertCanBan(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	}
	bans, err := s.repo.ListBans(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, 0, len(bans)*2)
	seen := map[int64]struct{}{}
	for _, b := range bans {
		for _, uid := range []int64{b.UserID, b.BannedBy, b.AppealDecidedBy} {
			if uid == 0 {
				continue
			}
			if _, ok := seen[uid]; !ok {
				seen[uid] = struct{}{}
				ids = append(ids, uid)
			}
		}
	}
	users := make(map[int64]*auth.User, len(ids))
	if len(ids) > 0 {
		if list, err := s.userRepo.GetByIDs(ctx, ids); err == nil {
			for _, u := range list {
				if u != nil {
					users[u.ID] = u
				}
			}
		}
	}
	return bans, users, nil
}

// LeaveSpace removes actorID from the space. The owner must transfer ownership or delete
// the space instead - mirrors Discord, which refuses to let an owner just leave.
func (s *Service) LeaveSpace(ctx context.Context, actorID, spaceID int64) error {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return err
	}
	if sp == nil {
		return ErrSpaceNotFound
	}
	if origin := s.mirrorOrigin(ctx, spaceID); origin != "" {
		return s.leaveRemote(ctx, actorID, spaceID, origin)
	}
	if sp.OwnerID == actorID {
		return ErrOwnerCannotLeave
	}
	ok, err := s.repo.IsMember(ctx, spaceID, actorID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}
	if err := s.removeMemberRow(ctx, spaceID, actorID, nil); err != nil {
		return err
	}
	s.afterMemberRemoved(ctx, spaceID, actorID, "left")
	s.announceLeave(ctx, spaceID, actorID, "left")
	s.fedMemberRemoved(ctx, spaceID, actorID, "left")
	return nil
}

func spaceToEventPayload(s *Space) map[string]interface{} {
	m := map[string]interface{}{
		"id":                            id.Format(s.ID),
		"name":                          s.Name,
		"name_acronym":                  s.NameAcronym,
		"description":                   s.Description,
		"icon":                          s.Icon,
		"banner":                        s.Banner,
		"owner_id":                      id.Format(s.OwnerID),
		"verification_level":            s.VerificationLevel,
		"official":                      s.Official,
		"default_message_notifications": s.DefaultMessageNotif,
		"explicit_content_filter":       s.ExplicitContentFilter,
		"features":                      s.Features,
		"afk_timeout":                   s.AFKTimeout,
		"system_room_flags":             s.SystemRoomFlags,
		"birthday_message":              s.BirthdayMessage,
		"max_presences":                 s.MaxPresences,
		"max_members":                   s.MaxMembers,
		"vanity_url_code":               s.VanityURLCode,
		"preferred_locale":              s.PreferredLocale,
		"max_video_room_users":          s.MaxVideoRoomUsers,
		"widget_enabled":                s.WidgetEnabled,
		"automod_flags":                 s.AutomodFlags,
		"automod_mention_limit":         s.AutomodMentionLimit,
		"federation_policy":             s.FederationPolicy,
		"federation_instances":          s.AdmittedInstances(),
		"age_restricted":                s.AgeRestricted,
		"edit_history":                  s.EditHistory,
		"retention_days":                s.RetentionDays,
		"created_at":                    s.CreatedAt,
		"updated_at":                    s.UpdatedAt,
	}
	if s.AFKRoomID != nil {
		m["afk_room_id"] = id.Format(*s.AFKRoomID)
	} else {
		m["afk_room_id"] = nil
	}
	if s.SystemRoomID != nil {
		m["system_room_id"] = id.Format(*s.SystemRoomID)
	} else {
		m["system_room_id"] = nil
	}
	if s.BirthdayChannelID != nil {
		m["birthday_channel_id"] = id.Format(*s.BirthdayChannelID)
	} else {
		m["birthday_channel_id"] = nil
	}
	if s.RulesRoomID != nil {
		m["rules_room_id"] = id.Format(*s.RulesRoomID)
	} else {
		m["rules_room_id"] = nil
	}
	if s.PublicUpdatesRoomID != nil {
		m["public_updates_room_id"] = id.Format(*s.PublicUpdatesRoomID)
	} else {
		m["public_updates_room_id"] = nil
	}
	if s.WidgetRoomID != nil {
		m["widget_room_id"] = id.Format(*s.WidgetRoomID)
	} else {
		m["widget_room_id"] = nil
	}
	if s.Federation != nil {
		m["federation"] = s.Federation
	}
	return m
}

// invalidateUserCache drops the cached user row after a direct users.spaces mutation so
// presence and activity broadcasts immediately see the updated space membership.
func (s *Service) invalidateUserCache(ctx context.Context, userID int64) {
	if c, ok := s.userRepo.(interface {
		InvalidateUser(context.Context, int64, string)
	}); ok {
		c.InvalidateUser(ctx, userID, "")
	}
}

// InvalidateSnapshot drops the cached permission snapshot after a change made outside this
// package (a thread created or deleted changes the room list it is built from).
func (s *Service) InvalidateSnapshot(ctx context.Context, spaceID int64) {
	s.invalidateSnapshot(ctx, spaceID)
}

// Region is the gateway region events are published for.
func (s *Service) Region() string { return s.stargateRegion() }

// FedRoomChanged tells the instances mirroring a space that one of its rooms changed.
func (s *Service) FedRoomChanged(ctx context.Context, spaceID, roomID int64, deleted bool) {
	s.fedRoomChanged(ctx, spaceID, roomID, deleted)
}

// ViewersOf is who may view a room: (nil, true) when @everyone can and no override keeps
// anyone out, so an event may go space-wide; otherwise the ids of the members who can (the
// owner, Administrators and whoever the overrides let through), for per-member delivery. It
// fails closed: (nil, false) when the answer cannot be read.
func (s *Service) ViewersOf(ctx context.Context, spaceID, roomID int64) ([]int64, bool) {
	snap, err := s.Snapshot(ctx, spaceID)
	if err != nil {
		return nil, false
	}
	if _, known := snap.Meta[roomID]; !known {
		// A snapshot cached by a rebuild that raced the room's creation: its empty overrides
		// would list everyone. Read it fresh once, and fail closed if it is still unknown.
		s.invalidateSnapshot(ctx, spaceID)
		if snap, err = s.Snapshot(ctx, spaceID); err != nil {
			return nil, false
		}
		if _, known := snap.Meta[roomID]; !known {
			return nil, false
		}
	}
	if snap.openToEveryone(roomID) {
		return nil, true
	}
	members, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, false
	}
	canView, _ := snap.splitViewers(roomID, members, snap.memberBases(members), s.threadRoster(ctx, roomID))
	return canView, false
}

// RoomsSeenBy is which of the rooms anyone among users can view, by ViewersOf's rule but from
// one read of the space. A room the space does not have yet is an error: nothing can be said of
// who sees it.
func (s *Service) RoomsSeenBy(ctx context.Context, spaceID int64, roomIDs []int64, users map[int64]struct{}) (map[int64]bool, error) {
	snap, err := s.Snapshot(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	unknown := func(rid int64) bool { _, known := snap.Meta[rid]; return !known }
	if slices.ContainsFunc(roomIDs, unknown) {
		// The cached snapshot may have raced a room's creation, as in ViewersOf.
		s.invalidateSnapshot(ctx, spaceID)
		if snap, err = s.Snapshot(ctx, spaceID); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(roomIDs, unknown) {
			return nil, ErrInvalidRoom
		}
	}
	all, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	members := make([]SpaceMember, 0, len(users))
	for _, m := range all {
		if _, ok := users[m.UserID]; ok {
			members = append(members, m)
		}
	}
	bases := snap.memberBases(members)
	out := make(map[int64]bool, len(roomIDs))
	for _, rid := range roomIDs {
		canView, _ := snap.splitViewers(rid, members, bases, s.threadRoster(ctx, rid))
		out[rid] = len(canView) > 0
	}
	return out, nil
}

// ThreadState is the per-viewer part of a thread's wire form: Discord's message_count and
// member_count, and whether the viewer has joined.
type ThreadState struct {
	MessageCount int64
	MemberCount  int
	Joined       bool
}

// ThreadStates is the counts and the viewer's membership for a set of threads (userID 0 =
// no viewer, nothing joined).
func (s *Service) ThreadStates(ctx context.Context, userID int64, threadIDs []int64) (map[int64]ThreadState, error) {
	out := make(map[int64]ThreadState, len(threadIDs))
	if len(threadIDs) == 0 {
		return out, nil
	}
	counts, err := s.roomRepo.ThreadMessageCounts(ctx, threadIDs)
	if err != nil {
		return nil, err
	}
	joined := map[int64]struct{}{}
	if userID != 0 {
		if ids, err := s.roomRepo.ListUserThreadIDs(ctx, userID); err == nil {
			for _, tid := range ids {
				joined[tid] = struct{}{}
			}
		}
	}
	for _, tid := range threadIDs {
		n, _ := s.roomRepo.CountThreadMembers(ctx, tid)
		_, j := joined[tid]
		out[tid] = ThreadState{MessageCount: counts[tid], MemberCount: n, Joined: j}
	}
	return out, nil
}
