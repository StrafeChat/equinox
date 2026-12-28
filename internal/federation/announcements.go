package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/announcements"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/webhooks"
)

// Announcement rooms and forwards across instances (internal/modules/announcements,
// messages/forward.go).
//
// The instance hosting an announcement room keeps who follows it. A follow made on another
// instance - someone there following a room of a space they mirror, into one of their own
// rooms - is that instance's follower webhook, registered at the host with
// POST /announcements/follow and forgotten with /announcements/unfollow. Publishing (asked of
// the host by a mirror with POST /spaces/crosspost) sends each follower instance one
// POST /announcements/deliver naming its webhooks; it posts the copies itself, and only through
// webhooks that really follow that room on that host. Edits, deletes and the room going away
// travel the same way (op update | delete | gone).
//
// A message's flags, its message_reference and a forward's snapshot travel on MessageEvent; a
// forward into a channel hosted elsewhere is built by the sender's home instance and travels on
// SpaceMessageRequest.

// Announcements is what the federation engine needs of the announcements module.
type Announcements interface {
	AllowedRemoteHooks(ctx context.Context, roomID int64, domain string, queued []int64) ([]int64, error)
	RemoteFollow(ctx context.Context, domain string, actor *auth.User, roomID, webhookID int64) error
	RemoteUnfollow(ctx context.Context, domain string, roomID, webhookID int64) error
	Delivered(ctx context.Context, domain string, d *announcements.Delivery)
	Publish(ctx context.Context, actor *auth.User, roomID, msgID int64) (*messages.Message, error)
}

// SetAnnouncements wires the announcements module in, and into the engine's own messages
// service: an edit or delete a mirror's member makes of a published message goes through it.
func (s *Service) SetAnnouncements(a Announcements) {
	s.announce = a
	if h, ok := a.(messages.AnnouncementHooks); ok && s.msgSvc != nil {
		s.msgSvc.SetAnnouncementHooks(h)
	}
}

// SetRoleNamer names roles for the engine's messages service (forward.go).
func (s *Service) SetRoleNamer(n messages.RoleNamer) {
	if s.msgSvc != nil {
		s.msgSvc.SetRoleNamer(n)
	}
}

// ReferenceWire is a message_reference on the wire: the original as the instance hosting it
// names it (Space is that instance's space id).
type ReferenceWire struct {
	Type    int         `json:"type"`
	Space   string      `json:"space,omitempty"`
	Room    *RoomRef    `json:"room,omitempty"`
	Message *MessageRef `json:"message,omitempty"`
}

// AnnouncementFollow: POST /announcements/follow - a follower webhook the requester made.
type AnnouncementFollow struct {
	Room    RoomRef `json:"room"`
	User    string  `json:"user"`
	Webhook string  `json:"webhook"`
}

// AnnouncementUnfollow: POST /announcements/unfollow.
type AnnouncementUnfollow struct {
	Room    RoomRef `json:"room"`
	Webhook string  `json:"webhook"`
}

// AnnouncementDelivery: POST /announcements/deliver - a publication for the receiver's
// followers. Content is already flattened (no mentions); embeds are in wire form.
type AnnouncementDelivery struct {
	Op          string                `json:"op"`
	Room        RoomRef               `json:"room"`
	Space       string                `json:"space,omitempty"`
	Message     string                `json:"message,omitempty"`
	SpaceName   string                `json:"space_name,omitempty"`
	RoomName    string                `json:"room_name,omitempty"`
	Icon        string                `json:"icon,omitempty"`
	Content     string                `json:"content,omitempty"`
	Embeds      []messages.Embed      `json:"embeds,omitempty"`
	Attachments []messages.Attachment `json:"attachments,omitempty"`
	Webhooks    []string              `json:"webhooks"`
}

// SpacePublishRequest: POST /spaces/crosspost - a mirror's member publishes a message.
type SpacePublishRequest struct {
	Room    RoomRef    `json:"room"`
	Message MessageRef `json:"message"`
	User    string     `json:"user"`
}

// ---- references and snapshots on messages ---------------------------------------------

// referenceToWire names a stored reference globally.
func (s *Service) referenceToWire(ctx context.Context, r *messages.Reference) *ReferenceWire {
	if r == nil {
		return nil
	}
	w := &ReferenceWire{Type: r.Type}
	if r.RoomID == 0 || r.MessageID == 0 {
		return w
	}
	if r.Domain != "" {
		w.Space = id.Format(r.SpaceID)
		w.Room = &RoomRef{OriginDomain: r.Domain, OriginRoomID: id.Format(r.RoomID)}
		w.Message = &MessageRef{OriginDomain: r.Domain, OriginMessageID: id.Format(r.MessageID)}
		return w
	}
	if m, err := s.repo.GetRoomMapping(ctx, r.RoomID); err == nil && m != nil {
		w.Room = &RoomRef{OriginDomain: m.OriginDomain, OriginRoomID: id.Format(m.OriginRoomID)}
	} else {
		w.Room = &RoomRef{OriginDomain: s.fcfg.Domain, OriginRoomID: id.Format(r.RoomID)}
	}
	mr := s.messageRef(ctx, r.RoomID, r.MessageID)
	w.Message = &mr
	if r.SpaceID != 0 {
		if sm, err := s.repo.GetSpaceMapping(ctx, r.SpaceID); err == nil && sm != nil {
			w.Space = id.Format(sm.OriginSpaceID)
		} else {
			w.Space = id.Format(r.SpaceID)
		}
	}
	return w
}

// referenceFromWire maps a reference to this instance's ids where it holds the room (so a
// client can jump to the original), or keeps the host's ids with its domain.
func (s *Service) referenceFromWire(ctx context.Context, w *ReferenceWire) *messages.Reference {
	if w == nil {
		return nil
	}
	r := &messages.Reference{Type: w.Type}
	if w.Type != messages.RefTypeDefault && w.Type != messages.RefTypeForward {
		r.Type = messages.RefTypeForward
	}
	if w.Room == nil || w.Message == nil {
		return r
	}
	roomOrigin, err1 := id.Parse(w.Room.OriginRoomID)
	msgOrigin, err2 := id.Parse(w.Message.OriginMessageID)
	if err1 != nil || err2 != nil {
		return r
	}
	spaceOrigin, _ := id.Parse(w.Space)
	if s.IsLocalServer(w.Room.OriginDomain) {
		r.RoomID, r.MessageID, r.SpaceID = roomOrigin, msgOrigin, spaceOrigin
		return r
	}
	if local, err := s.localRoomID(ctx, w.Room.OriginDomain, roomOrigin, false); err == nil && local != 0 {
		r.RoomID = local
		if room, err := s.roomRepo.GetByID(ctx, local); err == nil && room != nil && room.SpaceID != nil {
			r.SpaceID = *room.SpaceID
			r.MessageID = msgOrigin // a channel keeps the origin's message ids
			return r
		}
		if mm, err := s.repo.GetMessageByOrigin(ctx, w.Message.OriginDomain, msgOrigin); err == nil && mm != nil {
			r.MessageID = mm.MessageID
			return r
		}
		r.RoomID = 0
	}
	r.Domain, r.SpaceID, r.RoomID, r.MessageID = w.Room.OriginDomain, spaceOrigin, roomOrigin, msgOrigin
	return r
}

// snapshotToWire is a forward's snapshot with its embeds' mentions named globally.
func (s *Service) snapshotToWire(ctx context.Context, snap *messages.Snapshot) *messages.Snapshot {
	if snap == nil {
		return nil
	}
	cp := *snap
	cp.Embeds = s.embedsToWire(ctx, snap.Embeds)
	return &cp
}

// snapshotFromWire accepts a forward's snapshot from a peer: held to a message's limits, its
// files sanitized, its embeds validated as a relayed message's are.
func (s *Service) snapshotFromWire(ctx context.Context, snap *messages.Snapshot) *messages.Snapshot {
	if snap == nil {
		return nil
	}
	cp := messages.Snapshot{
		Content:     snap.Content,
		Attachments: sanitizeAttachments(snap.Attachments),
		CreatedAt:   snap.CreatedAt.UTC(),
		EditedAt:    snap.EditedAt,
		Flags:       messages.CleanFlags(snap.Flags),
	}
	if len([]rune(cp.Content)) > messages.MaxPlaintextRunes {
		return nil
	}
	if len(snap.Embeds) > 0 {
		if embeds, err := s.peerEmbeds(ctx, snap.Embeds); err == nil {
			cp.Embeds = embeds
		}
	}
	if cp.Empty() {
		return nil
	}
	return &cp
}

// ---- announcements.Federator -------------------------------------------------------------

// OriginOf names the instance hosting a mirrored room and its ids there.
func (s *Service) OriginOf(ctx context.Context, room *rooms.Room) (string, int64, int64) {
	origin := s.RemoteOrigin(ctx, room)
	if origin == "" {
		return "", 0, 0
	}
	m, err := s.repo.GetRoomMapping(ctx, room.ID)
	if err != nil || m == nil {
		return "", 0, 0
	}
	var spaceID int64
	if sm, err := s.repo.GetSpaceMapping(ctx, *room.SpaceID); err == nil && sm != nil {
		spaceID = sm.OriginSpaceID
	}
	return origin, spaceID, m.OriginRoomID
}

// Follow registers a local follower webhook with the instance hosting the room.
func (s *Service) Follow(ctx context.Context, domain string, room *rooms.Room, actor *auth.User, webhookID int64) error {
	_, ref, err := s.mirrorScope(ctx, room)
	if err != nil {
		return err
	}
	req := AnnouncementFollow{Room: ref, User: s.FIDOf(actor), Webhook: id.Format(webhookID)}
	if _, err := s.client.Do(ctx, domain, http.MethodPost, "/announcements/follow", req, nil); err != nil {
		return messageOriginError(err, domain, "/announcements/follow")
	}
	return nil
}

// Unfollow tells the host a follower webhook is gone.
func (s *Service) Unfollow(_ context.Context, domain string, sourceRoomID, webhookID int64) {
	if !s.fcfg.IsAllowedPeer(domain) {
		return
	}
	s.send(domain, http.MethodPost, "/announcements/unfollow", AnnouncementUnfollow{
		Room: RoomRef{OriginDomain: domain, OriginRoomID: id.Format(sourceRoomID)}, Webhook: id.Format(webhookID),
	})
}

// Deliver sends a publication to one follower instance.
func (s *Service) Deliver(ctx context.Context, domain string, d *announcements.Delivery) {
	if !s.fcfg.IsAllowedPeer(domain) || d == nil {
		return
	}
	body := AnnouncementDelivery{
		Op: d.Op, Room: RoomRef{OriginDomain: s.fcfg.Domain, OriginRoomID: id.Format(d.RoomID)},
		SpaceName: d.SpaceName, RoomName: d.RoomName, Icon: d.Icon, Content: d.Content,
		Embeds: s.embedsToWire(ctx, d.Embeds), Attachments: d.Attachments,
	}
	if d.SpaceID != 0 {
		body.Space = id.Format(d.SpaceID)
	}
	if d.MessageID != 0 {
		body.Message = id.Format(d.MessageID)
	}
	for _, w := range d.Webhooks {
		body.Webhooks = append(body.Webhooks, id.Format(w))
	}
	s.send(domain, http.MethodPost, "/announcements/deliver", body)
}

// pendingAnnouncement reauthorizes queued content before each network attempt. It also
// covers entries written before the upgrade and the one-shot fallback when queueing fails.
// A nil body is an obsolete delivery to discard; an error asks the outbox to retry.
func (s *Service) pendingAnnouncement(ctx context.Context, domain string, raw json.RawMessage) (any, error) {
	var d AnnouncementDelivery
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	switch d.Op {
	case announcements.OpDelete, announcements.OpGone:
		return raw, nil
	case announcements.OpCreate, announcements.OpUpdate:
	default:
		return nil, nil
	}
	if s.announce == nil {
		return nil, errors.New("announcements service not available")
	}
	rid, err := id.Parse(d.Room.OriginRoomID)
	if err != nil || !s.IsLocalServer(d.Room.OriginDomain) {
		return nil, nil
	}
	var requested []int64
	for _, w := range d.Webhooks {
		if wid, err := id.Parse(w); err == nil && wid != 0 {
			requested = append(requested, wid)
		}
	}
	allowed, err := s.announce.AllowedRemoteHooks(ctx, rid, domain, requested)
	if err != nil || len(allowed) == 0 {
		return nil, err
	}
	d.Webhooks = nil
	for _, wid := range allowed {
		d.Webhooks = append(d.Webhooks, id.Format(wid))
	}
	return &d, nil
}

// PublishRemote asks the instance hosting a mirrored announcement room to publish a message.
func (s *Service) PublishRemote(ctx context.Context, origin string, room *rooms.Room, actorID, msgID int64) error {
	user, err := s.users.GetByID(ctx, actorID)
	if err != nil || user == nil {
		return messages.ErrNotParticipant
	}
	_, ref, err := s.mirrorScope(ctx, room)
	if err != nil {
		return err
	}
	req := SpacePublishRequest{Room: ref, Message: s.messageRef(ctx, room.ID, msgID), User: s.FIDOf(user)}
	if _, err := s.client.Do(ctx, origin, http.MethodPost, "/spaces/crosspost", req, nil); err != nil {
		return messageOriginError(err, origin, "/spaces/crosspost")
	}
	return nil
}

// ---- handlers ----------------------------------------------------------------------------

func announcementFail(c fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, announcements.ErrNotAnnouncement):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "not_announcement"})
	case errors.Is(err, announcements.ErrNoAccess):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "unknown room"})
	}
	return spaceFail(c, err, nil)
}

// AnnouncementFollowed POST /announcements/follow.
func (h *Handler) AnnouncementFollowed(c fiber.Ctx) error {
	var body AnnouncementFollow
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if h.svc.announce == nil {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "announcements are not available here"})
	}
	sc, actor, err := h.hostedChannel(c, body.Room, body.User)
	if err != nil {
		return spaceFail(c, err, nil)
	}
	// The follower webhook is the requester's, so the person following must be one of its users.
	if !strings.EqualFold(actor.HomeDomain, RequesterDomain(c)) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "an instance may only follow for its own users"})
	}
	wid, err := id.Parse(body.Webhook)
	if err != nil || wid == 0 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid webhook"})
	}
	if err := h.svc.announce.RemoteFollow(c.Context(), RequesterDomain(c), actor, sc.room.ID, wid); err != nil {
		return announcementFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// AnnouncementUnfollowed POST /announcements/unfollow.
func (h *Handler) AnnouncementUnfollowed(c fiber.Ctx) error {
	var body AnnouncementUnfollow
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if h.svc.announce == nil || !h.svc.IsLocalServer(body.Room.OriginDomain) {
		return c.SendStatus(http.StatusNoContent)
	}
	rid, err1 := id.Parse(body.Room.OriginRoomID)
	wid, err2 := id.Parse(body.Webhook)
	if err1 != nil || err2 != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid ids"})
	}
	if err := h.svc.announce.RemoteUnfollow(c.Context(), RequesterDomain(c), rid, wid); err != nil {
		logger.Err("federation", err, map[string]any{"step": "unfollow", "peer": RequesterDomain(c)})
		return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	return c.SendStatus(http.StatusNoContent)
}

// AnnouncementDelivered POST /announcements/deliver - copies for this instance's followers of
// a room the requester hosts.
func (h *Handler) AnnouncementDelivered(c fiber.Ctx) error {
	var body AnnouncementDelivery
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	from := RequesterDomain(c)
	if h.svc.announce == nil {
		return c.SendStatus(http.StatusNoContent)
	}
	if !strings.EqualFold(body.Room.OriginDomain, from) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "an instance may only deliver its own announcements"})
	}
	ctx := c.Context()
	d := &announcements.Delivery{Op: body.Op, SpaceName: clampText(body.SpaceName, 100), RoomName: clampText(body.RoomName, spaces.MaxRoomNameRunes)}
	var err error
	if d.RoomID, err = id.Parse(body.Room.OriginRoomID); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room"})
	}
	d.SpaceID, _ = id.Parse(body.Space)
	d.MessageID, _ = id.Parse(body.Message)
	switch body.Op {
	case announcements.OpCreate, announcements.OpUpdate:
		if d.MessageID == 0 || len([]rune(body.Content)) > messages.MaxPlaintextRunes {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid message"})
		}
		d.Content = body.Content
		if len(body.Embeds) > 0 {
			embeds, err := h.svc.peerEmbeds(ctx, body.Embeds)
			if err != nil {
				return spaceFail(c, err, nil)
			}
			d.Embeds = embeds
		}
		d.Attachments = sanitizeAttachments(body.Attachments)
		if a := strings.TrimSpace(body.Icon); len(a) <= maxWebhookAvatarURL && (strings.HasPrefix(a, "https://") || (h.svc.fcfg.AllowInsecure && strings.HasPrefix(a, "http://"))) {
			d.Icon = a
		}
	case announcements.OpDelete:
		if d.MessageID == 0 {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid message"})
		}
	case announcements.OpGone:
	default:
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "unknown op"})
	}
	for _, raw := range body.Webhooks {
		if wid, err := id.Parse(raw); err == nil && wid != 0 {
			d.Webhooks = append(d.Webhooks, wid)
		}
		if len(d.Webhooks) >= 1000 {
			break
		}
	}
	h.svc.announce.Delivered(ctx, from, d)
	return c.SendStatus(http.StatusNoContent)
}

// SpaceCrosspost POST /spaces/crosspost - a mirror's member publishes a message of a hosted
// announcement room (the origin checks everything a local publish does).
func (h *Handler) SpaceCrosspost(c fiber.Ctx) error {
	var body SpacePublishRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if h.svc.announce == nil {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "announcements are not available here"})
	}
	sc, actor, err := h.hostedChannel(c, body.Room, body.User)
	if err != nil {
		return spaceFail(c, err, nil)
	}
	msgID := h.localMessageID(c, sc, body.Message)
	if msgID == 0 {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "message not found"})
	}
	// Not excluding the requester: the published flag reaches its copy with the edit relay.
	if _, err := h.svc.announce.Publish(c.Context(), actor, sc.room.ID, msgID); err != nil {
		var rate *announcements.PublishRateError
		if errors.As(err, &rate) {
			return c.Status(http.StatusTooManyRequests).JSON(fiber.Map{"error": err.Error(), "code": "publish_rate_limited"})
		}
		if errors.Is(err, messages.ErrNotPublishable) {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "not_publishable"})
		}
		var pe *webhooks.PermissionError
		if errors.As(err, &pe) {
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "missing_permissions", "permission": pe.Permission})
		}
		return announcementFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}
