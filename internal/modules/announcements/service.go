// Package announcements is announcement rooms (Discord's announcement channels): a space text
// room other spaces follow, whose messages reach them only when someone presses Publish.
//
// A follow is a follower webhook (type 2) in the following room, which internal/modules/webhooks
// owns; this module keeps the source's list of followers (announcement_followers), decides who
// may follow and publish, and sends each published message to every follower as a copy
// (messages/crosspost.go) - into rooms on this instance directly, to other instances through
// the federation engine (Federator), which posts them there through that instance's own
// follower webhooks. An edit of a published message rewrites its copies and a delete deletes
// them (the author keeps control of their words; Discord only flags them). When the room
// stops being an announcement room, or is deleted, its followers' webhooks go too.
package announcements

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/webhooks"
	"github.com/StrafeChat/equinox/internal/safego"
)

// PublishLimit is how many messages a room may publish per PublishWindow (Discord's 10 an hour).
const (
	PublishLimit  = 10
	PublishWindow = time.Hour
)

// Errors (handler.go maps them).
var (
	ErrNotAnnouncement = errors.New("this room is not an announcement room")
	ErrFollowSelf      = errors.New("a room cannot follow itself")
	ErrNoAccess        = errors.New("you cannot see that announcement room")
)

// PublishRateError: the room published PublishLimit messages within the window.
type PublishRateError struct{ RetryAfter time.Duration }

func (e *PublishRateError) Error() string {
	return "this room has published as many messages as it may this hour"
}

// Messages is what this module needs of the messages service.
type Messages interface {
	PublishableMessage(ctx context.Context, roomID, msgID int64) (*rooms.Room, *messages.Message, error)
	MarkPublished(ctx context.Context, room *rooms.Room, m *messages.Message) (*messages.Message, error)
	CreateCopy(ctx context.Context, in *messages.Copy) (*messages.Message, error)
	UpdateCopy(ctx context.Context, webhookID, roomID, msgID int64, content string, embeds []messages.Embed) error
	DeleteCopy(ctx context.Context, webhookID, roomID, msgID int64) error
	PostFollowNotice(ctx context.Context, roomID, actorID int64, spaceName, roomName string)
	FlattenMentions(ctx context.Context, spaceID int64, text string) string
	Get(ctx context.Context, userID, roomID, msgID int64) (*messages.Message, []messages.ReactionSummary, error)
}

// Webhooks is what it needs of the webhooks service (webhooks/follower.go).
type Webhooks interface {
	FollowTarget(ctx context.Context, actor *auth.User, roomID int64, src webhooks.FollowSource) (*rooms.Room, error)
	CreateFollower(ctx context.Context, actor *auth.User, room *rooms.Room, src webhooks.FollowSource) (*webhooks.Webhook, error)
	RemoveFollower(ctx context.Context, webhookID int64, domain string, sourceRoomID int64)
	Follower(ctx context.Context, webhookID int64, domain string, sourceRoomID int64) *webhooks.Webhook
}

// Spaces is what it needs of the spaces module.
type Spaces interface {
	EffectiveChannelPermissions(ctx context.Context, userID, spaceID, roomID int64) (int64, error)
	GetSpace(ctx context.Context, spaceID int64) (*spaces.Space, error)
}

// Rooms loads rooms.
type Rooms interface {
	GetByID(ctx context.Context, id int64) (*rooms.Room, error)
}

// Delivery is a published message (or a change to one) going to another instance's followers.
// Ids are this instance's own; the content is already flattened.
type Delivery struct {
	Op          string // create | update | delete | gone
	SpaceID     int64
	RoomID      int64
	MessageID   int64
	SpaceName   string
	RoomName    string
	Icon        string
	Content     string
	Embeds      []messages.Embed
	Attachments []messages.Attachment
	Webhooks    []int64
}

// Delivery ops.
const (
	OpCreate = "create"
	OpUpdate = "update"
	OpDelete = "delete"
	OpGone   = "gone"
)

// Federator carries follows and publications between instances (internal/federation); nil
// when this instance does not federate.
type Federator interface {
	// OriginOf names the instance hosting a mirrored room and the space and room ids it uses;
	// "" for a room hosted here.
	OriginOf(ctx context.Context, room *rooms.Room) (domain string, spaceID, roomID int64)
	// Follow registers a follower webhook made here with the instance hosting the room.
	Follow(ctx context.Context, domain string, room *rooms.Room, actor *auth.User, webhookID int64) error
	// Unfollow tells it the follower webhook is gone (best-effort).
	Unfollow(ctx context.Context, domain string, sourceRoomID, webhookID int64)
	// Deliver sends a publication to one follower instance (durable, best-effort).
	Deliver(ctx context.Context, domain string, d *Delivery)
	// PublishRemote asks the hosting instance to publish one of its room's messages.
	PublishRemote(ctx context.Context, origin string, room *rooms.Room, actorID, msgID int64) error
}

// Service is announcement rooms.
type Service struct {
	repo  Repository
	rooms Rooms
	msgs  Messages
	hooks Webhooks
	sp    Spaces
	fed   Federator
	rdb   *redis.Client
	// prefix namespaces the publish budget's Redis keys.
	prefix string
	// runLater runs the fan-out after the request (nil: a goroutine).
	runLater func(func(ctx context.Context))
}

// NewService wires the module.
func NewService(repo Repository, roomRepo Rooms, msgs Messages, hooks Webhooks, sp Spaces, rdb *redis.Client, prefix string) *Service {
	return &Service{repo: repo, rooms: roomRepo, msgs: msgs, hooks: hooks, sp: sp, rdb: rdb, prefix: prefix}
}

// SetFederator wires the federation engine in.
func (s *Service) SetFederator(f Federator) { s.fed = f }

func (s *Service) later(fn func(ctx context.Context)) {
	if s.runLater != nil {
		s.runLater(fn)
		return
	}
	safego.Go("announcements", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		fn(ctx)
	})
}

func (s *Service) origin(ctx context.Context, room *rooms.Room) (string, int64, int64) {
	if s.fed == nil || room.SpaceID == nil {
		return "", 0, 0
	}
	return s.fed.OriginOf(ctx, room)
}

func (s *Service) perms(ctx context.Context, userID int64, room *rooms.Room) (int64, error) {
	p, err := s.sp.EffectiveChannelPermissions(ctx, userID, *room.SpaceID, room.ID)
	if errors.Is(err, spaces.ErrNotMember) || errors.Is(err, spaces.ErrSpaceNotFound) {
		return 0, nil
	}
	return p, err
}

// announcementRoom loads an announcement room the user can see.
func (s *Service) announcementRoom(ctx context.Context, userID, roomID int64) (*rooms.Room, int64, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, 0, err
	}
	if room == nil || room.SpaceID == nil {
		return nil, 0, ErrNoAccess
	}
	p, err := s.perms(ctx, userID, room)
	if err != nil {
		return nil, 0, err
	}
	if !permissions.Has(p, permissions.PermViewRoom) {
		return nil, 0, ErrNoAccess
	}
	if !room.IsAnnouncement() {
		return nil, 0, ErrNotAnnouncement
	}
	return room, p, nil
}

// ---- following ------------------------------------------------------------------------

// Followed is the answer to a follow (Discord's Followed Channel).
type Followed struct {
	RoomID    int64
	WebhookID int64
}

// Follow makes targetRoomID follow the announcement room sourceRoomID: a follower webhook
// there, the source told (here, or the instance hosting it), a notice in the target room.
func (s *Service) Follow(ctx context.Context, actor *auth.User, sourceRoomID, targetRoomID int64) (*Followed, error) {
	if sourceRoomID == targetRoomID {
		return nil, ErrFollowSelf
	}
	room, _, err := s.announcementRoom(ctx, actor.ID, sourceRoomID)
	if err != nil {
		return nil, err
	}
	spaceName, _ := s.spaceIdentity(ctx, *room.SpaceID)
	src := webhooks.FollowSource{SpaceID: *room.SpaceID, RoomID: room.ID, SpaceName: spaceName, RoomName: room.Name}
	domain, originSpace, originRoom := s.origin(ctx, room)
	if domain != "" {
		src.Domain, src.SpaceID, src.RoomID = domain, originSpace, originRoom
	}
	target, err := s.hooks.FollowTarget(ctx, actor, targetRoomID, src)
	if err != nil {
		return nil, err
	}
	wh, err := s.hooks.CreateFollower(ctx, actor, target, src)
	if err != nil {
		return nil, err
	}
	if domain == "" {
		err = s.repo.AddFollower(ctx, &Follower{SourceRoomID: room.ID, WebhookID: wh.ID, ActorID: actor.ID, TargetRoomID: target.ID, TargetSpaceID: *target.SpaceID})
	} else {
		err = s.fed.Follow(ctx, domain, room, actor, wh.ID)
	}
	if err != nil {
		// The source never heard of it: the webhook would only sit there.
		s.hooks.RemoveFollower(ctx, wh.ID, src.Domain, src.RoomID)
		return nil, err
	}
	s.msgs.PostFollowNotice(ctx, target.ID, actor.ID, spaceName, room.Name)
	return &Followed{RoomID: room.ID, WebhookID: wh.ID}, nil
}

// Unfollowed (webhooks.FollowerHooks): a follower webhook went; its source forgets it.
func (s *Service) Unfollowed(ctx context.Context, wh *webhooks.Webhook) {
	if wh == nil || wh.SourceRoomID == nil {
		return
	}
	if wh.SourceDomain == "" {
		if err := s.repo.RemoveFollower(ctx, *wh.SourceRoomID, "", wh.ID); err != nil {
			logger.Err("announcements", err, map[string]any{"webhook_id": wh.ID, "step": "unfollow"})
		}
		return
	}
	if s.fed != nil {
		s.fed.Unfollow(ctx, wh.SourceDomain, *wh.SourceRoomID, wh.ID)
	}
}

// RemoteFollow registers a follower webhook another instance made (federation): actor is the
// local copy of the person who followed, who must be able to see the room.
func (s *Service) RemoteFollow(ctx context.Context, domain string, actor *auth.User, roomID, webhookID int64) error {
	if domain == "" || webhookID == 0 {
		return ErrNoAccess
	}
	room, _, err := s.announcementRoom(ctx, actor.ID, roomID)
	if err != nil {
		return err
	}
	if d, _, _ := s.origin(ctx, room); d != "" {
		return ErrNoAccess // only the instance hosting the room keeps its followers
	}
	return s.repo.AddFollower(ctx, &Follower{SourceRoomID: room.ID, Domain: domain, WebhookID: webhookID, ActorID: actor.ID})
}

// RemoteUnfollow forgets another instance's follower webhook.
func (s *Service) RemoteUnfollow(ctx context.Context, domain string, roomID, webhookID int64) error {
	if domain == "" {
		return nil
	}
	return s.repo.RemoveFollower(ctx, roomID, domain, webhookID)
}

// ---- publishing -------------------------------------------------------------------------

// Publish sends a message of an announcement room to every room following it. The author may
// publish their own message with Send Messages; anyone else's (a webhook's included) takes
// Manage Messages. Publishing twice sends nothing more.
func (s *Service) Publish(ctx context.Context, actor *auth.User, roomID, msgID int64) (*messages.Message, error) {
	room, p, err := s.announcementRoom(ctx, actor.ID, roomID)
	if err != nil {
		return nil, err
	}
	if domain, _, _ := s.origin(ctx, room); domain != "" {
		if s.fed == nil {
			return nil, ErrNotAnnouncement
		}
		if err := s.fed.PublishRemote(ctx, domain, room, actor.ID, msgID); err != nil {
			return nil, err
		}
		m, _, err := s.msgs.Get(ctx, actor.ID, roomID, msgID)
		if err == nil && m != nil {
			m.Flags |= messages.FlagPublished
		}
		return m, err
	}
	_, m, err := s.msgs.PublishableMessage(ctx, roomID, msgID)
	if err != nil {
		return nil, err
	}
	own := m.SenderID == actor.ID && !m.IsWebhookMessage()
	switch {
	case own && !permissions.Has(p, permissions.PermSendMessages):
		return nil, &webhooks.PermissionError{Permission: "SEND_MESSAGES"}
	case !own && !permissions.Has(p, permissions.PermManageMessages):
		return nil, &webhooks.PermissionError{Permission: "MANAGE_MESSAGES"}
	}
	if m.Flags&messages.FlagPublished != 0 {
		return m, nil
	}
	if err := s.spend(ctx, room.ID); err != nil {
		return nil, err
	}
	m, err = s.msgs.MarkPublished(ctx, room, m)
	if err != nil {
		return nil, err
	}
	published := *m
	s.later(func(ctx context.Context) { s.fanOut(ctx, room, &published, OpCreate) })
	return m, nil
}

// spend takes one publication from the room's hourly budget.
func (s *Service) spend(ctx context.Context, roomID int64) error {
	if s.rdb == nil {
		return nil
	}
	key := fmt.Sprintf("%sannounce:publish:%d", s.prefix, roomID)
	n, err := s.rdb.Incr(ctx, key).Result()
	if err != nil {
		return nil // the budget is a courtesy; a Redis hiccup does not stop a publication
	}
	if n == 1 {
		s.rdb.Expire(ctx, key, PublishWindow)
	}
	if n > PublishLimit {
		ttl, _ := s.rdb.TTL(ctx, key).Result()
		if ttl <= 0 {
			ttl = PublishWindow
		}
		return &PublishRateError{RetryAfter: ttl}
	}
	return nil
}

// spaceIdentity is the name and icon a space's copies show.
func (s *Service) spaceIdentity(ctx context.Context, spaceID int64) (string, string) {
	sp, err := s.sp.GetSpace(ctx, spaceID)
	if err != nil || sp == nil {
		return "", ""
	}
	return sp.Name, sp.Icon
}

// copyOf is what a published message's copies say.
func (s *Service) copyOf(ctx context.Context, room *rooms.Room, m *messages.Message) *Delivery {
	name, icon := s.spaceIdentity(ctx, *room.SpaceID)
	return &Delivery{
		SpaceID: *room.SpaceID, RoomID: room.ID, MessageID: m.ID,
		SpaceName: name, RoomName: room.Name, Icon: icon,
		Content:     s.msgs.FlattenMentions(ctx, *room.SpaceID, m.Plaintext),
		Embeds:      m.Embeds(),
		Attachments: m.Attachments(),
	}
}

// mayReceive checks the creator's current source permissions. Do not remove the follow
// here: even a suspended follow must still receive deletions of past copies. Only a
// legacy local webhook has a verifiable creator; a legacy remote follow must be remade.
func (s *Service) mayReceive(ctx context.Context, room *rooms.Room, f Follower) (bool, error) {
	actor := f.ActorID
	if actor == 0 && f.Domain == "" {
		if wh := s.hooks.Follower(ctx, f.WebhookID, "", f.SourceRoomID); wh != nil {
			actor = wh.CreatorID
		}
	}
	if actor == 0 {
		return false, nil
	}
	p, err := s.perms(ctx, actor, room)
	return err == nil && permissions.Has(p, permissions.PermViewRoom), err
}

// AllowedRemoteHooks rechecks an already queued content delivery when it is actually
// about to leave this instance. Never add a new follower to an old publication.
func (s *Service) AllowedRemoteHooks(ctx context.Context, roomID int64, domain string, queued []int64) ([]int64, error) {
	if domain == "" || len(queued) == 0 {
		return nil, nil
	}
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil || room == nil || room.SpaceID == nil || !room.IsAnnouncement() {
		return nil, err
	}
	followers, err := s.repo.ListPeerFollowers(ctx, roomID, domain)
	if err != nil {
		return nil, err
	}
	candidates := make(map[int64]bool, len(queued))
	for _, wid := range queued {
		candidates[wid] = true
	}
	var allowed []int64
	for _, f := range followers {
		if !candidates[f.WebhookID] {
			continue
		}
		ok, err := s.mayReceive(ctx, room, f)
		if err != nil {
			return nil, err // let the outbox retry without sending an unchecked payload
		}
		if ok {
			allowed = append(allowed, f.WebhookID)
		}
	}
	return allowed, nil
}

// fanOut sends a publication (or a change to one) to every follower: rooms here directly,
// other instances one delivery each.
func (s *Service) fanOut(ctx context.Context, room *rooms.Room, m *messages.Message, op string) {
	followers, err := s.repo.ListFollowers(ctx, room.ID)
	if err != nil {
		logger.Err("announcements", err, map[string]any{"room_id": room.ID, "step": "list followers"})
		return
	}
	var d *Delivery
	if op != OpDelete {
		d = s.copyOf(ctx, room, m)
	} else {
		d = &Delivery{SpaceID: *room.SpaceID, RoomID: room.ID, MessageID: m.ID}
	}
	d.Op = op
	remote := map[string][]int64{}
	var local []int64
	for _, f := range followers {
		if op != OpDelete {
			ok, err := s.mayReceive(ctx, room, f)
			if err != nil {
				logger.Err("announcements", err, map[string]any{"room_id": room.ID, "step": "check follower"})
			}
			if !ok {
				continue
			}
		}
		if f.Domain == "" {
			local = append(local, f.WebhookID)
		} else {
			remote[f.Domain] = append(remote[f.Domain], f.WebhookID)
		}
	}
	if len(local) > 0 {
		ld := *d
		ld.Webhooks = local
		s.apply(ctx, "", &ld)
	}
	if s.fed == nil {
		return
	}
	for domain, hooks := range remote {
		rd := *d
		rd.Webhooks = hooks
		s.fed.Deliver(ctx, domain, &rd)
	}
}

// Delivered applies a delivery from the instance hosting an announcement room (federation).
func (s *Service) Delivered(ctx context.Context, domain string, d *Delivery) {
	if domain == "" || d == nil {
		return
	}
	s.apply(ctx, domain, d)
}

// apply makes a delivery's copies here: domain is the instance hosting the source ("" here).
// Every webhook named must really follow that source; one that does not is skipped (and,
// for a local follower whose webhook is gone, forgotten).
func (s *Service) apply(ctx context.Context, domain string, d *Delivery) {
	key := SourceKey(domain, d.RoomID, d.MessageID)
	switch d.Op {
	case OpCreate:
		for _, wid := range d.Webhooks {
			wh := s.hooks.Follower(ctx, wid, domain, d.RoomID)
			if wh == nil {
				if domain == "" {
					_ = s.repo.RemoveFollower(ctx, d.RoomID, "", wid)
				}
				continue
			}
			copyMsg, err := s.msgs.CreateCopy(ctx, &messages.Copy{
				WebhookID: wh.ID, RoomID: wh.RoomID,
				Content: d.Content, Embeds: d.Embeds, Attachments: d.Attachments,
				Masquerade: messages.Masquerade{Name: copyName(d.SpaceName), Avatar: d.Icon, WebhookName: "#" + d.RoomName},
				Reference:  messages.Reference{SpaceID: d.SpaceID, RoomID: d.RoomID, MessageID: d.MessageID, Domain: domain},
			})
			if err != nil {
				logger.Err("announcements", err, map[string]any{"webhook_id": wid, "source": key, "step": "copy"})
				continue
			}
			if err := s.repo.PutCopy(ctx, &CopyRow{Source: key, WebhookID: wh.ID, RoomID: wh.RoomID, MessageID: copyMsg.ID}); err != nil {
				logger.Err("announcements", err, map[string]any{"source": key, "step": "record copy"})
			}
		}
	case OpUpdate, OpDelete:
		copies, err := s.repo.ListCopies(ctx, key)
		if err != nil {
			logger.Err("announcements", err, map[string]any{"source": key, "step": "list copies"})
			return
		}
		named := map[int64]bool{}
		for _, w := range d.Webhooks {
			named[w] = true
		}
		for _, c := range copies {
			if !named[c.WebhookID] {
				continue
			}
			if d.Op == OpUpdate {
				err = s.msgs.UpdateCopy(ctx, c.WebhookID, c.RoomID, c.MessageID, d.Content, d.Embeds)
			} else {
				err = s.msgs.DeleteCopy(ctx, c.WebhookID, c.RoomID, c.MessageID)
			}
			if err != nil && !errors.Is(err, messages.ErrMessageNotFound) {
				logger.Err("announcements", err, map[string]any{"source": key, "copy": c.MessageID, "step": d.Op})
			}
		}
		if d.Op == OpDelete {
			_ = s.repo.DeleteCopies(ctx, key)
		}
	case OpGone:
		for _, wid := range d.Webhooks {
			s.hooks.RemoveFollower(ctx, wid, domain, d.RoomID)
		}
	}
}

func copyName(spaceName string) string {
	if n := strings.TrimSpace(spaceName); n != "" {
		return n
	}
	return "Announcements"
}

// PublishedEdited (messages.AnnouncementHooks): the copies say what the original says now.
func (s *Service) PublishedEdited(ctx context.Context, room *rooms.Room, m *messages.Message) {
	if d, _, _ := s.origin(ctx, room); d != "" {
		return
	}
	cp := *m
	s.later(func(ctx context.Context) { s.fanOut(ctx, room, &cp, OpUpdate) })
}

// PublishedDeleted (messages.AnnouncementHooks): the copies go with the original.
func (s *Service) PublishedDeleted(ctx context.Context, room *rooms.Room, m *messages.Message) {
	if room == nil || room.SpaceID == nil {
		return
	}
	if d, _, _ := s.origin(ctx, room); d != "" {
		return
	}
	cp := *m
	s.later(func(ctx context.Context) { s.fanOut(ctx, room, &cp, OpDelete) })
}

// ---- the room ---------------------------------------------------------------------------

// SourceGone: the room stopped being an announcement room, or is being deleted. Its
// followers' webhooks are removed (logged in their spaces as via source_gone).
func (s *Service) SourceGone(ctx context.Context, roomID int64) {
	followers, err := s.repo.ListFollowers(ctx, roomID)
	if err != nil {
		logger.Err("announcements", err, map[string]any{"room_id": roomID, "step": "source gone"})
		return
	}
	if len(followers) == 0 {
		return
	}
	remote := map[string][]int64{}
	for _, f := range followers {
		if f.Domain == "" {
			s.hooks.RemoveFollower(ctx, f.WebhookID, "", roomID)
		} else {
			remote[f.Domain] = append(remote[f.Domain], f.WebhookID)
		}
	}
	if s.fed != nil {
		for domain, hooks := range remote {
			s.fed.Deliver(ctx, domain, &Delivery{Op: OpGone, RoomID: roomID, Webhooks: hooks})
		}
	}
	if err := s.repo.DeleteFollowers(ctx, roomID); err != nil {
		logger.Err("announcements", err, map[string]any{"room_id": roomID, "step": "forget followers"})
	}
}

// AnnouncementChanged (spaces.AnnouncementHooks): turning it off ends every follow.
func (s *Service) AnnouncementChanged(ctx context.Context, _, roomID int64, on bool) {
	if !on {
		s.SourceGone(ctx, roomID)
	}
}

// RoomRemoved (spaces.AnnouncementHooks): a deleted room's followers lose their follow.
func (s *Service) RoomRemoved(ctx context.Context, _, roomID int64) {
	s.SourceGone(ctx, roomID)
}
