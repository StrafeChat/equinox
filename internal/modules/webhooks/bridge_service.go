package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Bridge management: creating one (the bot that will drive it, with Manage Webhooks and
// Masquerade in the room), what everyone who can view the room sees of it, what its managers
// change, and how a bridge follows its room (encryption, privacy, deletion) and its driver
// (leaving the space).

// BridgeSpaces is what bridges need of the spaces service beyond Spaces.
type BridgeSpaces interface {
	// EveryoneRoomPermissions is what a member with no role has in a room: a puppet's limits.
	EveryoneRoomPermissions(ctx context.Context, spaceID, roomID int64) (int64, error)
	// RoomAudience: may everyone view the room, and if not how many can.
	RoomAudience(ctx context.Context, spaceID, roomID int64) (open bool, audience int)
	// MemberNamed is the member a bridged person's name matches ("Not the Strafe account").
	MemberNamed(ctx context.Context, spaceID int64, name string) (userID int64, username string, ok bool)
	IsMember(ctx context.Context, spaceID, userID int64) (bool, error)
	SpacePermissionBase(ctx context.Context, userID, spaceID int64) (int64, error)
	ListSpacesForUser(ctx context.Context, userID int64) ([]spaces.SpaceMemberRow, error)
	EmojiRefByID(ctx context.Context, emojiID int64) (*spaces.SpaceEmojiRef, error)
}

// BridgeMessages is what bridges need of the messages service (messages/bridge.go).
type BridgeMessages interface {
	BridgeRoomOK(ctx context.Context, roomID int64) (*rooms.Room, error)
	UploadBridgeFile(ctx context.Context, bridgeID, roomID int64, in *messages.UploadAttachmentInput) (*messages.Attachment, error)
	CreateFromBridge(ctx context.Context, in *messages.BridgeSend) (*messages.Message, error)
	GetBridgeMessage(ctx context.Context, bridgeID, roomID, msgID int64) (*messages.Message, error)
	GetRoomMessage(ctx context.Context, roomID, msgID int64) (*messages.Message, error)
	EditBridgeMessage(ctx context.Context, in *messages.BridgeEdit) (*messages.Message, error)
	DeleteBridgeMessage(ctx context.Context, bridgeID, driverID, roomID, msgID int64) error
	ReactAsPuppet(ctx context.Context, roomID, msgID int64, p messages.PuppetRef, emoji string, remove bool) ([]messages.ReactionSummary, error)
	PostBridgeNotice(ctx context.Context, roomID int64, systemType string, payload map[string]string) (*messages.Message, error)
	BridgeBacklog(ctx context.Context, driverID, roomID, afterID int64, limit int) ([]messages.Message, error)
	// MessageState is a message row whether or not it was deleted (nil when there is none).
	MessageState(ctx context.Context, roomID, msgID int64) (m *messages.Message, deleted bool, err error)
	MessageJSON(ctx context.Context, m *messages.Message, reactions []messages.ReactionSummary) map[string]interface{}
}

// SetBridgeStore wires the bridges' own tables in (puppets, blocks, the id map, consent).
func (s *Service) SetBridgeStore(b BridgeStore) { s.store = b }

// ErrBridgesUnavailable: the bridge side of the module is not wired (no store, or no
// messages service), which only a misconfigured test hits.
var ErrBridgesUnavailable = errors.New("bridges are not available")

func (s *Service) bridgesReady() error {
	if s.store == nil || s.bsp == nil {
		return ErrBridgesUnavailable
	}
	return nil
}

// ---- caches -------------------------------------------------------------------------------

// Bridge rows a room has are read on every message in it (the feed), so they are cached in
// Redis per room, and the public summaries per space (READY). Any change to a bridge moves both
// to a new generation (genKey, bridge_consent.go), so a rebuild racing the change cannot bring
// the old state (an active bridge just paused, one just deleted) back for the cache's life.
const bridgeCacheTTL = 10 * time.Minute

func (s *Service) roomBridgesKey(ctx context.Context, roomID int64) string {
	return s.genKey(ctx, s.lim.prefix+"wh:br:"+id.Format(roomID))
}

func (s *Service) spaceSummariesKey(ctx context.Context, spaceID int64) string {
	return s.genKey(ctx, s.lim.prefix+"wh:brs:"+id.Format(spaceID))
}

// forgetBridgeCaches drops what is cached about a room's and its space's bridges.
func (s *Service) forgetBridgeCaches(ctx context.Context, spaceID, roomID int64) {
	s.bumpGen(ctx, s.lim.prefix+"wh:br:"+id.Format(roomID), 3*bridgeCacheTTL)
	s.bumpGen(ctx, s.lim.prefix+"wh:brs:"+id.Format(spaceID), 3*bridgeCacheTTL)
}

// freshRoomBridges is a room's bridges read from the table, for a change about to be written.
func (s *Service) freshRoomBridges(ctx context.Context, roomID int64) ([]Webhook, error) {
	list, err := s.repo.ListByRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, w := range list {
		if w.Type == TypeBridge {
			out = append(out, w)
		}
	}
	return out, nil
}

// roomBridges is the bridges of a room (any state), cached: for reads on the message path.
func (s *Service) roomBridges(ctx context.Context, roomID int64) ([]Webhook, error) {
	key := s.roomBridgesKey(ctx, roomID)
	if s.redis != nil {
		if raw, err := s.redis.Get(ctx, key).Result(); err == nil {
			var out []Webhook
			if json.Unmarshal([]byte(raw), &out) == nil {
				return out, nil
			}
		}
	}
	list, err := s.repo.ListByRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	out := make([]Webhook, 0, 1)
	for _, w := range list {
		if w.Type == TypeBridge {
			out = append(out, w)
		}
	}
	if s.redis != nil {
		if b, err := json.Marshal(out); err == nil {
			_ = s.redis.Set(ctx, key, string(b), bridgeCacheTTL).Err()
		}
	}
	return out, nil
}

// ---- events --------------------------------------------------------------------------------

// publishRoomBridge sends a BRIDGE_* management event to everyone who can view the room: the
// public summary (DELETE: its id and room).
func (s *Service) publishRoomBridge(ctx context.Context, b *Webhook, event string, summary map[string]interface{}) {
	if s.redis == nil {
		return
	}
	sid := b.SpaceID
	stargate.PublishToRoom(ctx, s.redis, stargate.InRoom(&sid, b.RoomID), event, summary, s.region)
}

// publishDriver sends an event to the bridge's driver: on the driving bot's own channel,
// which every one of its connections is subscribed to (token-driven bridges, later, get a
// channel of their own).
func (s *Service) publishDriver(ctx context.Context, b *Webhook, event string, data map[string]interface{}) {
	driver := b.DriverID()
	if s.redis == nil || driver == 0 {
		return
	}
	sid := b.SpaceID
	stargate.PublishToUserIn(ctx, s.redis, driver, stargate.InRoom(&sid, b.RoomID), event, data, s.region)
}

// announce tells the room and the driver about a bridge (BRIDGE_CREATE / BRIDGE_UPDATE).
func (s *Service) announce(ctx context.Context, b *Webhook, event string) {
	s.forgetBridgeCaches(ctx, b.SpaceID, b.RoomID)
	s.publishRoomBridge(ctx, b, event, s.BridgeSummary(ctx, b))
	s.publishDriver(ctx, b, event, s.BridgeJSON(ctx, b))
}

// ---- permissions -------------------------------------------------------------------------

// bridgeRoom loads a room a bridge can live in: a space's text room, plaintext, hosted here.
func (s *Service) bridgeRoom(ctx context.Context, roomID int64) (*rooms.Room, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil || room.SpaceID == nil || room.Type != rooms.TypeSpaceText {
		return nil, ErrBridgeRoomOnly
	}
	if s.bmsgs != nil {
		if _, err := s.bmsgs.BridgeRoomOK(ctx, roomID); err != nil {
			switch {
			case errors.Is(err, messages.ErrWebhookEncrypted):
				return nil, ErrRoomEncrypted
			case errors.Is(err, messages.ErrBridgeRoom), errors.Is(err, messages.ErrWebhookRoom):
				if room.E2EEOn() {
					return nil, ErrRoomEncrypted
				}
				return nil, ErrBridgeNotManagedHere
			}
			return nil, err
		}
	} else if room.E2EEOn() {
		return nil, ErrRoomEncrypted
	}
	return room, nil
}

// has reports whether userID holds every bit of want in the room, naming the first missing.
func (s *Service) has(ctx context.Context, userID int64, room *rooms.Room, want ...int64) (int64, error) {
	p, err := s.perms(ctx, userID, room)
	if err != nil {
		return 0, err
	}
	for _, bit := range want {
		if !permissions.Has(p, bit) {
			return p, &PermissionError{Permission: permName(bit)}
		}
	}
	return p, nil
}

// permName is a bit's name as missing_permissions reports it.
func permName(bit int64) string {
	switch bit {
	case permissions.PermViewRoom:
		return "VIEW_ROOM"
	case permissions.PermSendMessages:
		return "SEND_MESSAGES"
	case permissions.PermReadMessageHistory:
		return "READ_MESSAGE_HISTORY"
	case permissions.PermAddReactions:
		return "ADD_REACTIONS"
	case permissions.PermAttachFiles:
		return "ATTACH_FILES"
	case permissions.PermEmbedLinks:
		return "EMBED_LINKS"
	case permissions.PermManageWebhooks:
		return "MANAGE_WEBHOOKS"
	case permissions.PermMasquerade:
		return "MASQUERADE"
	case permissions.PermManageRoles:
		return "MANAGE_ROLES"
	case permissions.PermManageMessages:
		return "MANAGE_MESSAGES"
	case permissions.PermKickMembers:
		return "KICK_MEMBERS"
	case permissions.PermManageSpace:
		return "MANAGE_SPACE"
	}
	return "UNKNOWN"
}

// loadBridge loads a bridge and its room (unknown_bridge for anything else).
func (s *Service) loadBridge(ctx context.Context, bridgeID int64) (*Webhook, *rooms.Room, error) {
	b, err := s.repo.Get(ctx, bridgeID)
	if err != nil {
		return nil, nil, err
	}
	if b == nil || b.Type != TypeBridge {
		return nil, nil, ErrUnknownBridge
	}
	room, err := s.rooms.GetByID(ctx, b.RoomID)
	if err != nil {
		return nil, nil, err
	}
	if room == nil || room.SpaceID == nil {
		return nil, nil, ErrUnknownBridge
	}
	return b, room, nil
}

// isDriver: the actor is the bot driving the bridge.
func isDriver(actor *auth.User, b *Webhook) bool {
	return actor != nil && actor.Bot && b.DriverID() != 0 && b.DriverID() == actor.ID
}

// managedBridge loads a bridge its actor may manage: Manage Webhooks in its room, or its
// driver while that bot is still a member who can view the room (manager reports which).
// Someone who cannot view the room - a driver that left the space included - learns nothing.
func (s *Service) managedBridge(ctx context.Context, actor *auth.User, bridgeID int64) (b *Webhook, room *rooms.Room, manager bool, err error) {
	b, room, err = s.loadBridge(ctx, bridgeID)
	if err != nil {
		return nil, nil, false, err
	}
	if err := s.requireManage(ctx, actor.ID, room); err != nil {
		var pe *PermissionError
		if !errors.As(err, &pe) {
			return nil, nil, false, err
		}
		if pe.Permission != "VIEW_ROOM" && isDriver(actor, b) {
			return b, room, false, nil
		}
		if pe.Permission == "VIEW_ROOM" {
			return nil, nil, false, ErrUnknownBridge
		}
		return nil, nil, false, err
	}
	return b, room, true, nil
}

// checkPuppetName applies the masquerade rules (and the length a puppet's name may have) of
// the bridge's space; checkBridgeName a bridge's own name.
func (s *Service) checkNameMax(ctx context.Context, spaceID int64, name string, max int) (string, error) {
	rules := masquerade.Rules{MaxRunes: max, Reserved: append([]string{"strafe-system"}, s.cfg.ReservedNames...)}
	names, err := s.spaces.SpaceMasqueradeNames(ctx, spaceID)
	if err != nil {
		return "", err
	}
	if names != nil {
		rules.Staff, rules.Roles = names.Staff, names.Roles
	}
	return masquerade.Check(name, rules)
}

// ---- input checks --------------------------------------------------------------------------

func validHTTPSURL(u string, max int) bool {
	u = strings.TrimSpace(u)
	return strings.HasPrefix(u, "https://") && len(u) > len("https://") && len(u) <= max && !strings.ContainsAny(u, " \t\r\n<>\"")
}

// checkPlatform: one of the platforms, with a display name (1-32) for "other".
func checkPlatform(platform, name string) (string, string, error) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if !Platforms[platform] {
		return "", "", ErrInvalidPlatform
	}
	name = strings.TrimSpace(name)
	if platform != "other" {
		return platform, "", nil
	}
	cleaned, err := masquerade.Clean(name)
	if err != nil || cleaned == "" || utf8.RuneCountInString(cleaned) > MaxPlatformNameRunes {
		return "", "", ErrInvalidPlatform
	}
	return platform, cleaned, nil
}

// checkRemote: {name 1-100, url https optional}; nil is none.
func checkRemote(r *Remote) (string, error) {
	if r == nil {
		return "", nil
	}
	name, err := masquerade.Clean(r.Name)
	if err != nil || name == "" || utf8.RuneCountInString(name) > MaxRemoteNameRunes {
		return "", ErrInvalidRemote
	}
	url := strings.TrimSpace(r.URL)
	if url != "" && !validHTTPSURL(url, MaxProfileURL) {
		return "", ErrInvalidRemote
	}
	b, _ := json.Marshal(Remote{Name: name, URL: url})
	return string(b), nil
}

// SettingsPatch is a partial change of a bridge's switches.
type SettingsPatch struct {
	RelayBots         *bool `json:"relay_bots"`
	RelayOtherBridges *bool `json:"relay_other_bridges"`
	ReplyPings        *bool `json:"reply_pings"`
	AllowColour       *bool `json:"allow_colour"`
	ShowProfileLinks  *bool `json:"show_profile_links"`
}

// apply changes st, recording what changed; turning name colours on needs Manage Roles
// (D-11), checked by the caller through needsRoles.
func (p *SettingsPatch) apply(st *BridgeSettings, changes map[string]spaces.AuditChange) (needsRoles bool) {
	if p == nil {
		return false
	}
	set := func(key string, dst *bool, v *bool) {
		if v == nil || *dst == *v {
			return
		}
		changes["settings."+key] = spaces.AuditChange{Old: *dst, New: *v}
		*dst = *v
	}
	if p.AllowColour != nil && *p.AllowColour && !st.AllowColour {
		needsRoles = true
	}
	set("relay_bots", &st.RelayBots, p.RelayBots)
	set("relay_other_bridges", &st.RelayOtherBridges, p.RelayOtherBridges)
	set("reply_pings", &st.ReplyPings, p.ReplyPings)
	set("allow_colour", &st.AllowColour, p.AllowColour)
	set("show_profile_links", &st.ShowProfileLinks, p.ShowProfileLinks)
	return needsRoles
}

// ---- management -----------------------------------------------------------------------------

// CreateBridgeInput is POST /rooms/:id/bridges.
type CreateBridgeInput struct {
	Platform           string
	PlatformName       string
	Name               string
	Avatar             []byte
	Remote             *Remote
	Settings           *SettingsPatch
	AcknowledgePrivate bool
	Reason             string
}

// CreateBridge makes a bridge in a room. In this phase the caller is the bot that will drive
// it (D-9: token-driven bridges come later), holding Manage Webhooks and Masquerade there
// (D-3). A room not everyone may view needs the audience acknowledged; an encrypted one never
// takes a bridge.
func (s *Service) CreateBridge(ctx context.Context, actor *auth.User, roomID int64, in CreateBridgeInput) (*Webhook, error) {
	if err := s.bridgesReady(); err != nil {
		return nil, err
	}
	if actor == nil || !actor.Bot {
		return nil, ErrDriverUnsupported
	}
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil || room.SpaceID == nil {
		return nil, ErrBridgeRoomOnly
	}
	_, err = s.has(ctx, actor.ID, room, permissions.PermViewRoom, permissions.PermManageWebhooks, permissions.PermMasquerade)
	if err != nil {
		return nil, err
	}
	if room, err = s.bridgeRoom(ctx, roomID); err != nil {
		return nil, err
	}
	spaceID := *room.SpaceID
	platform, platformName, err := checkPlatform(in.Platform, in.PlatformName)
	if err != nil {
		return nil, err
	}
	name, err := s.checkNameMax(ctx, spaceID, in.Name, MaxBridgeNameRunes)
	if err != nil {
		return nil, err
	}
	remote, err := checkRemote(in.Remote)
	if err != nil {
		return nil, err
	}
	st := DefaultBridgeSettings()
	if in.Settings.apply(&st, map[string]spaces.AuditChange{}) {
		if err := s.requireManageRoles(ctx, actor.ID, spaceID); err != nil {
			return nil, err
		}
	}
	if open, audience := s.bsp.RoomAudience(ctx, spaceID, roomID); !open {
		if !in.AcknowledgePrivate {
			return nil, &PrivateRoomError{Audience: audience}
		}
		st.PrivateAck = true
	}
	// The limits: bridges per room and space, and every webhook per room and space.
	all, err := s.repo.ListByRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	nb := 0
	for _, w := range all {
		if w.Type == TypeBridge {
			nb++
		}
	}
	if nb >= s.cfg.BridgesPerRoom {
		return nil, &BridgeLimitError{Max: s.cfg.BridgesPerRoom, Scope: "room"}
	}
	if len(all) >= s.cfg.PerRoom {
		return nil, &LimitError{Max: s.cfg.PerRoom, Scope: "room"}
	}
	if ids, err := s.store.BridgeIDsBySpace(ctx, spaceID); err != nil {
		return nil, err
	} else if len(ids) >= s.cfg.BridgesPerSpace {
		return nil, &BridgeLimitError{Max: s.cfg.BridgesPerSpace, Scope: "space"}
	}
	if n, err := s.repo.CountBySpace(ctx, spaceID); err != nil {
		return nil, err
	} else if n >= s.cfg.PerSpace {
		return nil, &LimitError{Max: s.cfg.PerSpace, Scope: "space"}
	}
	now := s.now()
	app := actor.ID // a bot's user id is its application's id
	b := &Webhook{
		ID: id.Next(), Type: TypeBridge, SpaceID: spaceID, RoomID: roomID, Name: name,
		CreatorID: actor.ID, ApplicationID: &app, Platform: platform, PlatformName: platformName,
		Remote: remote, Driver: DriverBot, State: StateActive, CreatedAt: now, UpdatedAt: now,
	}
	b.SetBridgeSettings(st)
	if in.Avatar != nil {
		if b.Avatar, err = s.storeAvatar(ctx, b.ID, in.Avatar); err != nil {
			return nil, err
		}
	}
	if err := s.repo.Create(ctx, b); err != nil {
		if b.Avatar != "" && s.avatars != nil {
			s.avatars.Delete(ctx, b.Avatar)
		}
		return nil, err
	}
	changes := map[string]spaces.AuditChange{
		"platform": {New: platform},
		"room_id":  {New: id.Format(roomID)},
		"driver":   {New: DriverBot},
		"name":     {New: name},
	}
	if r := b.RemoteInfo(); r != nil {
		changes["remote"] = spaces.AuditChange{New: r.Name}
	}
	s.audit(ctx, b, actor.ID, spaces.AuditBridgeCreate, changes, in.Reason)
	s.notice(ctx, b, "bridge_created", actor.ID)
	s.announce(ctx, b, "BRIDGE_CREATE")
	return b, nil
}

// notice posts the bridge's system message in its room: who did it (left out when the driver
// did it itself), the platform, what it is bridged with and the driver.
func (s *Service) notice(ctx context.Context, b *Webhook, systemType string, actorID int64) {
	if s.bmsgs == nil {
		return
	}
	payload := map[string]string{
		"bridge_id":   id.Format(b.ID),
		"bridge_name": b.Name,
		"platform":    b.Platform,
	}
	if b.PlatformName != "" {
		payload["platform_name"] = b.PlatformName
	}
	// actor_id whenever someone acted, the driving bot included: clients say "Strife bridged
	// this room" rather than "... through Strife" when it equals driver_id.
	if actorID != 0 {
		payload["actor_id"] = id.Format(actorID)
	}
	if r := b.RemoteInfo(); r != nil {
		payload["remote_name"] = r.Name
	}
	if d := b.DriverID(); d != 0 {
		payload["driver_id"] = id.Format(d)
		if u, _ := s.users.GetByID(ctx, d); u != nil && !u.IsDeleted() {
			payload["driver_name"] = displayName(u)
		}
	}
	if _, err := s.bmsgs.PostBridgeNotice(ctx, b.RoomID, systemType, payload); err != nil {
		logger.Err("webhooks", err, map[string]any{"bridge_id": b.ID, "step": systemType})
	}
}

func displayName(u *auth.User) string {
	if strings.TrimSpace(u.DisplayName) != "" {
		return u.DisplayName
	}
	return u.Username
}

// ListRoomBridges is what a room is bridged with: anyone who can view the room may see it
// (transparency), as public summaries.
func (s *Service) ListRoomBridges(ctx context.Context, actor *auth.User, roomID int64) ([]Webhook, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil || room.SpaceID == nil {
		return nil, messages.ErrRoomNotFound
	}
	if _, err := s.has(ctx, actor.ID, room, permissions.PermViewRoom); err != nil {
		return nil, messages.ErrRoomNotFound
	}
	return s.roomBridges(ctx, roomID)
}

// GetBridge is the full bridge: its room's managers, or its driver.
func (s *Service) GetBridge(ctx context.Context, actor *auth.User, bridgeID int64) (*Webhook, error) {
	b, _, _, err := s.managedBridge(ctx, actor, bridgeID)
	return b, err
}

// PatchBridgeInput is PATCH /bridges/:id.
type PatchBridgeInput struct {
	Name               *string
	Avatar             []byte
	ClearAvatar        bool
	Remote             *Remote
	ClearRemote        bool
	Settings           *SettingsPatch
	State              *string
	AcknowledgePrivate bool
	Reason             string
}

// PatchBridge changes a bridge. Its managers change anything (turning name colours on needs
// Manage Roles); its driver its name, avatar, remote and state. A bridge never moves room:
// the consent it rests on was for this one.
func (s *Service) PatchBridge(ctx context.Context, actor *auth.User, bridgeID int64, in PatchBridgeInput) (*Webhook, error) {
	if err := s.bridgesReady(); err != nil {
		return nil, err
	}
	b, room, manager, err := s.managedBridge(ctx, actor, bridgeID)
	if err != nil {
		return nil, err
	}
	if !manager && in.Settings != nil {
		return nil, &PermissionError{Permission: "MANAGE_WEBHOOKS"}
	}
	changes := map[string]spaces.AuditChange{}
	if in.Name != nil {
		name, err := s.checkNameMax(ctx, b.SpaceID, *in.Name, MaxBridgeNameRunes)
		if err != nil {
			return nil, err
		}
		if name != b.Name {
			changes["name"] = spaces.AuditChange{Old: b.Name, New: name}
			b.Name = name
		}
	}
	if in.Remote != nil || in.ClearRemote {
		remote, err := checkRemote(in.Remote)
		if err != nil {
			return nil, err
		}
		if remote != b.Remote {
			old := ""
			if r := b.RemoteInfo(); r != nil {
				old = r.Name
			}
			b.Remote = remote
			nw := ""
			if r := b.RemoteInfo(); r != nil {
				nw = r.Name
			}
			changes["remote"] = spaces.AuditChange{Old: old, New: nw}
		}
	}
	st := b.BridgeSettings()
	if in.Settings.apply(&st, changes) {
		if err := s.requireManageRoles(ctx, actor.ID, b.SpaceID); err != nil {
			return nil, err
		}
	}
	if in.State != nil {
		switch *in.State {
		case StatePaused:
			reason := ReasonPausedByManager
			if isDriver(actor, b) {
				reason = ReasonPausedByDriver
			}
			// A manager's pause also holds a bridge that would resume by itself (its driver
			// getting its permissions back) or that its driver paused.
			if b.State == StateActive || (manager && b.State == StatePaused && b.StateReason != ReasonPausedByManager) {
				changes["state"] = spaces.AuditChange{Old: b.State, New: StatePaused}
				b.State, b.StateReason = StatePaused, reason
			}
		case StateActive:
			if b.State != StateActive {
				// A driver without Manage Webhooks lifts only its own pause; a manager's, or a
				// room turned private or encrypted, are for the room's managers.
				if !manager && b.StateReason != ReasonPausedByDriver && b.StateReason != ReasonDriverLost {
					return nil, &PermissionError{Permission: "MANAGE_WEBHOOKS"}
				}
				if err := s.resumable(ctx, b, room, in.AcknowledgePrivate, &st); err != nil {
					return nil, err
				}
				changes["state"] = spaces.AuditChange{Old: b.State, New: StateActive}
				b.State, b.StateReason = StateActive, ""
			}
		default:
			return nil, ErrInvalidState
		}
	}
	var oldAvatar string
	switch {
	case in.Avatar != nil:
		url, err := s.storeAvatar(ctx, b.ID, in.Avatar)
		if err != nil {
			return nil, err
		}
		if url != b.Avatar {
			oldAvatar, b.Avatar = b.Avatar, url
			changes["avatar"] = spaces.AuditChange{New: "changed"}
		}
	case in.ClearAvatar && b.Avatar != "":
		oldAvatar, b.Avatar = b.Avatar, ""
		changes["avatar"] = spaces.AuditChange{New: "removed"}
	}
	before := b.Settings
	b.SetBridgeSettings(st)
	if len(changes) == 0 {
		return b, nil
	}
	b.UpdatedAt = s.now()
	// Only what changed is written: a driver's rename must not undo a manager's pause that
	// landed after this request read the bridge.
	var cols []string
	for key, col := range map[string]string{"name": ColName, "remote": ColRemote, "state": ColState, "avatar": ColAvatar} {
		if _, ok := changes[key]; ok {
			cols = append(cols, col)
		}
	}
	if b.Settings != before {
		cols = append(cols, ColSettings)
	}
	if err := s.repo.Update(ctx, b, cols...); err != nil {
		return nil, err
	}
	if oldAvatar != "" && s.avatars != nil {
		s.avatars.Delete(ctx, oldAvatar)
	}
	s.audit(ctx, b, actor.ID, spaces.AuditBridgeUpdate, changes, in.Reason)
	s.announce(ctx, b, "BRIDGE_UPDATE")
	return b, nil
}

// requireManageRoles is Manage Roles, a space permission: checked against the space's base
// (owner and Administrator included), never a room's effective permissions, which resolve
// those two to every room bit only.
func (s *Service) requireManageRoles(ctx context.Context, userID, spaceID int64) error {
	base, err := s.bsp.SpacePermissionBase(ctx, userID, spaceID)
	if errors.Is(err, spaces.ErrNotMember) || errors.Is(err, spaces.ErrSpaceNotFound) {
		return &PermissionError{Permission: "MANAGE_ROLES"}
	}
	if err != nil {
		return err
	}
	if !permissions.Has(base, permissions.PermManageRoles) && !permissions.Has(base, permissions.PermAdministrator) {
		return &PermissionError{Permission: "MANAGE_ROLES"}
	}
	return nil
}

// resumable says whether a bridge may go back to active: never while its room is
// encrypted; in a room not everyone can view only with the audience acknowledged; and its
// driver must still hold what driving takes.
func (s *Service) resumable(ctx context.Context, b *Webhook, room *rooms.Room, ack bool, st *BridgeSettings) error {
	if room.E2EEOn() {
		return ErrRoomEncrypted
	}
	if open, audience := s.bsp.RoomAudience(ctx, b.SpaceID, b.RoomID); !open {
		if !ack && !(st.PrivateAck && b.StateReason != ReasonBecamePrivate) {
			return &PrivateRoomError{Audience: audience}
		}
		st.PrivateAck = true
	}
	if d := b.DriverID(); d != 0 {
		if _, err := s.has(ctx, d, room, permissions.PermViewRoom, permissions.PermSendMessages, permissions.PermMasquerade); err != nil {
			return err
		}
	}
	return nil
}

// DeleteBridge unbridges a room (its managers, or its driver).
func (s *Service) DeleteBridge(ctx context.Context, actor *auth.User, bridgeID int64, reason string) error {
	if err := s.bridgesReady(); err != nil {
		return err
	}
	b, _, _, err := s.managedBridge(ctx, actor, bridgeID)
	if err != nil {
		return err
	}
	return s.removeBridge(ctx, b, actor.ID, reason, nil, true)
}

// removeBridge deletes a bridge with everything it kept (puppets, blocks, the id map),
// tells the room (the notice, when the room still exists) and the driver, and logs it.
func (s *Service) removeBridge(ctx context.Context, b *Webhook, actorID int64, reason string, extra map[string]spaces.AuditChange, notice bool) error {
	if err := s.repo.Delete(ctx, b); err != nil {
		return err
	}
	if b.Avatar != "" && s.avatars != nil {
		s.avatars.Delete(ctx, b.Avatar)
	}
	if s.store != nil {
		for step, fn := range map[string]func() error{
			"map":     func() error { return s.store.DeleteBridgeMap(ctx, b.ID) },
			"puppets": func() error { return s.store.DeletePuppets(ctx, b.ID) },
			"blocks":  func() error { return s.store.DeleteBlocks(ctx, b.ID) },
		} {
			if err := fn(); err != nil {
				logger.Err("webhooks", err, map[string]any{"bridge_id": b.ID, "step": "delete " + step})
			}
		}
	}
	changes := map[string]spaces.AuditChange{"name": {Old: b.Name}, "platform": {Old: b.Platform}, "room_id": {Old: id.Format(b.RoomID)}}
	for k, v := range extra {
		changes[k] = v
	}
	s.audit(ctx, b, actorID, spaces.AuditBridgeDelete, changes, reason)
	if notice {
		s.notice(ctx, b, "bridge_deleted", actorID)
	}
	s.forgetBridgeCaches(ctx, b.SpaceID, b.RoomID)
	gone := map[string]interface{}{"id": id.Format(b.ID), "bridge_id": id.Format(b.ID), "room_id": id.Format(b.RoomID), "space_id": id.Format(b.SpaceID)}
	s.publishRoomBridge(ctx, b, "BRIDGE_DELETE", gone)
	s.publishDriver(ctx, b, "BRIDGE_DELETE", gone)
	return nil
}

// setState moves a bridge to a state the server decided (a lost driver permission, a room
// turned private or encrypted) and tells everyone. No audit entry: nobody did it.
func (s *Service) setState(ctx context.Context, b *Webhook, state, reason string) {
	if b.State == state && b.StateReason == reason {
		return
	}
	b.State, b.StateReason = state, reason
	b.UpdatedAt = s.now()
	if err := s.repo.Update(ctx, b, ColState); err != nil {
		logger.Err("webhooks", err, map[string]any{"bridge_id": b.ID, "step": "state " + state})
		return
	}
	s.announce(ctx, b, "BRIDGE_UPDATE")
}

// ---- following rooms and members (spaces.WebhookHooks) --------------------------------------

// bridgeRoomEncryption: an encrypted room's bridges are disabled; when encryption goes off
// they stay paused until someone resumes them (consent was given for a plaintext room).
func (s *Service) bridgeRoomEncryption(ctx context.Context, roomID int64, on bool) {
	list, err := s.freshRoomBridges(ctx, roomID)
	if err != nil {
		logger.Err("webhooks", err, map[string]any{"room_id": roomID, "step": "bridge encryption"})
		return
	}
	for i := range list {
		b := &list[i]
		switch {
		case on:
			s.setState(ctx, b, StateDisabled, ReasonEncrypted)
		case b.State == StateDisabled && b.StateReason == ReasonEncrypted:
			s.setState(ctx, b, StatePaused, ReasonEncrypted)
		}
	}
}

// RoomAccessNarrowed (spaces.WebhookHooks): someone lost View in a room. A room that is no
// longer open to everyone pauses bridges whose audience nobody acknowledged; a driver that
// lost what driving takes pauses its bridge until it has it again.
func (s *Service) RoomAccessNarrowed(ctx context.Context, spaceID, roomID int64) {
	if s.bsp == nil {
		return
	}
	list, err := s.freshRoomBridges(ctx, roomID)
	if err != nil || len(list) == 0 {
		return
	}
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return
	}
	open, _ := s.bsp.RoomAudience(ctx, spaceID, roomID)
	for i := range list {
		b := &list[i]
		if b.State != StateActive {
			continue
		}
		if !open && !b.BridgeSettings().PrivateAck {
			s.setState(ctx, b, StatePaused, ReasonBecamePrivate)
			continue
		}
		if d := b.DriverID(); d != 0 {
			if _, err := s.has(ctx, d, room, permissions.PermViewRoom, permissions.PermSendMessages, permissions.PermMasquerade); err != nil {
				s.setState(ctx, b, StatePaused, ReasonDriverLost)
			}
		}
	}
}

// MemberRemoved (spaces.WebhookHooks): someone left the space, was kicked or banned from it,
// or went with their account (or their application). A bot takes everything its application
// made in the space with it: the webhooks it created (it holds their tokens, and the access
// that made them was its own) and the bridges it drove (consent was for that driver). What
// people made stays - a webhook belongs to its room, which its managers can reset or delete
// (Discord's rule), and a token bridge is driven by its token - and a person's bridge choice
// for the space is forgotten.
func (s *Service) MemberRemoved(ctx context.Context, spaceID, userID int64) {
	s.removeApplicationWebhooks(ctx, spaceID, userID)
	if s.store == nil {
		return
	}
	if err := s.store.SetSpaceConsent(ctx, spaceID, userID, ""); err != nil {
		logger.Err("webhooks", err, map[string]any{"space_id": spaceID, "step": "forget consent"})
	}
	s.forgetSpaceConsent(ctx, spaceID)
}

// removeApplicationWebhooks deletes the webhooks and bridges appID's bot made in a space, each
// with an audit entry (actor 0, how it went in changes.via) and the event its kind fires. A
// person's id has none: an application's id is its bot's user id.
func (s *Service) removeApplicationWebhooks(ctx context.Context, spaceID, appID int64) {
	ids, err := s.repo.ListByApplication(ctx, appID)
	if err != nil {
		logger.Err("webhooks", err, map[string]any{"space_id": spaceID, "step": "member removed"})
		return
	}
	for _, wid := range ids {
		wh, err := s.repo.Get(ctx, wid)
		if err != nil {
			logger.Err("webhooks", err, map[string]any{"webhook_id": wid, "step": "member removed"})
			continue
		}
		if wh == nil || wh.SpaceID != spaceID || !wh.OwnedBy(appID) {
			continue
		}
		switch wh.Type {
		case TypeIncoming:
			err = s.remove(ctx, wh, 0, "", map[string]spaces.AuditChange{"via": {New: "creator_left"}})
		case TypeBridge:
			err = s.removeBridge(ctx, wh, 0, "", map[string]spaces.AuditChange{"via": {New: "driver_left"}}, true)
		}
		if err != nil {
			logger.Err("webhooks", err, map[string]any{"webhook_id": wh.ID, "step": "creator left"})
		}
	}
}

// cleanupRemovedBridge is a bridge whose room is going: its kept data and a word to its
// driver (the room's own deletion is what the audit log records).
func (s *Service) cleanupRemovedBridge(ctx context.Context, b *Webhook) {
	if s.store != nil {
		_ = s.store.DeleteBridgeMap(ctx, b.ID)
		_ = s.store.DeletePuppets(ctx, b.ID)
		_ = s.store.DeleteBlocks(ctx, b.ID)
	}
	s.forgetBridgeCaches(ctx, b.SpaceID, b.RoomID)
	s.publishDriver(ctx, b, "BRIDGE_DELETE", map[string]interface{}{"id": id.Format(b.ID), "bridge_id": id.Format(b.ID), "room_id": id.Format(b.RoomID), "space_id": id.Format(b.SpaceID)})
}

// ---- what clients and the gateway read ---------------------------------------------------------

// RoomBridges (spaces.BridgeDirectory) is the public summaries of a space's bridges by room,
// for READY's and SPACE_CREATE's room objects. Cached per space.
func (s *Service) RoomBridges(ctx context.Context, spaceID int64) map[int64][]map[string]interface{} {
	if s.store == nil {
		return nil
	}
	key := s.spaceSummariesKey(ctx, spaceID)
	if s.redis != nil {
		if raw, err := s.redis.Get(ctx, key).Result(); err == nil {
			var cached map[string][]map[string]interface{}
			if json.Unmarshal([]byte(raw), &cached) == nil {
				out := make(map[int64][]map[string]interface{}, len(cached))
				for k, v := range cached {
					if rid, err := id.Parse(k); err == nil {
						out[rid] = v
					}
				}
				return out
			}
		}
	}
	ids, err := s.store.BridgeIDsBySpace(ctx, spaceID)
	if err != nil {
		return nil
	}
	out := map[int64][]map[string]interface{}{}
	for _, bid := range ids {
		b, err := s.repo.Get(ctx, bid)
		if err != nil || b == nil || b.Type != TypeBridge {
			continue
		}
		out[b.RoomID] = append(out[b.RoomID], s.BridgeSummary(ctx, b))
	}
	if s.redis != nil {
		enc := make(map[string][]map[string]interface{}, len(out))
		for k, v := range out {
			enc[id.Format(k)] = v
		}
		if raw, err := json.Marshal(enc); err == nil {
			_ = s.redis.Set(ctx, key, string(raw), bridgeCacheTTL).Err()
		}
	}
	return out
}

// DriverBridges is the full objects of every bridge a bot drives (its READY `bridges`).
func (s *Service) DriverBridges(ctx context.Context, botID int64) []map[string]interface{} {
	if s.store == nil {
		return nil
	}
	ids, err := s.store.ListByApplication(ctx, botID)
	if err != nil {
		return nil
	}
	var out []map[string]interface{}
	for _, bid := range ids {
		b, err := s.repo.Get(ctx, bid)
		if err != nil || b == nil || b.Type != TypeBridge || b.DriverID() != botID {
			continue
		}
		out = append(out, s.BridgeJSON(ctx, b))
	}
	return out
}

// later runs fn off the request (best-effort work that may take a while: opt-out fan-out);
// tests run it in place (runLater).
func (s *Service) later(fn func(ctx context.Context)) {
	if s.runLater != nil {
		s.runLater(fn)
		return
	}
	safego.Go("webhooks", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		fn(ctx)
	})
}

// What the module plugs into, checked at compile time: the services it wraps implement its
// interfaces, and it implements theirs.
var (
	_ BridgeSpaces             = (*spaces.Service)(nil)
	_ BridgeMessages           = (*messages.Service)(nil)
	_ Messages                 = (*messages.Service)(nil)
	_ spaces.WebhookHooks      = (*Service)(nil)
	_ messages.BridgeFeed      = (*Service)(nil)
	_ messages.PuppetDirectory = (*Service)(nil)
)
