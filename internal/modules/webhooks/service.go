package webhooks

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Spaces is what the webhooks module needs of the spaces service.
type Spaces interface {
	EffectiveChannelPermissions(ctx context.Context, userID, spaceID, roomID int64) (int64, error)
	RecordAudit(ctx context.Context, spaceID, actorID int64, action, targetID string, changes map[string]spaces.AuditChange, reason string)
	SpaceMasqueradeNames(ctx context.Context, spaceID int64) (*spaces.MasqueradeNames, error)
}

// Messages is what it needs of the messages service (messages/webhook.go).
type Messages interface {
	WebhookRoomOK(ctx context.Context, roomID int64) (*rooms.Room, error)
	UploadWebhookFile(ctx context.Context, webhookID, roomID int64, in *messages.UploadAttachmentInput) (*messages.Attachment, error)
	CreateFromWebhook(ctx context.Context, in *messages.WebhookSend) (*messages.Message, error)
	GetWebhookMessage(ctx context.Context, webhookID, roomID, msgID int64) (*messages.Message, error)
	EditWebhookMessage(ctx context.Context, in *messages.WebhookEdit) (*messages.Message, error)
	DeleteWebhookMessage(ctx context.Context, webhookID, roomID, msgID int64) error
}

// Rooms loads rooms; Users loads accounts (a webhook's creator).
type Rooms interface {
	GetByID(ctx context.Context, id int64) (*rooms.Room, error)
}

type Users interface {
	GetByID(ctx context.Context, id int64) (*auth.User, error)
}

// Service is room webhooks.
type Service struct {
	repo    Repository
	rooms   Rooms
	spaces  Spaces
	msgs    Messages
	users   Users
	redis   *redis.Client
	cfg     config.WebhooksConfig
	region  string
	apiBase string
	avatars AvatarStore
	lim     limiter
	// publish sends WEBHOOKS_UPDATE; nil uses the gateway (tests record it).
	publish func(ctx context.Context, spaceID, roomID int64)
	now     func() time.Time

	// Bridges (bridge_*.go): what they need of the spaces and messages services beyond the
	// webhooks' (nil when the service given does not have it, as in the room hooks' copy
	// without a messages service), and their own store.
	bsp   BridgeSpaces
	bmsgs BridgeMessages
	store BridgeStore
	// runLater runs background work (BRIDGE_OPTOUT fan-out); nil is a goroutine.
	runLater func(func(ctx context.Context))
	// followers is told when a follower webhook goes (follower.go); nil without.
	followers FollowerHooks
}

// NewService wires the module. cfg may be nil (tests): the defaults apply.
func NewService(repo Repository, roomRepo Rooms, sp Spaces, msgs Messages, users Users, rdb *redis.Client, cfg *config.Config) *Service {
	s := &Service{repo: repo, rooms: roomRepo, spaces: sp, msgs: msgs, users: users, redis: rdb, now: func() time.Time { return time.Now().UTC() }}
	s.cfg = config.WebhooksConfig{PerRoom: 15, PerSpace: 200, Rate: config.Rate{Max: 5, Per: 2 * time.Second}, RoomRate: config.Rate{Max: 30, Per: 10 * time.Second}}
	prefix := ""
	if cfg != nil {
		if cfg.Webhooks.PerRoom > 0 {
			s.cfg = cfg.Webhooks
		}
		s.region = cfg.Stargate.Region
		s.apiBase = strings.TrimRight(strings.TrimSpace(cfg.Federation.PublicURL), "/")
		s.avatars = nebulaStore{baseURL: cfg.Nebula.BaseURL, publicURL: cfg.Nebula.PublicURL, secret: cfg.Nebula.UploadSecret, maxBytes: cfg.Nebula.AvatarMaxBytes}
		prefix = cfg.Database.Redis.CachePrefix
	}
	if s.region == "" {
		s.region = "default"
	}
	s.cfg = s.cfg.WithBridgeDefaults()
	s.lim = limiter{rdb: rdb, prefix: prefix}
	if b, ok := sp.(BridgeSpaces); ok {
		s.bsp = b
	}
	if m, ok := msgs.(BridgeMessages); ok {
		s.bmsgs = m
	}
	return s
}

// SetAvatarStore replaces the avatar store (tests).
func (s *Service) SetAvatarStore(a AvatarStore) { s.avatars = a }

// Budgets that are not configurable.
var (
	badTokenRate = config.Rate{Max: 30, Per: time.Minute}
	editRate     = config.Rate{Max: 30, Per: time.Minute}
)

// ---- permissions ----------------------------------------------------------------------

// webhookRoom loads a room a webhook can live in: a space's text room or a voice room's text.
func (s *Service) webhookRoom(ctx context.Context, roomID int64) (*rooms.Room, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrInvalidRoom
	}
	if room.SpaceID == nil || (room.Type != rooms.TypeSpaceText && room.Type != rooms.TypeSpaceVoice) {
		return nil, ErrInvalidRoom
	}
	return room, nil
}

// postable says whether a webhook may be put in (or moved to) a room: plaintext, hosted here.
func (s *Service) postable(ctx context.Context, roomID int64) error {
	if _, err := s.msgs.WebhookRoomOK(ctx, roomID); err != nil {
		switch {
		case errors.Is(err, messages.ErrWebhookEncrypted):
			return ErrRoomEncrypted
		case errors.Is(err, messages.ErrWebhookRoom):
			return ErrNotManaged
		}
		return err
	}
	return nil
}

func (s *Service) perms(ctx context.Context, userID int64, room *rooms.Room) (int64, error) {
	p, err := s.spaces.EffectiveChannelPermissions(ctx, userID, *room.SpaceID, room.ID)
	if errors.Is(err, spaces.ErrNotMember) || errors.Is(err, spaces.ErrSpaceNotFound) {
		return 0, nil
	}
	return p, err
}

// requireManage is Manage Webhooks in the room (owner and Administrator hold it).
func (s *Service) requireManage(ctx context.Context, userID int64, room *rooms.Room) error {
	p, err := s.perms(ctx, userID, room)
	if err != nil {
		return err
	}
	if !permissions.Has(p, permissions.PermViewRoom) {
		return &PermissionError{Permission: "VIEW_ROOM"}
	}
	if !permissions.Has(p, permissions.PermManageWebhooks) {
		return &PermissionError{Permission: "MANAGE_WEBHOOKS"}
	}
	return nil
}

// requireMassMentions is Mention Everyone in the room: what turning on a webhook's
// mass_mentions takes (D-6).
func (s *Service) requireMassMentions(ctx context.Context, userID int64, room *rooms.Room) error {
	p, err := s.perms(ctx, userID, room)
	if err != nil {
		return err
	}
	if !permissions.Has(p, permissions.PermMentionEveryone) {
		return &PermissionError{Permission: "MENTION_EVERYONE"}
	}
	return nil
}

// managed loads a webhook the actor may manage: Manage Webhooks in its room, checked live for
// everyone. The bot of the application that created it is no exception: one that left the
// space, was removed from it or lost Manage Webhooks there manages nothing any more (Discord
// lets the owning app manage its webhooks without the permission; we do not, so a bot's
// access ends with its membership). Someone who cannot even view the room learns nothing.
func (s *Service) managed(ctx context.Context, actor *auth.User, webhookID int64) (*Webhook, *rooms.Room, error) {
	wh, err := s.repo.Get(ctx, webhookID)
	if err != nil {
		return nil, nil, err
	}
	if wh == nil || (wh.Type != TypeIncoming && wh.Type != TypeFollower) {
		return nil, nil, ErrUnknownWebhook
	}
	room, err := s.rooms.GetByID(ctx, wh.RoomID)
	if err != nil {
		return nil, nil, err
	}
	if room == nil || room.SpaceID == nil {
		return nil, nil, ErrUnknownWebhook
	}
	if err := s.requireManageHidden(ctx, actor.ID, room); err != nil {
		return nil, nil, err
	}
	return wh, room, nil
}

// requireManageHidden is requireManage where a caller that cannot view the room (a stranger,
// or a bot no longer in the space) is told the webhook does not exist.
func (s *Service) requireManageHidden(ctx context.Context, userID int64, room *rooms.Room) error {
	if err := s.requireManage(ctx, userID, room); err != nil {
		var pe *PermissionError
		if errors.As(err, &pe) && pe.Permission == "VIEW_ROOM" {
			return ErrUnknownWebhook
		}
		return err
	}
	return nil
}

// checkName applies the masquerade name rules of the webhook's space.
func (s *Service) checkName(ctx context.Context, spaceID int64, name string) (string, error) {
	rules := masquerade.Rules{MaxRunes: MaxNameRunes, Reserved: append([]string{"strafe-system"}, s.cfg.ReservedNames...)}
	if names, err := s.spaces.SpaceMasqueradeNames(ctx, spaceID); err == nil && names != nil {
		rules.Staff, rules.Roles = names.Staff, names.Roles
	} else if err != nil {
		return "", err
	}
	return masquerade.Check(name, rules)
}

// ---- events and audit -----------------------------------------------------------------

func (s *Service) webhooksUpdate(ctx context.Context, spaceID, roomID int64) {
	if s.publish != nil {
		s.publish(ctx, spaceID, roomID)
		return
	}
	if s.redis == nil {
		return
	}
	sid := spaceID
	stargate.PublishToRoom(ctx, s.redis, stargate.InRoom(&sid, roomID), "WEBHOOKS_UPDATE", map[string]interface{}{
		"space_id": id.Format(spaceID),
		"room_id":  id.Format(roomID),
	}, s.region)
}

// audit records a webhook or bridge action. The entry always names its target in
// changes.name (an update that kept the name gets {new: name}), so the log can still say which
// webhook or bridge it was after that is gone.
func (s *Service) audit(ctx context.Context, wh *Webhook, actorID int64, action string, changes map[string]spaces.AuditChange, reason string) {
	if _, ok := changes["name"]; !ok {
		if changes == nil {
			changes = map[string]spaces.AuditChange{}
		}
		changes["name"] = spaces.AuditChange{New: wh.Name}
	}
	s.spaces.RecordAudit(ctx, wh.SpaceID, actorID, action, id.Format(wh.ID), changes, reason)
}

// ---- management -------------------------------------------------------------------------

// CreateInput is POST /rooms/:id/webhooks.
type CreateInput struct {
	Name         string
	Avatar       []byte // a decoded image, nil for none
	MassMentions bool
	Reason       string
}

// Created is a new webhook with its token, the one time it is shown.
type Created struct {
	Webhook *Webhook
	Token   string
}

// Create makes an incoming webhook in a room.
func (s *Service) Create(ctx context.Context, actor *auth.User, roomID int64, in CreateInput) (*Created, error) {
	room, err := s.webhookRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if err := s.requireManage(ctx, actor.ID, room); err != nil {
		return nil, err
	}
	if err := s.postable(ctx, roomID); err != nil {
		return nil, err
	}
	if in.MassMentions {
		if err := s.requireMassMentions(ctx, actor.ID, room); err != nil {
			return nil, err
		}
	}
	name, err := s.checkName(ctx, *room.SpaceID, in.Name)
	if err != nil {
		return nil, err
	}
	if n, err := s.repo.CountByRoom(ctx, roomID); err != nil {
		return nil, err
	} else if n >= s.cfg.PerRoom {
		return nil, &LimitError{Max: s.cfg.PerRoom, Scope: "room"}
	}
	if n, err := s.repo.CountBySpace(ctx, *room.SpaceID); err != nil {
		return nil, err
	} else if n >= s.cfg.PerSpace {
		return nil, &LimitError{Max: s.cfg.PerSpace, Scope: "space"}
	}
	now := s.now()
	wh := &Webhook{
		ID: id.Next(), Type: TypeIncoming, SpaceID: *room.SpaceID, RoomID: roomID, Name: name,
		CreatorID: actor.ID, MassMentions: in.MassMentions, CreatedAt: now, UpdatedAt: now,
	}
	if actor.Bot {
		app := actor.ID // a bot's user id is its application's id
		wh.ApplicationID = &app
	}
	if in.Avatar != nil {
		if wh.Avatar, err = s.storeAvatar(ctx, wh.ID, in.Avatar); err != nil {
			return nil, err
		}
	}
	token, hash, err := NewToken(TokenPrefix)
	if err != nil {
		return nil, err
	}
	wh.TokenHash = hash
	if err := s.repo.Create(ctx, wh); err != nil {
		if wh.Avatar != "" {
			s.avatars.Delete(ctx, wh.Avatar)
		}
		return nil, err
	}
	s.audit(ctx, wh, actor.ID, spaces.AuditWebhookCreate, map[string]spaces.AuditChange{
		"name":          {New: wh.Name},
		"room_id":       {New: id.Format(roomID)},
		"mass_mentions": {New: wh.MassMentions},
	}, in.Reason)
	s.webhooksUpdate(ctx, wh.SpaceID, roomID)
	return &Created{Webhook: wh, Token: token}, nil
}

// ListRoom is a room's webhooks (Manage Webhooks there).
func (s *Service) ListRoom(ctx context.Context, actor *auth.User, roomID int64) ([]Webhook, error) {
	room, err := s.webhookRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if err := s.requireManage(ctx, actor.ID, room); err != nil {
		return nil, err
	}
	list, err := s.repo.ListByRoom(ctx, roomID)
	return incoming(list), err
}

// incoming keeps the webhooks of a list that the webhook routes manage: incoming ones and
// followers (type 2). Bridges (type 4) share the table and the per-room limit but have routes
// of their own.
func incoming(list []Webhook) []Webhook {
	out := list[:0]
	for _, w := range list {
		if w.Type == TypeIncoming || w.Type == TypeFollower {
			out = append(out, w)
		}
	}
	return out
}

// ListSpace is a space's webhooks in the rooms where the actor holds Manage Webhooks; refused
// when that is none of them and the space has some.
func (s *Service) ListSpace(ctx context.Context, actor *auth.User, spaceID int64) ([]Webhook, error) {
	all, err := s.repo.ListBySpace(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	out := make([]Webhook, 0, len(all))
	allowed := map[int64]bool{}
	for _, wh := range incoming(all) {
		ok, seen := allowed[wh.RoomID]
		if !seen {
			room, err := s.rooms.GetByID(ctx, wh.RoomID)
			if err != nil {
				return nil, err
			}
			ok = room != nil && room.SpaceID != nil && *room.SpaceID == spaceID && s.requireManage(ctx, actor.ID, room) == nil
			allowed[wh.RoomID] = ok
		}
		if ok {
			out = append(out, wh)
		}
	}
	return out, nil
}

// Get is one webhook (Manage Webhooks in its room).
func (s *Service) Get(ctx context.Context, actor *auth.User, webhookID int64) (*Webhook, error) {
	wh, _, err := s.managed(ctx, actor, webhookID)
	return wh, err
}

// PatchInput is PATCH /webhooks/:id (and, with only Name/Avatar, the token form).
type PatchInput struct {
	Name         *string
	Avatar       []byte // a new image
	ClearAvatar  bool   // avatar: null
	RoomID       *int64
	MassMentions *bool
	Reason       string
}

// Patch edits a webhook as a person (or its bot).
func (s *Service) Patch(ctx context.Context, actor *auth.User, webhookID int64, in PatchInput) (*Webhook, error) {
	wh, room, err := s.managed(ctx, actor, webhookID)
	if err != nil {
		return nil, err
	}
	return s.patch(ctx, wh, room, actor, in)
}

func (s *Service) patch(ctx context.Context, wh *Webhook, room *rooms.Room, actor *auth.User, in PatchInput) (*Webhook, error) {
	before := *wh
	changes := map[string]spaces.AuditChange{}
	if wh.IsFollower() {
		// A follow is of one room into one room, and it never pings anyone.
		if in.RoomID != nil && *in.RoomID != wh.RoomID {
			return nil, &UnsupportedFieldError{Field: "room_id"}
		}
		if in.MassMentions != nil && *in.MassMentions {
			return nil, &UnsupportedFieldError{Field: "mass_mentions"}
		}
	}
	var target *rooms.Room
	if in.RoomID != nil && *in.RoomID != wh.RoomID {
		if actor == nil {
			return nil, &UnsupportedFieldError{Field: "room_id"}
		}
		t, err := s.webhookRoom(ctx, *in.RoomID)
		if err != nil {
			return nil, err
		}
		if *t.SpaceID != wh.SpaceID {
			return nil, ErrInvalidRoom
		}
		// Moving is management in both rooms: the bot that owns it too must manage the target.
		if err := s.requireManage(ctx, actor.ID, t); err != nil {
			return nil, err
		}
		if err := s.postable(ctx, t.ID); err != nil {
			return nil, err
		}
		if n, err := s.repo.CountByRoom(ctx, t.ID); err != nil {
			return nil, err
		} else if n >= s.cfg.PerRoom {
			return nil, &LimitError{Max: s.cfg.PerRoom, Scope: "room"}
		}
		target = t
	}
	if in.Name != nil {
		name, err := s.checkName(ctx, wh.SpaceID, *in.Name)
		if err != nil {
			return nil, err
		}
		if name != wh.Name {
			changes["name"] = spaces.AuditChange{Old: wh.Name, New: name}
			wh.Name = name
		}
	}
	mass := wh.MassMentions
	if in.MassMentions != nil {
		if actor == nil {
			return nil, &UnsupportedFieldError{Field: "mass_mentions"}
		}
		mass = *in.MassMentions
	}
	// Turning mass mentions on, or keeping them on in a new room, needs Mention Everyone
	// where the webhook will be.
	if mass && (in.MassMentions != nil && !before.MassMentions || target != nil) {
		where := room
		if target != nil {
			where = target
		}
		if err := s.requireMassMentions(ctx, actor.ID, where); err != nil {
			return nil, err
		}
	}
	if mass != wh.MassMentions {
		changes["mass_mentions"] = spaces.AuditChange{Old: wh.MassMentions, New: mass}
		wh.MassMentions = mass
	}
	var oldAvatar string
	switch {
	case in.Avatar != nil:
		url, err := s.storeAvatar(ctx, wh.ID, in.Avatar)
		if err != nil {
			return nil, err
		}
		if url != wh.Avatar {
			oldAvatar = wh.Avatar
			wh.Avatar = url
			changes["avatar"] = spaces.AuditChange{New: "changed"}
		}
	case in.ClearAvatar && wh.Avatar != "":
		oldAvatar = wh.Avatar
		wh.Avatar = ""
		changes["avatar"] = spaces.AuditChange{New: "removed"}
	}
	wh.UpdatedAt = s.now()
	var cols []string
	if _, ok := changes["name"]; ok {
		cols = append(cols, ColName)
	}
	if _, ok := changes["mass_mentions"]; ok {
		cols = append(cols, ColMassMentions)
	}
	if _, ok := changes["avatar"]; ok {
		cols = append(cols, ColAvatar)
	}
	if len(cols) > 0 {
		if err := s.repo.Update(ctx, wh, cols...); err != nil {
			return nil, err
		}
	}
	if target != nil {
		from := wh.RoomID
		wh.RoomID = target.ID
		if err := s.repo.Move(ctx, wh, from); err != nil {
			return nil, err
		}
		changes["room_id"] = spaces.AuditChange{Old: id.Format(from), New: id.Format(target.ID)}
	}
	if oldAvatar != "" && s.avatars != nil {
		s.avatars.Delete(ctx, oldAvatar)
	}
	if len(changes) > 0 {
		actorID := int64(0)
		if actor != nil {
			actorID = actor.ID
		} else {
			changes["via"] = spaces.AuditChange{New: "token"}
		}
		s.audit(ctx, wh, actorID, spaces.AuditWebhookUpdate, changes, in.Reason)
		s.webhooksUpdate(ctx, wh.SpaceID, before.RoomID)
		if target != nil {
			s.webhooksUpdate(ctx, wh.SpaceID, target.ID)
		}
	}
	return wh, nil
}

// Delete removes a webhook. Its messages stay (Discord's rule).
func (s *Service) Delete(ctx context.Context, actor *auth.User, webhookID int64, reason string) error {
	wh, _, err := s.managed(ctx, actor, webhookID)
	if err != nil {
		return err
	}
	return s.remove(ctx, wh, actor.ID, reason, nil)
}

// remove deletes a webhook, logs it (extra adds to the entry's changes: how it went, when
// that was not a person's own delete) and tells the room's managers.
func (s *Service) remove(ctx context.Context, wh *Webhook, actorID int64, reason string, extra map[string]spaces.AuditChange) error {
	if err := s.repo.Delete(ctx, wh); err != nil {
		return err
	}
	if wh.Avatar != "" && s.avatars != nil {
		s.avatars.Delete(ctx, wh.Avatar)
	}
	changes := map[string]spaces.AuditChange{"name": {Old: wh.Name}, "room_id": {Old: id.Format(wh.RoomID)}}
	for k, v := range extra {
		changes[k] = v
	}
	s.audit(ctx, wh, actorID, spaces.AuditWebhookDelete, changes, reason)
	s.webhooksUpdate(ctx, wh.SpaceID, wh.RoomID)
	s.unfollowed(ctx, wh)
	return nil
}

// ResetToken replaces a webhook's token; the old one stops at once.
func (s *Service) ResetToken(ctx context.Context, actor *auth.User, webhookID int64, reason string) (*Created, error) {
	wh, _, err := s.managed(ctx, actor, webhookID)
	if err != nil {
		return nil, err
	}
	if wh.IsFollower() {
		// A follower posts only what its announcement room publishes; it has no token.
		return nil, &UnsupportedFieldError{Field: "token"}
	}
	token, hash, err := NewToken(TokenPrefix)
	if err != nil {
		return nil, err
	}
	wh.TokenHash = hash
	wh.UpdatedAt = s.now()
	if err := s.repo.Update(ctx, wh, ColTokenHash); err != nil {
		return nil, err
	}
	s.audit(ctx, wh, actor.ID, spaces.AuditWebhookTokenReset, nil, reason)
	s.webhooksUpdate(ctx, wh.SpaceID, wh.RoomID)
	return &Created{Webhook: wh, Token: token}, nil
}

// ---- the token ----------------------------------------------------------------------------

// Credential is how an execute (or a token route) identifies itself: the webhook's token, or
// the bot of the application that created it while that bot can still manage it. ClientKey is the caller's address, for the
// failed-token budget.
type Credential struct {
	Token     string
	Bot       *auth.User
	ClientKey string
}

// authenticate loads the webhook a credential opens. Failed token checks are limited per
// client address, so a scanner cannot walk the table.
func (s *Service) authenticate(ctx context.Context, webhookID int64, cred Credential) (*Webhook, error) {
	if cred.Bot != nil && cred.Token == "" {
		wh, err := s.repo.Get(ctx, webhookID)
		if err != nil {
			return nil, err
		}
		if wh == nil || wh.Type != TypeIncoming {
			return nil, ErrUnknownWebhook
		}
		if !wh.OwnedBy(cred.Bot.ID) {
			return nil, ErrInvalidToken
		}
		// The bot token stands in for the webhook's only while the bot could reset that token
		// itself: still a member of the space, with Manage Webhooks in the room.
		room, err := s.rooms.GetByID(ctx, wh.RoomID)
		if err != nil {
			return nil, err
		}
		if room == nil || room.SpaceID == nil {
			return nil, ErrUnknownWebhook
		}
		if err := s.requireManageHidden(ctx, cred.Bot.ID, room); err != nil {
			return nil, err
		}
		return wh, nil
	}
	badKey := "wh:bad:" + cred.ClientKey
	if spent, retry := s.lim.spent(ctx, badKey, badTokenRate); spent {
		return nil, &RateLimitError{RetryAfter: retry, Scope: "token", Limit: badTokenRate.Max}
	}
	fail := func(err error) (*Webhook, error) {
		s.lim.hit(ctx, badKey, badTokenRate)
		return nil, err
	}
	if cred.Token == "" {
		return fail(ErrInvalidToken)
	}
	wh, err := s.repo.Get(ctx, webhookID)
	if err != nil {
		return nil, err
	}
	if wh == nil {
		return fail(ErrUnknownWebhook)
	}
	if wh.Type != TypeIncoming || !TokenMatches(cred.Token, wh.TokenHash) {
		return fail(ErrInvalidToken)
	}
	return wh, nil
}

// GetWithToken is GET /webhooks/:id/:token.
func (s *Service) GetWithToken(ctx context.Context, webhookID int64, cred Credential) (*Webhook, error) {
	return s.authenticate(ctx, webhookID, cred)
}

// PatchWithToken is PATCH /webhooks/:id/:token: name and avatar only.
func (s *Service) PatchWithToken(ctx context.Context, webhookID int64, cred Credential, in PatchInput) (*Webhook, error) {
	wh, err := s.authenticate(ctx, webhookID, cred)
	if err != nil {
		return nil, err
	}
	room, err := s.rooms.GetByID(ctx, wh.RoomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrUnknownWebhook
	}
	return s.patch(ctx, wh, room, nil, PatchInput{Name: in.Name, Avatar: in.Avatar, ClearAvatar: in.ClearAvatar, Reason: in.Reason})
}

// DeleteWithToken is DELETE /webhooks/:id/:token: whoever finds a leaked URL may kill it.
func (s *Service) DeleteWithToken(ctx context.Context, webhookID int64, cred Credential, reason string) error {
	wh, err := s.authenticate(ctx, webhookID, cred)
	if err != nil {
		return err
	}
	actor := int64(0)
	if cred.Bot != nil {
		actor = cred.Bot.ID
	}
	var extra map[string]spaces.AuditChange
	if cred.Bot == nil {
		extra = map[string]spaces.AuditChange{"via": {New: "token"}}
	}
	return s.remove(ctx, wh, actor, reason, extra)
}

// ---- execute ----------------------------------------------------------------------------

// File is one uploaded file of an execute or a message edit.
type File struct {
	Filename    string
	ContentType string
	Size        int64
	Open        func() (io.ReadCloser, error)
	Width       int
	Height      int
}

// ExecuteInput is one execute's body.
type ExecuteInput struct {
	Content         string
	Username        string
	AvatarURL       string
	Embeds          []messages.Embed
	AllowedMentions *messages.AllowedMentions
	Flags           int64
	ThreadID        *int64
	Files           []File
}

// rate counts one execute against the webhook's budget and its room's.
func (s *Service) rate(ctx context.Context, wh *Webhook) error {
	if ok, _, retry := s.lim.hit(ctx, "wh:x:"+id.Format(wh.ID), s.cfg.Rate); !ok {
		return &RateLimitError{RetryAfter: retry, Scope: "webhook", Limit: s.cfg.Rate.Max}
	}
	if ok, _, retry := s.lim.hit(ctx, "wh:room:"+id.Format(wh.RoomID), s.cfg.RoomRate); !ok {
		return &RateLimitError{RetryAfter: retry, Scope: "room", Limit: s.cfg.RoomRate.Max}
	}
	return nil
}

// target is the room a webhook's message goes into: its own, or a thread of it.
func (s *Service) target(ctx context.Context, wh *Webhook, threadID *int64) (int64, error) {
	if threadID == nil || *threadID == wh.RoomID {
		return wh.RoomID, nil
	}
	th, err := s.rooms.GetByID(ctx, *threadID)
	if err != nil {
		return 0, err
	}
	// A webhook has no membership in a private thread. Give the same
	// answer as for an unrelated thread on every message operation.
	if th == nil || th.Type != rooms.TypeThread || th.ThreadIsPrivate() || th.ParentID == nil || *th.ParentID != wh.RoomID {
		return 0, ErrThreadNotInRoom
	}
	// A thread keeps the encryption its room had when it was started, so a room that turned
	// encryption on can still have plaintext threads: its webhooks stop in those too.
	if parent, err := s.rooms.GetByID(ctx, wh.RoomID); err != nil {
		return 0, err
	} else if parent == nil || parent.E2EEOn() {
		return 0, messages.ErrWebhookEncrypted
	}
	return th.ID, nil
}

// validAvatarURL: a per-message avatar is an https URL (served to readers through the media
// proxy, never loaded from its source).
func validAvatarURL(u string) bool {
	u = strings.TrimSpace(u)
	return strings.HasPrefix(u, "https://") && len(u) > len("https://") && len(u) <= MaxAvatarURL && !strings.ContainsAny(u, " \t\r\n")
}

func (s *Service) upload(ctx context.Context, wh *Webhook, roomID int64, files []File) ([]string, error) {
	if len(files) > MaxFiles {
		return nil, messages.ErrTooManyAttachments
	}
	ids := make([]string, 0, len(files))
	for _, f := range files {
		r, err := f.Open()
		if err != nil {
			return nil, messages.ErrInvalidInput
		}
		att, err := s.msgs.UploadWebhookFile(ctx, wh.ID, roomID, &messages.UploadAttachmentInput{
			Filename: f.Filename, ContentType: f.ContentType, Size: f.Size, Width: f.Width, Height: f.Height, Body: r,
		})
		_ = r.Close()
		if err != nil {
			return nil, err
		}
		ids = append(ids, att.ID)
	}
	return ids, nil
}

// Execute posts a message through a webhook.
func (s *Service) Execute(ctx context.Context, webhookID int64, cred Credential, in ExecuteInput) (*messages.Message, error) {
	wh, err := s.authenticate(ctx, webhookID, cred)
	if err != nil {
		return nil, err
	}
	if err := s.rate(ctx, wh); err != nil {
		return nil, err
	}
	if in.Flags&^(FlagSuppressEmbeds|FlagSuppressNotifications) != 0 {
		return nil, &UnsupportedFieldError{Field: "flags"}
	}
	roomID, err := s.target(ctx, wh, in.ThreadID)
	if err != nil {
		return nil, err
	}
	// The room is checked before any file is stored.
	if _, err := s.msgs.WebhookRoomOK(ctx, roomID); err != nil {
		return nil, err
	}
	name := wh.Name
	if strings.TrimSpace(in.Username) != "" {
		if name, err = s.checkName(ctx, wh.SpaceID, in.Username); err != nil {
			return nil, err
		}
	}
	avatar := wh.Avatar
	if strings.TrimSpace(in.AvatarURL) != "" {
		if !validAvatarURL(in.AvatarURL) {
			return nil, ErrInvalidAvatar
		}
		avatar = strings.TrimSpace(in.AvatarURL)
	}
	if strings.TrimSpace(in.Content) == "" && len(in.Embeds) == 0 && len(in.Files) == 0 {
		return nil, messages.ErrEmptyMessage
	}
	files, err := s.upload(ctx, wh, roomID, in.Files)
	if err != nil {
		return nil, err
	}
	m, err := s.msgs.CreateFromWebhook(ctx, &messages.WebhookSend{
		WebhookID:       wh.ID,
		RoomID:          roomID,
		Content:         in.Content,
		Embeds:          in.Embeds,
		Attachments:     files,
		Masquerade:      messages.Masquerade{Name: name, Avatar: avatar, WebhookName: wh.Name},
		AllowedMentions: in.AllowedMentions,
		MassMentions:    wh.MassMentions,
		Silent:          in.Flags&FlagSuppressNotifications != 0,
	})
	if err != nil {
		return nil, err
	}
	s.touch(ctx, wh)
	return m, nil
}

// touch records when the webhook was last used, at most once a minute.
func (s *Service) touch(ctx context.Context, wh *Webhook) {
	now := s.now()
	if wh.LastUsedAt != nil && now.Sub(*wh.LastUsedAt) < time.Minute {
		return
	}
	if err := s.repo.TouchLastUsed(ctx, wh.ID, now); err != nil {
		logger.Err("webhooks", err, map[string]any{"webhook_id": wh.ID, "step": "last used"})
	}
}

// editRate counts one message edit or delete against the webhook's budget.
func (s *Service) editRate(ctx context.Context, wh *Webhook) error {
	if ok, _, retry := s.lim.hit(ctx, "wh:e:"+id.Format(wh.ID), editRate); !ok {
		return &RateLimitError{RetryAfter: retry, Scope: "webhook", Limit: editRate.Max}
	}
	return nil
}

// GetMessage is GET /webhooks/:id/:token/messages/:message_id.
func (s *Service) GetMessage(ctx context.Context, webhookID int64, cred Credential, msgID int64, threadID *int64) (*messages.Message, error) {
	wh, err := s.authenticate(ctx, webhookID, cred)
	if err != nil {
		return nil, err
	}
	roomID, err := s.target(ctx, wh, threadID)
	if err != nil {
		return nil, err
	}
	return s.msgs.GetWebhookMessage(ctx, wh.ID, roomID, msgID)
}

// EditInput is PATCH /webhooks/:id/:token/messages/:message_id.
type EditInput struct {
	Content         *string
	Embeds          messages.EmbedList
	AllowedMentions *messages.AllowedMentions
	// Keep is the attachments array: the files to keep, by id; nil keeps them all.
	Keep  *[]string
	Files []File
}

// EditMessage edits a message the webhook posted.
func (s *Service) EditMessage(ctx context.Context, webhookID int64, cred Credential, msgID int64, threadID *int64, in EditInput) (*messages.Message, error) {
	wh, err := s.authenticate(ctx, webhookID, cred)
	if err != nil {
		return nil, err
	}
	if err := s.editRate(ctx, wh); err != nil {
		return nil, err
	}
	roomID, err := s.target(ctx, wh, threadID)
	if err != nil {
		return nil, err
	}
	if _, err := s.msgs.GetWebhookMessage(ctx, wh.ID, roomID, msgID); err != nil {
		return nil, err
	}
	files, err := s.upload(ctx, wh, roomID, in.Files)
	if err != nil {
		return nil, err
	}
	return s.msgs.EditWebhookMessage(ctx, &messages.WebhookEdit{
		WebhookID: wh.ID, RoomID: roomID, MessageID: msgID, Content: in.Content, Embeds: in.Embeds,
		Keep: in.Keep, NewFiles: files, AllowedMentions: in.AllowedMentions, MassMentions: wh.MassMentions,
	})
}

// DeleteMessage deletes a message the webhook posted.
func (s *Service) DeleteMessage(ctx context.Context, webhookID int64, cred Credential, msgID int64, threadID *int64) error {
	wh, err := s.authenticate(ctx, webhookID, cred)
	if err != nil {
		return err
	}
	if err := s.editRate(ctx, wh); err != nil {
		return err
	}
	roomID, err := s.target(ctx, wh, threadID)
	if err != nil {
		return err
	}
	return s.msgs.DeleteWebhookMessage(ctx, wh.ID, roomID, msgID)
}

// ---- rooms ------------------------------------------------------------------------------

// RoomEncryptionChanged (spaces.WebhookHooks): a room's webhooks stop while it is encrypted
// (every execute checks the room) and work again when it is not; their disabled_reason says
// so. Clients refetch on WEBHOOKS_UPDATE. Its bridges are disabled, and when encryption goes
// off again left paused for a person to resume (bridgeRoomEncryption).
func (s *Service) RoomEncryptionChanged(ctx context.Context, spaceID, roomID int64, on bool) {
	list, err := s.repo.ListByRoom(ctx, roomID)
	if err != nil {
		logger.Err("webhooks", err, map[string]any{"room_id": roomID, "step": "encryption changed"})
		return
	}
	if len(list) > 0 {
		s.webhooksUpdate(ctx, spaceID, roomID)
		s.bridgeRoomEncryption(ctx, roomID, on)
	}
}

// RoomRemoved (spaces.WebhookHooks): a deleted room's webhooks go with it. The room's own
// deletion is what the audit log records.
func (s *Service) RoomRemoved(ctx context.Context, _, roomID int64) {
	list, err := s.repo.ListByRoom(ctx, roomID)
	if err != nil {
		logger.Err("webhooks", err, map[string]any{"room_id": roomID, "step": "room removed"})
		return
	}
	for i := range list {
		wh := &list[i]
		if err := s.repo.Delete(ctx, wh); err != nil {
			logger.Err("webhooks", err, map[string]any{"webhook_id": wh.ID, "step": "room removed"})
			continue
		}
		if wh.Avatar != "" && s.avatars != nil {
			s.avatars.Delete(ctx, wh.Avatar)
		}
		if wh.Type == TypeBridge {
			s.cleanupRemovedBridge(ctx, wh)
		}
		s.unfollowed(ctx, wh)
	}
}
