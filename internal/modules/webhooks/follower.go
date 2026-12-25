package webhooks

import (
	"context"
	"errors"
	"strings"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Follower webhooks (type 2, Discord's "Channel Follower"): a room following an announcement
// room. internal/modules/announcements decides who may follow and what reaches a follower;
// this file makes and lists the webhook, which is the follow itself - deleting it (any way a
// webhook goes) is unfollowing, and FollowerHooks tells the source. A follower has no token,
// never moves to another room and never pings.

// FollowSource is the announcement room a follow is of, as the instance hosting it names it.
type FollowSource struct {
	SpaceID   int64
	RoomID    int64
	Domain    string // "" = this instance
	SpaceName string
	RoomName  string
}

// FollowerHooks is told when a follower webhook goes, however it went.
type FollowerHooks interface {
	Unfollowed(ctx context.Context, wh *Webhook)
}

// SetFollowerHooks wires the announcements module in.
func (s *Service) SetFollowerHooks(h FollowerHooks) { s.followers = h }

// ErrAlreadyFollowing: the room already follows that announcement room (409).
var ErrAlreadyFollowing = errors.New("this room already follows that announcement room")

// ErrFollowRoom: a follow goes into a space's text room.
var ErrFollowRoom = errors.New("announcements can only be followed into a space's text room")

func (s *Service) unfollowed(ctx context.Context, wh *Webhook) {
	if wh.IsFollower() && s.followers != nil {
		s.followers.Unfollowed(ctx, wh)
	}
}

// FollowsFrom reports whether the webhook follows that source room.
func (w *Webhook) FollowsFrom(domain string, roomID int64) bool {
	return w.IsFollower() && w.SourceRoomID != nil && *w.SourceRoomID == roomID && w.SourceDomain == domain
}

// FollowTarget checks that actor may make a follow into roomID: a plaintext text room of a
// space hosted here, Manage Webhooks there, room for one more webhook, not already following.
func (s *Service) FollowTarget(ctx context.Context, actor *auth.User, roomID int64, src FollowSource) (*rooms.Room, error) {
	room, err := s.webhookRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room.Type != rooms.TypeSpaceText {
		return nil, ErrFollowRoom
	}
	if err := s.requireManage(ctx, actor.ID, room); err != nil {
		return nil, err
	}
	if err := s.postable(ctx, roomID); err != nil {
		return nil, err
	}
	list, err := s.repo.ListByRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].FollowsFrom(src.Domain, src.RoomID) {
			return nil, ErrAlreadyFollowing
		}
	}
	if len(list) >= s.cfg.PerRoom {
		return nil, &LimitError{Max: s.cfg.PerRoom, Scope: "room"}
	}
	if n, err := s.repo.CountBySpace(ctx, *room.SpaceID); err != nil {
		return nil, err
	} else if n >= s.cfg.PerSpace {
		return nil, &LimitError{Max: s.cfg.PerSpace, Scope: "space"}
	}
	return room, nil
}

// CreateFollower makes the follower webhook of a follow FollowTarget allowed. Its name is the
// source space's (the masquerade rules of the target space apply; a refused name becomes
// "Announcements").
func (s *Service) CreateFollower(ctx context.Context, actor *auth.User, room *rooms.Room, src FollowSource) (*Webhook, error) {
	name, err := s.checkName(ctx, *room.SpaceID, followerName(src.SpaceName))
	if err != nil {
		name = "Announcements"
	}
	now := s.now()
	sid, rid := src.SpaceID, src.RoomID
	wh := &Webhook{
		ID: id.Next(), Type: TypeFollower, SpaceID: *room.SpaceID, RoomID: room.ID, Name: name,
		CreatorID: actor.ID, CreatedAt: now, UpdatedAt: now,
		SourceSpaceID: &sid, SourceRoomID: &rid, SourceDomain: src.Domain,
		Remote: followerLabel(src),
	}
	if actor.Bot {
		app := actor.ID
		wh.ApplicationID = &app
	}
	if err := s.placeWebhook(ctx, wh, 0); err != nil {
		return nil, err
	}
	s.audit(ctx, wh, actor.ID, spaces.AuditWebhookCreate, map[string]spaces.AuditChange{
		"name":    {New: wh.Name},
		"room_id": {New: id.Format(room.ID)},
		"via":     {New: "follow"},
		"source":  {New: wh.Remote},
	}, "")
	s.webhooksUpdate(ctx, wh.SpaceID, room.ID)
	return wh, nil
}

// RemoveFollower deletes a follower webhook because its source went away (the room stopped
// being an announcement room, or was deleted with its space): logged in the follower's space
// as via source_gone. A webhook that is not that source's follower is left alone.
func (s *Service) RemoveFollower(ctx context.Context, webhookID int64, domain string, sourceRoomID int64) {
	wh, err := s.repo.Get(ctx, webhookID)
	if err != nil || wh == nil || !wh.FollowsFrom(domain, sourceRoomID) {
		return
	}
	if err := s.remove(ctx, wh, 0, "", map[string]spaces.AuditChange{"via": {New: "source_gone"}}); err != nil {
		logger.Err("webhooks", err, map[string]any{"webhook_id": webhookID, "step": "source gone"})
	}
}

// Follower loads a follower webhook of that source (nil for anything else).
func (s *Service) Follower(ctx context.Context, webhookID int64, domain string, sourceRoomID int64) *Webhook {
	wh, err := s.repo.Get(ctx, webhookID)
	if err != nil || wh == nil || !wh.FollowsFrom(domain, sourceRoomID) {
		return nil
	}
	return wh
}

func followerName(spaceName string) string {
	n := strings.TrimSpace(spaceName)
	if n == "" {
		return "Announcements"
	}
	if r := []rune(n); len(r) > MaxNameRunes {
		n = string(r[:MaxNameRunes])
	}
	return n
}

// followerLabel is what a follower webhook says it follows ("Space #room"), kept in the row's
// remote column for the webhook list.
func followerLabel(src FollowSource) string {
	label := strings.TrimSpace(src.SpaceName) + " #" + strings.TrimSpace(src.RoomName)
	if r := []rune(label); len(r) > 200 {
		label = string(r[:200])
	}
	return label
}
