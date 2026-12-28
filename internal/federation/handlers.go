package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/devices"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/relationships"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Handler serves the inbound side of /federation/v1 (every route except /instance sits
// behind Service.RequireInstance).
type Handler struct {
	svc *Service
	// keyGate decides whether a peer's user may learn a local user's device keys or claim
	// their one-time keys: the same rule the client-facing key endpoints apply (a shared
	// room, or friends who do not block each other). Nil admits nobody but the user
	// themselves - routes wire the real checker in.
	keyGate devices.RelationshipChecker
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// WithKeyGate sets the reachability check for inbound key queries and claims.
func (h *Handler) WithKeyGate(g devices.RelationshipChecker) *Handler {
	h.keyGate = g
	return h
}

// keyRequester resolves the user a peer says is asking for keys. They must be one of the
// peer's own and already known here: a shadow row exists for anyone who shares a room with
// a local user, and nobody else has a legitimate reason to ask. Writes the refusal itself.
func (h *Handler) keyRequester(c fiber.Ctx, fid string) (int64, bool) {
	requester := RequesterDomain(c)
	if fid == "" {
		logger.Warn("federation", "%s asked for keys without naming the requesting user (the peer needs upgrading); refused", requester)
		_ = c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "requester required"})
		return 0, false
	}
	if _, domain, err := ParseFID(fid); err != nil || domain != requester {
		_ = c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "requester must belong to the requesting instance"})
		return 0, false
	}
	uid, err := h.svc.ResolveLocalID(c.Context(), fid)
	if err != nil {
		_ = c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "requester is not known here"})
		return 0, false
	}
	return uid, true
}

// reachableLocal keeps the requested users this instance hosts whom requesterID may
// exchange keys with. A user's own devices are always theirs to see.
func (h *Handler) reachableLocal(ctx context.Context, requesterID int64, fids []string) (map[string]struct{}, error) {
	admitted := make([]bool, len(fids))
	if err := devices.Concurrently(len(fids), func(i int) error {
		_, domain, err := ParseFID(fids[i])
		if err != nil || !h.svc.IsLocalServer(domain) {
			return nil
		}
		targetID, err := h.svc.ResolveLocalID(ctx, fids[i])
		if err != nil {
			return nil
		}
		if targetID == requesterID {
			admitted[i] = true
			return nil
		}
		if h.keyGate == nil {
			return nil
		}
		ok, err := h.keyGate.CanExchangeKeys(ctx, requesterID, targetID)
		admitted[i] = ok && err == nil
		return err
	}); err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(fids))
	for i, fid := range fids {
		if admitted[i] {
			out[fid] = struct{}{}
		}
	}
	return out, nil
}

func fail(c fiber.Ctx, err error, fields map[string]any) error {
	switch {
	case errors.Is(err, ErrRemoteUserNotFound), errors.Is(err, rooms.ErrRoomNotFound), errors.Is(err, messages.ErrMessageNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, ErrPeerNotAllowed), errors.Is(err, errBotBlocked):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, ErrInvalidFID), errors.Is(err, ErrInvalidHandle), errors.Is(err, ErrPayloadTooLarge),
		errors.Is(err, messages.ErrContentTooLong), errors.Is(err, messages.ErrInvalidInput), errors.Is(err, messages.ErrInvalidEmbed),
		errors.Is(err, devices.ErrInvalidInput):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}
	logger.Err("federation", err, fields)
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// Caps on what a peer may hand us in one payload. A peer is trusted to speak for its
// own users, not to size our rows.
const (
	maxAnnouncedParticipants = rooms.MaxGroupParticipants
	maxRelayedAttachments    = messages.MaxAttachmentsPerMessage
)

// ErrPayloadTooLarge is returned for inbound federation payloads over the caps.
var ErrPayloadTooLarge = errors.New("federation payload exceeds limits")

// sanitizeAttachments keeps only attachments with an http(s) URL - anything else would be
// handed to every client in the room as an <img>/<a> target.
func sanitizeAttachments(in []messages.Attachment) []messages.Attachment {
	out := make([]messages.Attachment, 0, len(in))
	for _, a := range in {
		if len(out) >= maxRelayedAttachments {
			break
		}
		u := strings.TrimSpace(a.URL)
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			continue
		}
		a.URL = u
		out = append(out, a)
	}
	return out
}

// Instance serves the instance document (also mounted at /.well-known/strafe).
func (h *Handler) Instance(c fiber.Ctx) error {
	return c.JSON(h.svc.Info())
}

// LookupUser GET /users/lookup?username= - a local user's profile.
func (h *Handler) LookupUser(c fiber.Ctx) error {
	username := c.Query("username")
	if username == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "username required"})
	}
	u, err := h.svc.users.GetByUsername(c.Context(), username)
	if err != nil {
		return fail(c, err, nil)
	}
	if u == nil || u.IsRemote() {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "user not found"})
	}
	h.svc.meetPeer(c.Context(), RequesterDomain(c))
	return c.JSON(h.svc.ProfileOf(u))
}

// GetUser GET /users/:id - a local user's profile by id.
func (h *Handler) GetUser(c fiber.Ctx) error {
	uid, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid user id"})
	}
	u, err := h.svc.users.GetByID(c.Context(), uid)
	if err != nil {
		return fail(c, err, nil)
	}
	if u == nil || u.IsRemote() {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "user not found"})
	}
	h.svc.meetPeer(c.Context(), RequesterDomain(c))
	return c.JSON(h.svc.ProfileOf(u))
}

// UserUpdated POST /users/update - refresh a shadow and tell local rooms.
func (h *Handler) UserUpdated(c fiber.Ctx) error {
	var body ProfileUpdate
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	u, err := h.svc.EnsureShadow(c.Context(), requester, body.User)
	if err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	if h.svc.redis != nil {
		payload := map[string]interface{}{
			"user_id":      id.Format(u.ID),
			"avatar":       u.Avatar,
			"banner":       u.Banner,
			"display_name": u.DisplayName,
			"username":     u.Username,
			"bio":          u.Bio,
			"about_me":     u.AboutMe,
			"accent_color": u.AccentColor,
			"pronouns":     u.Pronouns,
			"public_flags": auth.PublicFlags(u),
			"bot":          u.Bot,
		}
		if len(u.Relationships) > 0 {
			stargate.PublishToUsers(c.Context(), h.svc.redis, u.Relationships, "USER_UPDATE", payload, h.svc.cfg.Stargate.Region)
		}
		rows, _ := h.svc.roomRepo.ListByUser(c.Context(), u.ID)
		// Each room's copy names its space: the rooms are read in one go, and one the read
		// misses still gets its copy, scoped to the room alone.
		roomIDs := make([]int64, 0, len(rows))
		for _, row := range rows {
			roomIDs = append(roomIDs, row.RoomID)
		}
		spaceOf := make(map[int64]*int64, len(roomIDs))
		if len(roomIDs) > 0 {
			if list, err := h.svc.roomRepo.GetByIDs(c.Context(), roomIDs); err == nil {
				for _, r := range list {
					if r != nil {
						spaceOf[r.ID] = r.SpaceID
					}
				}
			}
		}
		for _, rid := range roomIDs {
			stargate.PublishToRoom(c.Context(), h.svc.redis, stargate.InRoom(spaceOf[rid], rid), "USER_UPDATE", payload, h.svc.cfg.Stargate.Region)
		}
		// Spaces they are in here (members of a mirrored space, or remote members of one
		// hosted here) see the change in the member list too.
		for _, spaceID := range u.Spaces {
			stargate.PublishToSpaceChannel(c.Context(), h.svc.redis, stargate.InSpace(spaceID), "USER_UPDATE", payload, h.svc.cfg.Stargate.Region)
		}
	}
	return c.SendStatus(http.StatusNoContent)
}

// roomScope is a federated room as this instance holds it: the mapping, the room row,
// its participants (PMs and groups) or its space (channels), and who the requesting
// instance is to it.
type roomScope struct {
	mapping      *RoomMapping
	room         *rooms.Room
	participants []int64
	spaceID      int64
	// fromOrigin: the requesting instance is the room's origin. hostedHere: this one is.
	fromOrigin bool
	hostedHere bool
}

// roomScope loads what a mapping points at.
func (s *Service) roomScope(ctx context.Context, m *RoomMapping) (*roomScope, error) {
	room, err := s.roomRepo.GetByID(ctx, m.RoomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, rooms.ErrRoomNotFound
	}
	sc := &roomScope{mapping: m, room: room, hostedHere: s.IsLocalServer(m.OriginDomain)}
	if room.SpaceID != nil {
		sc.spaceID = *room.SpaceID
		return sc, nil
	}
	if sc.participants, err = s.roomRepo.GetParticipants(ctx, m.RoomID); err != nil {
		return nil, err
	}
	return sc, nil
}

// inRoom reports whether a local user id may act in the room: a participant, or a
// member of the channel's space.
func (s *Service) inRoom(ctx context.Context, sc *roomScope, uid int64) bool {
	if sc.spaceID != 0 {
		ok, _ := s.spaceSvc.IsMember(ctx, sc.spaceID, uid)
		return ok
	}
	for _, pid := range sc.participants {
		if pid == uid {
			return true
		}
	}
	return false
}

// roomParticipants is who a new message in the room fans out to.
func (s *Service) roomParticipants(ctx context.Context, sc *roomScope) []int64 {
	if sc.spaceID == 0 {
		return sc.participants
	}
	ids, _ := s.spaceSvc.ListSpaceMemberUserIDs(ctx, sc.spaceID)
	return ids
}

// roomFor resolves a RoomRef to the local room and checks the requesting instance is
// entitled to act on it: for a PM or group, it created the room or one of its users is
// a participant; for a space channel, it is the space's origin, or this instance is and
// the requester mirrors the space.
func (h *Handler) roomFor(c fiber.Ctx, ref RoomRef) (*roomScope, error) {
	originRoomID, err := id.Parse(ref.OriginRoomID)
	if err != nil {
		return nil, ErrInvalidFID
	}
	ctx := c.Context()
	var m *RoomMapping
	if h.svc.IsLocalServer(ref.OriginDomain) {
		// A room hosted here is its own origin; its mapping is registered on first use
		// (a mirror may ask about a channel before anything was ever relayed from it).
		if room, err := h.svc.roomRepo.GetByID(ctx, originRoomID); err != nil {
			return nil, err
		} else if room == nil {
			return nil, rooms.ErrRoomNotFound
		}
		if _, err := h.svc.roomRef(ctx, originRoomID); err != nil {
			return nil, err
		}
		m = &RoomMapping{RoomID: originRoomID, OriginDomain: h.svc.fcfg.Domain, OriginRoomID: originRoomID}
	} else {
		var err error
		if m, err = h.svc.repo.GetRoomByOrigin(ctx, ref.OriginDomain, originRoomID); err != nil {
			return nil, err
		}
		if m == nil {
			return nil, rooms.ErrRoomNotFound
		}
	}
	sc, err := h.svc.roomScope(ctx, m)
	if err != nil {
		return nil, err
	}
	requester := RequesterDomain(c)
	sc.fromOrigin = ref.OriginDomain == requester
	if sc.fromOrigin {
		return sc, nil
	}
	if sc.spaceID != 0 {
		if !sc.hostedHere {
			return nil, ErrPeerNotAllowed // a mirror takes a channel's events from its origin only
		}
		ok, err := h.svc.repo.IsSpacePeer(ctx, sc.spaceID, requester)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrPeerNotAllowed
		}
		return sc, nil
	}
	byDomain, _, err := h.svc.remotePeers(ctx, sc.participants)
	if err != nil {
		return nil, err
	}
	if _, ok := byDomain[requester]; !ok {
		return nil, ErrPeerNotAllowed
	}
	return sc, nil
}

// senderAllowed: who may be named as the acting user in a relayed event. In a PM the
// requester speaks for its own users only; in a space channel the origin relays what
// any member did, so the requester must be the origin.
func (h *Handler) senderAllowed(c fiber.Ctx, sc *roomScope, fid string) bool {
	_, domain, err := ParseFID(fid)
	if err != nil {
		return false
	}
	if sc.spaceID != 0 {
		return sc.fromOrigin
	}
	return domain == RequesterDomain(c)
}

// messageFromEvent turns a message on the wire into this instance's ids without storing it,
// whether it is news or history. from is the instance vouching for the profiles in it. Who
// may be its sender is applyMessageEvent's question: a history page, a pin list or a search
// hit keeps the messages of people who have since left.
func (s *Service) messageFromEvent(ctx context.Context, from string, sc *roomScope, ev MessageEvent) (*messages.Message, error) {
	return s.readMessage(ctx, from, sc, ev, ev.Flags&messages.FlagAnswer != 0 && sc.spaceID != 0 && sc.mapping != nil && from == sc.mapping.OriginDomain)
}

// readMessage is messageFromEvent. answer: from may say that it is a bot's answer to an
// interaction, which an end-to-end encrypted room keeps in the clear (messages/answer.go).
func (s *Service) readMessage(ctx context.Context, from string, sc *roomScope, ev MessageEvent, answer bool) (*messages.Message, error) {
	answer = answer && ev.Sender != nil && ev.Webhook == nil && ev.Masquerade == nil && ev.SystemType == ""
	originMsgID, err := id.Parse(ev.Message.OriginMessageID)
	if err != nil {
		return nil, ErrInvalidFID
	}
	// Length before translation: textFromWire resolves each mention's profile, possibly a
	// signed request to a third instance, and must not run on a body about to be refused.
	if utf8.RuneCountInString(ev.Plaintext) > messages.MaxPlaintextRunes || len(ev.Ciphertext) > messages.MaxCiphertextBytes {
		return nil, messages.ErrContentTooLong
	}
	if err := messages.ValidateFederatedBody(sc.room, ev.Plaintext, ev.Ciphertext, ev.SystemType, answer); err != nil {
		return nil, err
	}
	// The emoji the text uses are recorded before the text is read anywhere, so the first
	// render can already resolve them; mentions come in as <@FID> and leave as local ids.
	s.recordEmojiRefs(ctx, ev.Emojis)
	msg := &messages.Message{
		RoomID:          sc.room.ID,
		Ciphertext:      ev.Ciphertext,
		Plaintext:       s.textFromWire(ctx, ev.Plaintext),
		MentionEveryone: ev.MentionEveryone,
		SystemType:      ev.SystemType,
		SystemPayload:   s.systemPayloadFromWire(ctx, ev.SystemPayload),
		CreatedAt:       ev.CreatedAt.UTC(),
		UpdatedAt:       ev.UpdatedAt.UTC(),
	}
	if ev.PinnedAt != nil && !ev.PinnedAt.IsZero() {
		at := ev.PinnedAt.UTC()
		msg.PinnedAt = &at
		if ev.PinnedBy != "" {
			if uid, err := s.ResolveLocalID(ctx, ev.PinnedBy); err == nil {
				msg.PinnedBy = uid
			}
		}
	}
	// A channel keeps the origin's message ids everywhere (every message in it comes
	// from the origin), so replies, reactions and order agree without a lookup; a PM
	// gets a local id like before.
	if sc.spaceID != 0 {
		msg.ID = originMsgID
	} else {
		msg.ID = id.Next()
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}
	if msg.UpdatedAt.IsZero() {
		msg.UpdatedAt = msg.CreatedAt
	}
	var sender *auth.User
	if ev.Sender != nil {
		sender, err = s.resolveSender(ctx, *ev.Sender, from)
		if err != nil {
			return nil, err
		}
		msg.SenderID = sender.ID
		answer = answer && sender.Bot
		if ev.Masquerade != nil && ev.Masquerade.Kind == messages.MasqueradeBridge && ev.SystemType == "" {
			// A bot relaying a bridged person: kept as the person only when the origin says so.
			s.bridgeFromEvent(ctx, from, sc, ev, msg)
		}
	} else if ev.Webhook != nil && ev.SystemType == "" {
		if err := s.webhookFromEvent(ctx, from, sc, ev, msg); err != nil {
			return nil, err
		}
	} else if ev.SystemType == "" {
		return nil, messages.ErrInvalidInput
	}
	if ev.SenderDeviceID != "" {
		if did, err := id.Parse(ev.SenderDeviceID); err == nil {
			msg.SenderDeviceID = did
		}
	}
	if ev.ReplyTo != nil {
		if rid := s.localMessageID(ctx, sc, *ev.ReplyTo); rid != 0 {
			msg.ReplyToID = &rid
		}
	}
	msg.Mentions = s.mentionsFromWire(ctx, ev.Mentions)
	msg.MentionRoles = roleIDsFromWire(ev.MentionRoles)
	if sender != nil && ev.SystemType == "" && s.botBlocked(ctx, sender) {
		// History keeps its place, so a page is as long as the origin said; what it says does not
		// come in. News of it is refused by the callers.
		return &messages.Message{
			ID: msg.ID, RoomID: msg.RoomID, SenderID: msg.SenderID, CreatedAt: msg.CreatedAt, UpdatedAt: msg.UpdatedAt,
			Flags: messages.FlagWithheld,
		}, nil
	}
	msg.SetAttachments(sanitizeAttachments(ev.Attachments))
	// Flags, the reference and a forward's snapshot. A published copy's mark is the origin's
	// to give (its follower webhook posted it); a forward needs a snapshot to be one.
	msg.Flags = messages.CleanFlags(ev.Flags) &^ (messages.FlagHasSnapshot | messages.FlagAnswer)
	if ev.SystemType == "" {
		msg.SetReference(s.referenceFromWire(ctx, ev.Reference))
		if snap := s.snapshotFromWire(ctx, ev.Snapshot); snap != nil && ev.Ciphertext == "" {
			msg.Flags |= messages.FlagHasSnapshot
			msg.SetSnapshot(snap)
		}
	}
	// History is held to this as news is: a page is served, and kept, as it comes out of here.
	if ev.SystemType == "" {
		msg.SetInteraction(s.relayedInteraction(ctx, from, sc, sender, ev.Interaction))
		if msg.Flags &^= messages.FlagAnswer; answer {
			msg.Flags |= messages.FlagAnswer
		}
		clear := answer || !messages.Encrypted(sc.room)
		msg.SetEmbeds(s.acceptEmbeds(ctx, sc.room, clear, sender, msg.IsWebhookMessage(), ev.Ciphertext, ev.Embeds))
		if !msg.IsWebhookMessage() {
			msg.SetComponents(s.acceptComponents(sc.room, clear, sender, ev.Ciphertext, ev.Components))
		}
	}
	if err := messages.ValidateFederatedMessage(sc.room, msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// applyMessageEvent stores a relayed message (idempotent on its origin id) with the
// bookkeeping a new message gets, and returns the local row.
func (s *Service) applyMessageEvent(ctx context.Context, from string, sc *roomScope, ev MessageEvent) (*messages.Message, error) {
	k, err := relayMessageKey(sc, from, ev.Message)
	if err != nil {
		return nil, err
	}
	// A replay of an already deleted message is complete, even if its sender's
	// profile is now gone. Do not fetch profiles or record emoji references for it.
	if err := s.checkMessageDeletion(ctx, k); err != nil {
		return nil, err
	}
	msg, err := s.messageFromEvent(ctx, from, sc, ev)
	if err != nil {
		return nil, err
	}
	if msg.Flags&messages.FlagWithheld != 0 {
		return nil, errBotBlocked
	}
	// Translate profiles before taking the bounded write lease; that work can involve
	// another instance. Everything that stores, publishes or removes the copy below
	// is serialized with late history and delete relays on all API replicas.
	ctx, release, err := s.repo.beginMessageWrite(ctx, k)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.checkMessageDeletion(ctx, k); err != nil {
		return nil, err
	}
	mapping, err := s.repo.GetMessageByOrigin(ctx, k.domain, k.originID)
	if err != nil {
		return nil, err
	}
	if mapping != nil {
		if mapping.RoomID != k.roomID {
			return nil, ErrInvalidFID
		}
		msg.ID = mapping.MessageID
	}
	// A channel uses the origin's id directly, even if an old best-effort
	// mapping write failed. A legacy soft-delete still wins over replay.
	if mapping != nil || sc.spaceID != 0 {
		existing, err := s.msgRepo.GetByID(ctx, k.roomID, msg.ID)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			if existing.DeletedAt != nil && !existing.DeletedAt.IsZero() {
				return nil, messages.ErrMessageNotFound
			}
			if mapping == nil {
				if err := s.repo.PutMessageMapping(ctx, k.mapping(msg.ID)); err != nil {
					return nil, err
				}
			}
			return existing, nil
		}
	}
	// News has to come from someone in the room, unlike history: a peer may not invent a sender.
	// A webhook is not a member; that it came from the space's origin was checked already.
	if msg.SenderID != 0 && !msg.IsWebhookMessage() && !s.inRoom(ctx, sc, msg.SenderID) {
		return nil, errNotInRoom
	}
	if mapping == nil {
		// Record a PM's allocated local id before inserting its content. A retry or
		// delete after a crash must still find the very same local message.
		if err := s.repo.PutMessageMapping(ctx, k.mapping(msg.ID)); err != nil {
			return nil, err
		}
	}
	if err := s.msgSvc.CreateFederated(ctx, sc.room.ID, s.roomParticipants(ctx, sc), msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// localMessageID maps a message reference to this instance's id for it (0 if unknown). A
// channel keeps the origin's message ids on every instance (see messageFromEvent), so there
// the reference is the answer, whether or not the message is stored here yet: the reply that
// reaches a mirror before its parent, a pin on something older than the mirror.
func (s *Service) localMessageID(ctx context.Context, sc *roomScope, ref MessageRef) int64 {
	originID, err := id.Parse(ref.OriginMessageID)
	if err != nil {
		return 0
	}
	if sc.spaceID != 0 || s.IsLocalServer(ref.OriginDomain) {
		return originID
	}
	if m, err := s.repo.GetMessageByOrigin(ctx, ref.OriginDomain, originID); err == nil && m != nil && m.RoomID == sc.room.ID {
		return m.MessageID
	}
	return 0
}

// RoomCreate POST /rooms - mirror a room the requesting instance created.
func (h *Handler) RoomCreate(c fiber.Ctx) error {
	var body RoomAnnounce
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	if body.Room.OriginDomain != requester {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "an instance may only announce rooms it created"})
	}
	if body.Type != rooms.TypePM && body.Type != rooms.TypeGroupPM {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "only PM and group rooms federate"})
	}
	if len(body.Participants) > maxAnnouncedParticipants || utf8.RuneCountInString(body.Name) > rooms.MaxRoomNameRunes {
		return fail(c, ErrPayloadTooLarge, nil)
	}
	originRoomID, err := id.Parse(body.Room.OriginRoomID)
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid origin_room_id"})
	}
	ctx := c.Context()
	if existing, err := h.svc.repo.GetRoomByOrigin(ctx, requester, originRoomID); err == nil && existing != nil {
		return c.JSON(RoomAnnounceReply{RoomID: id.Format(existing.RoomID)})
	}
	var ids []int64
	seen := map[int64]struct{}{}
	local := map[int64]bool{}
	anyLocal := false
	creatorID := int64(0)
	remoteActor := int64(0)
	for _, p := range body.Participants {
		u, err := h.svc.resolveProfile(ctx, p, requester)
		if err != nil {
			logger.Err("federation", err, map[string]any{"peer": requester, "fid": p.FID})
			continue
		}
		if _, dup := seen[u.ID]; dup {
			continue
		}
		if u.Bot {
			// Never in a group, and a PM with one is opened through /rooms/bot_pm.
			if body.Type == rooms.TypePM {
				return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": errBotPMRoute.Error()})
			}
			continue
		}
		seen[u.ID] = struct{}{}
		ids = append(ids, u.ID)
		local[u.ID] = !u.IsRemote()
		if !u.IsRemote() {
			anyLocal = true
		} else if remoteActor == 0 {
			remoteActor = u.ID
		}
		if body.Creator != "" && p.FID == body.Creator {
			creatorID = u.ID
		}
	}
	if !anyLocal {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "no participants on this instance"})
	}
	// The gate a local account passes to start a conversation applies to a peer's user as
	// well: never across a block, and under PM_POLICY=shared only with friends or people
	// sharing a space. Blocks are never announced to peers (FEDERATION.md), so the receiving
	// instance is the one place they can hold. The actor is the room's creator, failing
	// that the announcing side's user.
	actor := creatorID
	if actor == 0 {
		actor = remoteActor
	}
	kept := ids[:0]
	hasLocal := false
	for _, uid := range ids {
		if local[uid] && actor != 0 && uid != actor {
			if err := h.svc.roomSvc.PMAllowed(ctx, actor, uid); err != nil {
				logger.Info("federation", "room announce from %s: user %d not reachable by %d (%v)", requester, uid, actor, err)
				continue
			}
		}
		kept = append(kept, uid)
		if local[uid] {
			hasLocal = true
		}
	}
	ids = kept
	if !hasLocal {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": rooms.ErrBlocked.Error()})
	}
	if body.Type == rooms.TypePM && len(ids) != 2 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "a PM needs exactly two participants"})
	}
	// Encryption is a group's setting. A PM between two people always has it, whatever is said.
	e2ee := body.E2EEEnabled || body.Type == rooms.TypePM
	room := &rooms.Room{
		ID:          id.Next(),
		Type:        body.Type,
		Name:        body.Name,
		CreatorID:   creatorID,
		E2EEEnabled: &e2ee,
	}
	fed := &rooms.Federation{OriginDomain: requester, OriginID: body.Room.OriginRoomID}
	if err := h.svc.repo.PutRoomMapping(ctx, &RoomMapping{RoomID: room.ID, OriginDomain: requester, OriginRoomID: originRoomID}); err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	if _, err := h.svc.roomSvc.CreateMirror(ctx, room, ids, fed); err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	return c.Status(http.StatusCreated).JSON(RoomAnnounceReply{RoomID: id.Format(room.ID)})
}

// RoomParticipants PUT /rooms/participants - reconcile the member set.
func (h *Handler) RoomParticipants(c fiber.Ctx) error {
	var body ParticipantsUpdate
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if len(body.Participants) > maxAnnouncedParticipants {
		return fail(c, ErrPayloadTooLarge, nil)
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	if sc.spaceID != 0 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "a space channel has no participant list"})
	}
	// Only a group's creator may add or remove participants, and the creator lives on the
	// room's origin: that is the one instance entitled to relay a membership change. Any
	// participant's instance may relay what its users say; none may rewrite who is there.
	if !sc.fromOrigin {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "only the room's origin may change its participants"})
	}
	m := sc.mapping
	requester := RequesterDomain(c)
	ctx := c.Context()
	current := make(map[int64]struct{}, len(sc.participants))
	for _, pid := range sc.participants {
		current[pid] = struct{}{}
	}
	actor := sc.room.CreatorID
	var target []int64
	seen := map[int64]struct{}{}
	for _, p := range body.Participants {
		u, err := h.svc.resolveProfile(ctx, p, requester)
		if err != nil {
			logger.Err("federation", err, map[string]any{"peer": requester, "fid": p.FID})
			continue
		}
		if _, dup := seen[u.ID]; dup {
			continue
		}
		seen[u.ID] = struct{}{}
		if _, already := current[u.ID]; !already && u.Bot {
			continue // bots are never in group PMs
		}
		// Someone newly added who lives here goes through the same gate a local add does
		// (blocks, PM_POLICY) - see RoomCreate.
		if _, already := current[u.ID]; !already && !u.IsRemote() && actor != 0 && u.ID != actor {
			if err := h.svc.roomSvc.PMAllowed(ctx, actor, u.ID); err != nil {
				logger.Info("federation", "participant update from %s: user %d not reachable by %d (%v)", requester, u.ID, actor, err)
				continue
			}
		}
		target = append(target, u.ID)
	}
	if len(target) == 0 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "empty participant set"})
	}
	updated, err := h.svc.roomSvc.ApplyParticipants(ctx, m.RoomID, target)
	if err != nil {
		return fail(c, err, map[string]any{"room_id": m.RoomID})
	}
	if updated != nil {
		h.svc.clearFormerPMPresence(ctx, &updated.Room, sc.participants, updated.ParticipantIDs)
	}
	return c.SendStatus(http.StatusNoContent)
}

// RoomPatch PATCH /rooms - name / E2EE changes.
func (h *Handler) RoomPatch(c fiber.Ctx) error {
	var body RoomPatch
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if body.Name != nil && utf8.RuneCountInString(*body.Name) > rooms.MaxRoomNameRunes {
		return fail(c, ErrPayloadTooLarge, nil)
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	if sc.spaceID != 0 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "space channels change through /spaces/rooms"})
	}
	if !sc.fromOrigin {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "only the room's origin may change it"})
	}
	if body.E2EEEnabled != nil && sc.room.Type != rooms.TypeGroupPM {
		// Encryption is a group setting its creator may turn off; a 1:1 PM is encrypted for
		// life, and nothing on the wire changes that.
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "end-to-end encryption cannot be changed on this room"})
	}
	if _, err := h.svc.roomSvc.ApplyRoomPatch(c.Context(), sc.room.ID, body.Name, body.E2EEEnabled); err != nil {
		return fail(c, err, map[string]any{"room_id": sc.room.ID})
	}
	return c.SendStatus(http.StatusNoContent)
}

// RoomTyping POST /rooms/typing.
func (h *Handler) RoomTyping(c fiber.Ctx) error {
	var body TypingEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	ctx := c.Context()
	requester := RequesterDomain(c)
	// In a channel hosted here a mirror sends its own members' typing; in a channel
	// hosted elsewhere the origin passes everyone's on.
	if _, domain, err := ParseFID(body.User); err != nil || (domain != requester && !(sc.spaceID != 0 && sc.fromOrigin)) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": errForeignUser.Error()})
	}
	uid, err := h.svc.ResolveLocalID(ctx, body.User)
	if err != nil {
		return fail(c, err, nil)
	}
	hosted := sc.spaceID != 0 && sc.hostedHere
	var allowed bool
	if hosted {
		// A channel hosted here judges the typer as it judges a local one, by View: being in
		// the space does not put someone in a private room.
		if allowed, err = h.svc.roomSvc.CanAccess(ctx, uid, sc.room.ID); err != nil && !errors.Is(err, spaces.ErrNotMember) {
			return fail(c, err, map[string]any{"room_id": sc.room.ID})
		}
	} else {
		allowed = h.svc.inRoom(ctx, sc, uid)
	}
	if !allowed {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": errNotInRoom.Error()})
	}
	h.svc.roomSvc.PublishTypingFrom(ctx, sc.room.ID, uid)
	if hosted {
		// The origin tells the other mirrors (the sender's own instance already knows).
		h.svc.fanOut(WithExcludedPeer(ctx, requester), h.svc.channelPeers(ctx, sc.spaceID, sc.room.ID), http.MethodPost, "/rooms/typing", body)
	}
	return c.SendStatus(http.StatusNoContent)
}

// MessageCreate POST /rooms/messages.
func (h *Handler) MessageCreate(c fiber.Ctx) error {
	var body MessageEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	if body.Message.OriginDomain != requester {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "an instance may only relay its own messages"})
	}
	if _, err := id.Parse(body.Message.OriginMessageID); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid origin_message_id"})
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	if sc.spaceID != 0 && !sc.fromOrigin {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "a channel's messages come from its origin"})
	}
	if body.Sender != nil && !h.senderAllowed(c, sc, body.Sender.FID) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "sender must belong to the requesting instance"})
	}
	msg, err := h.svc.applyMessageEvent(c.Context(), requester, sc, body)
	switch {
	case err == nil:
		return c.Status(http.StatusCreated).JSON(fiber.Map{"message_id": id.Format(msg.ID)})
	case errors.Is(err, messages.ErrMessageNotFound):
		return c.SendStatus(http.StatusNoContent) // a delayed delivery of a deleted message
	case errors.Is(err, errNotInRoom):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "sender is not in this room"})
	case errors.Is(err, messages.ErrInvalidInput):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid message for this room"})
	}
	return fail(c, err, map[string]any{"room_id": sc.room.ID})
}

// localMessageID maps a message reference to this instance's id for it (0 if unknown).
func (h *Handler) localMessageID(c fiber.Ctx, sc *roomScope, ref MessageRef) int64 {
	return h.svc.localMessageID(c.Context(), sc, ref)
}

// MessageEdit PATCH /rooms/messages.
func (h *Handler) MessageEdit(c fiber.Ctx) error {
	var body MessageEdit
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if body.Message.OriginDomain != RequesterDomain(c) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "an instance may only edit its own messages"})
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	if sc.spaceID != 0 && !sc.fromOrigin {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "a channel's messages come from its origin"})
	}
	msgID := h.localMessageID(c, sc, body.Message)
	if msgID == 0 {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "message not found"})
	}
	clear := !messages.Encrypted(sc.room)
	if !clear && body.Ciphertext == "" {
		m, err := h.svc.msgRepo.GetByID(c.Context(), sc.room.ID, msgID)
		if err != nil {
			return fail(c, err, map[string]any{"room_id": sc.room.ID, "message_id": msgID})
		}
		clear = h.svc.msgSvc.ClearEdit(c.Context(), sc.room, m)
	}
	// Flag-only relays carry no edit to the body.
	if body.Ciphertext != "" || body.Plaintext != "" || body.Embeds != nil || body.Components != nil {
		if err := messages.ValidateFederatedBody(sc.room, body.Plaintext, body.Ciphertext, "", clear); err != nil {
			return fail(c, err, nil)
		}
	}
	if m, err := h.svc.msgRepo.GetByID(c.Context(), sc.room.ID, msgID); err == nil && m != nil && !m.IsWebhookMessage() && m.SenderID != 0 {
		if u, err := h.svc.users.GetByID(c.Context(), m.SenderID); err == nil && h.svc.botBlocked(c.Context(), u) {
			return fail(c, errBotBlocked, nil)
		}
	}
	h.svc.recordEmojiRefs(c.Context(), body.Emojis)
	// The edit carries the message's whole list; one from before embeds carries none, and
	// leaves the copy's alone.
	var embeds *[]messages.Embed
	if body.Embeds != nil && body.Ciphertext == "" {
		var sender *auth.User
		webhook := false
		if len(*body.Embeds) > 0 {
			if m, err := h.svc.msgRepo.GetByID(c.Context(), sc.room.ID, msgID); err == nil && m != nil && m.SenderID != 0 {
				// A webhook's message (its sender is the webhook): the edit is the origin's, as
				// a channel's edits always are (checked above).
				if webhook = m.IsWebhookMessage(); !webhook {
					sender, _ = h.svc.users.GetByID(c.Context(), m.SenderID)
				}
			}
		}
		list := h.svc.acceptEmbeds(c.Context(), sc.room, clear, sender, webhook, body.Ciphertext, *body.Embeds)
		embeds = &list
	}
	var components *[]messages.Component
	if body.Components != nil && body.Ciphertext == "" {
		var sender *auth.User
		if len(*body.Components) > 0 {
			if m, err := h.svc.msgRepo.GetByID(c.Context(), sc.room.ID, msgID); err == nil && m != nil && m.SenderID != 0 && !m.IsWebhookMessage() {
				sender, _ = h.svc.users.GetByID(c.Context(), m.SenderID)
			}
		}
		list := h.svc.acceptComponents(sc.room, clear, sender, body.Ciphertext, *body.Components)
		components = &list
	}
	if body.Ciphertext != "" || body.Plaintext != "" || embeds != nil || components != nil {
		var mentions *messages.Mentioned
		if body.Mentions != nil {
			mentions = &messages.Mentioned{
				Users: h.svc.mentionsFromWire(c.Context(), *body.Mentions), Roles: roleIDsFromWire(body.MentionRoles),
				Everyone: body.MentionEveryone, Here: body.Flags != nil && *body.Flags&messages.FlagMentionHere != 0,
			}
		}
		if _, err := h.svc.msgSvc.EditFederated(c.Context(), sc.room.ID, msgID, body.Ciphertext, h.svc.textFromWire(c.Context(), body.Plaintext), embeds, components, mentions); err != nil {
			return fail(c, err, map[string]any{"room_id": sc.room.ID, "message_id": msgID})
		}
	}
	if body.Flags != nil {
		// Only what a message's origin may change about it: whether it was published.
		if m, err := h.svc.msgRepo.GetByID(c.Context(), sc.room.ID, msgID); err == nil && m != nil {
			flags := (m.Flags &^ messages.FlagPublished) | (*body.Flags & messages.FlagPublished)
			_ = h.svc.msgSvc.SetFlagsFederated(c.Context(), sc.room.ID, msgID, flags)
		}
	}
	return c.SendStatus(http.StatusNoContent)
}

// MessageDelete POST /rooms/messages/delete.
func (h *Handler) MessageDelete(c fiber.Ctx) error {
	var body MessageDelete
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if body.Message.OriginDomain != RequesterDomain(c) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "an instance may only delete its own messages"})
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	if sc.spaceID != 0 && !sc.fromOrigin {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "a channel's messages come from its origin"})
	}
	k, err := relayMessageKey(sc, RequesterDomain(c), body.Message)
	if err != nil {
		return fail(c, err, nil)
	}
	if err := h.svc.deleteMessageCopy(c.Context(), sc, k); err != nil {
		return fail(c, err, map[string]any{"room_id": sc.room.ID})
	}
	return c.SendStatus(http.StatusNoContent)
}

// KeysQuery POST /keys/query - device keys of this instance's users.
func (h *Handler) KeysQuery(c fiber.Ctx) error {
	var body KeysQuery
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requesterID, ok := h.keyRequester(c, body.Requester)
	if !ok {
		return nil
	}
	fids := make([]string, 0, len(body.DeviceKeys))
	for fid := range body.DeviceKeys {
		fids = append(fids, fid)
	}
	admitted, err := h.reachableLocal(c.Context(), requesterID, fids)
	if err != nil {
		return fail(c, err, nil)
	}
	local := map[string][]string{}
	for fid := range admitted {
		local[fid] = body.DeviceKeys[fid]
	}
	out, err := h.svc.devSvc.QueryKeys(c.Context(), requesterID, local)
	if err != nil {
		if handled, e := devices.ReplyKeyBudgetError(c, err); handled {
			return e
		}
		return fail(c, err, nil)
	}
	return c.JSON(out)
}

// KeysClaim POST /keys/claim - one-time keys of this instance's users.
func (h *Handler) KeysClaim(c fiber.Ctx) error {
	var body KeysClaim
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requesterID, ok := h.keyRequester(c, body.Requester)
	if !ok {
		return nil
	}
	fids := make([]string, 0, len(body.OneTimeKeys))
	for fid := range body.OneTimeKeys {
		fids = append(fids, fid)
	}
	admitted, err := h.reachableLocal(c.Context(), requesterID, fids)
	if err != nil {
		return fail(c, err, nil)
	}
	local := map[string]map[string]string{}
	for fid := range admitted {
		local[fid] = body.OneTimeKeys[fid]
	}
	out, err := h.svc.devSvc.ClaimKeys(c.Context(), requesterID, local)
	if err != nil {
		if handled, e := devices.ReplyKeyBudgetError(c, err); handled {
			return e
		}
		return fail(c, err, nil)
	}
	return c.JSON(out)
}

// ToDevice POST /to_device - Olm/Megolm to-device traffic for this instance's users.
func (h *Handler) ToDevice(c fiber.Ctx) error {
	var body ToDevice
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	if _, domain, err := ParseFID(body.Sender.FID); err != nil || domain != requester {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "sender must belong to the requesting instance"})
	}
	sender, err := h.svc.EnsureShadow(c.Context(), requester, body.Sender)
	if err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	senderDeviceID, err := id.Parse(body.SenderDeviceID)
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid sender_device_id"})
	}
	if body.EventType == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "event_type required"})
	}
	if len(body.RelayID) > 32 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid relay_id"})
	}
	if h.svc.seenToDevice(c.Context(), requester, body.RelayID) {
		return c.SendStatus(http.StatusNoContent)
	}
	// A peer's user may push to-device traffic (Olm sessions, room keys) only to people
	// they can exchange keys with - the gate the key endpoints apply.
	recipients := make([]string, 0, len(body.Messages))
	for k := range body.Messages {
		recipients = append(recipients, k)
	}
	admitted, err := h.reachableLocal(c.Context(), sender.ID, recipients)
	if err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	filtered := make(map[string]map[string]json.RawMessage, len(admitted))
	for k := range admitted {
		filtered[k] = body.Messages[k]
	}
	if err := h.svc.devSvc.DeliverFromRemote(c.Context(), sender.ID, senderDeviceID, body.Sender.FID, body.EventType, filtered); err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	h.svc.noteToDevice(c.Context(), requester, body.RelayID)
	return c.SendStatus(http.StatusNoContent)
}

// Relationship POST /relationships - a friend request, acceptance or teardown from a user
// on the requesting instance towards one of ours.
func (h *Handler) Relationship(c fiber.Ctx) error {
	var body RelationshipEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	if _, domain, err := ParseFID(body.Actor.FID); err != nil || domain != requester {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "actor must belong to the requesting instance"})
	}
	ctx := c.Context()
	actor, err := h.svc.EnsureShadow(ctx, requester, body.Actor)
	if err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	targetID, err := h.svc.ResolveLocalID(ctx, body.Target)
	if err != nil {
		return fail(c, err, nil)
	}
	target, err := h.svc.users.GetByID(ctx, targetID)
	if err != nil {
		return fail(c, err, nil)
	}
	// A peer may only act towards our own users - never between two foreign ones.
	if target == nil || target.IsRemote() {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "user not found"})
	}
	switch body.Action {
	case "request":
		err = h.svc.relSvc.ApplyRemoteRequest(ctx, actor, target)
	case "accept":
		err = h.svc.relSvc.ApplyRemoteAccept(ctx, actor, target)
	case "remove":
		err = h.svc.relSvc.ApplyRemoteRemove(ctx, actor, target)
	default:
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "unknown action"})
	}
	switch {
	case err == nil:
		if body.Action == "accept" || body.Action == "remove" {
			// Introduce the new friend or clear activity at a lost recipient.
			h.svc.sendPresence(target, requester)
		}
		return c.SendStatus(http.StatusNoContent)
	case errors.Is(err, relationships.ErrRequestNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, relationships.ErrBotTarget):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}
	return fail(c, err, map[string]any{"peer": requester, "action": body.Action})
}

// applyReaction serves POST /rooms/reactions (add) and /rooms/reactions/delete: a
// reaction by one of the requesting instance's users on a message in a shared room.
func (h *Handler) applyReaction(c fiber.Ctx, remove bool) error {
	var body ReactionEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	if body.Puppet != nil {
		return h.applyPuppetReaction(c, sc, body, remove)
	}
	if !h.senderAllowed(c, sc, body.User) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "user must belong to the requesting instance"})
	}
	ctx := c.Context()
	uid, err := h.svc.ResolveLocalID(ctx, body.User)
	if err != nil {
		return fail(c, err, nil)
	}
	if !h.svc.inRoom(ctx, sc, uid) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "user is not in this room"})
	}
	msgID := h.localMessageID(c, sc, body.Message)
	if msgID == 0 {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "message not found"})
	}
	if remove {
		err = h.svc.msgSvc.RemoveReactionFederated(ctx, sc.room.ID, msgID, uid, body.Emoji)
	} else {
		if body.EmojiRef != nil {
			h.svc.recordEmojiRefs(ctx, []EmojiRef{*body.EmojiRef})
		}
		err = h.svc.msgSvc.AddReactionFederated(ctx, sc.room.ID, msgID, uid, body.Emoji)
	}
	switch {
	case err == nil:
		return c.SendStatus(http.StatusNoContent)
	case errors.Is(err, messages.ErrInvalidReaction), errors.Is(err, messages.ErrTooManyReactions):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}
	return fail(c, err, map[string]any{"room_id": sc.room.ID, "message_id": msgID})
}

// applyPuppetReaction is a bridged person's reaction relayed by the channel's origin.
func (h *Handler) applyPuppetReaction(c fiber.Ctx, sc *roomScope, body ReactionEvent, remove bool) error {
	p, ok := h.svc.puppetFromEvent(RequesterDomain(c), sc, body.Puppet)
	if !ok {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "only the space's origin relays bridged reactions"})
	}
	msgID := h.localMessageID(c, sc, body.Message)
	if msgID == 0 {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "message not found"})
	}
	ctx := c.Context()
	if !remove && body.EmojiRef != nil {
		h.svc.recordEmojiRefs(ctx, []EmojiRef{*body.EmojiRef})
	}
	err := h.svc.msgSvc.ReactAsPuppetFederated(ctx, sc.room.ID, msgID, p, body.Emoji, remove)
	switch {
	case err == nil:
		return c.SendStatus(http.StatusNoContent)
	case errors.Is(err, messages.ErrInvalidReaction), errors.Is(err, messages.ErrTooManyReactions):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}
	return fail(c, err, map[string]any{"room_id": sc.room.ID, "message_id": msgID})
}

func (h *Handler) ReactionAdd(c fiber.Ctx) error    { return h.applyReaction(c, false) }
func (h *Handler) ReactionRemove(c fiber.Ctx) error { return h.applyReaction(c, true) }

// PinUpdate serves POST /rooms/pins: one of the requesting instance's users pinned or unpinned
// a message in a shared room (a PM, or a channel whose origin is the requester).
func (h *Handler) PinUpdate(c fiber.Ctx) error {
	var body PinEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	sc, err := h.roomFor(c, body.Room)
	if err != nil {
		return fail(c, err, nil)
	}
	if !h.senderAllowed(c, sc, body.User) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "user must belong to the requesting instance"})
	}
	ctx := c.Context()
	uid, err := h.svc.ResolveLocalID(ctx, body.User)
	if err != nil {
		return fail(c, err, nil)
	}
	if !h.svc.inRoom(ctx, sc, uid) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "user is not in this room"})
	}
	msgID := h.localMessageID(c, sc, body.Message)
	if msgID == 0 {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "message not found"})
	}
	if err := h.svc.msgSvc.PinFederated(ctx, sc.room.ID, msgID, uid, body.PinnedAt, body.Remove); err != nil {
		return fail(c, err, map[string]any{"room_id": sc.room.ID, "message_id": msgID})
	}
	return c.SendStatus(http.StatusNoContent)
}

// maxRelayedCustomStatus mirrors the local limit (users/schema.go).
const maxRelayedCustomStatus = 128

// Presence POST /users/presence - how a user on the requesting instance now appears to
// others. The status goes on their shadow row (so lists and READY carry it); what they are
// doing goes in the activity store's federated entry, in Redis only, never on the row.
// Either change is fanned out to their local friends and spaces like a local one.
//
// This is the only path that writes or clears a remote user's activity: it is the user's
// home instance speaking (the FID must be the requester's), and a missing or empty
// activities field means "doing nothing", which is also what a peer from before activities
// sends. A space's snapshot, member pages and joins describe members of any instance, so
// applyRelayedPresence never reads activities from them.
func (h *Handler) Presence(c fiber.Ctx) error {
	var body PresenceEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	originID, domain, err := ParseFID(body.User)
	if err != nil || domain != requester {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "user must belong to the requesting instance"})
	}
	switch body.Presence.Status {
	case "online", "idle", "dnd", "offline":
	default:
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid status"})
	}
	if utf8.RuneCountInString(body.Presence.CustomStatus) > maxRelayedCustomStatus {
		return fail(c, ErrPayloadTooLarge, nil)
	}
	now := time.Now()
	acts, err := relayedActivities(body.Presence.Activities, now)
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid activities"})
	}
	song := relayedListening(body.Presence.Listening, now)
	ctx := c.Context()
	shadow, err := h.svc.users.GetByRemote(ctx, requester, originID)
	if err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	if shadow == nil {
		// Nobody here knows them yet; the shadow is created by the first real contact.
		return c.SendStatus(http.StatusNoContent)
	}
	online := body.Presence.Status != "offline"
	status := body.Presence.Status
	custom := strings.TrimSpace(body.Presence.CustomStatus)
	updated := shadow
	// An activity-only relay leaves the row as it is: no write for what did not change.
	statusChanged := shadow.Presence.Online != online || shadow.Presence.Status != status || shadow.Presence.CustomStatus != custom
	if statusChanged {
		updated, err = h.svc.users.UpdateProfile(ctx, shadow.ID, &auth.ProfileUpdate{
			Presence: &auth.PresenceUpdate{Online: &online, Status: &status, CustomStatus: &custom},
		})
		if err != nil {
			return fail(c, err, map[string]any{"peer": requester, "user_id": shadow.ID})
		}
	}
	// Someone who reads offline is doing nothing anyone may see; their entries go. A peer
	// from before songs sends no "listening", which clears ours: that is what it means.
	var act *auth.Activity
	if online && len(acts) > 0 {
		act = &acts[0]
	}
	if !online {
		song = nil
	}
	activityChanged := false
	if st := stargate.CurrentActivityStore(); st != nil {
		for _, w := range []struct {
			typ string
			a   *auth.Activity
		}{{auth.ActivityTypePlaying, act}, {auth.ActivityTypeListening, song}} {
			changed, err := st.SetFederated(ctx, shadow.ID, w.typ, w.a, now.UnixMilli())
			if err != nil {
				logger.Warn("federation", "relayed activity not stored: peer=%s user_id=%d: %v", requester, shadow.ID, err)
				continue
			}
			activityChanged = activityChanged || changed
		}
	}
	if updated == nil {
		return c.SendStatus(http.StatusNoContent)
	}
	region := h.svc.cfg.Stargate.Region
	switch {
	case statusChanged:
		stargate.PublishPresenceUpdate(ctx, h.svc.redis, region, updated)
	case activityChanged:
		stargate.PublishActivityChange(ctx, h.svc.redis, region, updated)
	case online && act == nil && song == nil:
		// "Doing nothing", and nothing changed here: either nothing was stored, or what
		// was stored lapsed (the 12 h expiry, outlasting a home that went quiet) while local
		// clients still show the game they were told about. The two look the same from
		// here, so the end is published either way - cheap, because a home sends such a
		// relay when a game ends or when it introduces a user, not as a matter of course.
		stargate.PublishActivityChange(ctx, h.svc.redis, region, updated)
	}
	return c.SendStatus(http.StatusNoContent)
}

// maxRelayedActivities is how long a relay's activities list may be: one game. It is not
// auth.MaxActivities (one of each type, for op 9) - a song travels in its own field - and
// every peer since activities began holds to the same one.
const maxRelayedActivities = 1

// relayedActivities re-checks what a peer says its user is doing with the rules the
// gateway applies to op 9 (auth.NormalizeActivity: the type, the sanitised name, the
// clamped start). More than maxRelayedActivities is refused outright. An entry that fails
// the rules is dropped rather than failing the relay, so a newer peer's type this instance
// does not know costs the activity, not the status that came with it.
//
// Activities holds games only: a song is relayed in its own field (relayedListening), and one
// found here is dropped like any type this instance does not take in this list.
func relayedActivities(in []auth.Activity, now time.Time) ([]auth.Activity, error) {
	if len(in) > maxRelayedActivities {
		return nil, auth.ErrInvalidActivity
	}
	var out []auth.Activity
	for _, a := range in {
		if a.Type != auth.ActivityTypePlaying {
			continue
		}
		if n, err := auth.NormalizeActivity(a, now); err == nil {
			out = append(out, n)
		}
	}
	return out, nil
}

// relayedListening re-checks a relayed song with the gateway's rules; nil when there is none
// or it fails them (the status still applies). Art is never taken from a peer: what a home
// relays is its own proxy's address, and it sends none (auth.WithActivitiesForPeer).
func relayedListening(in *auth.Activity, now time.Time) *auth.Activity {
	if in == nil || in.Type != auth.ActivityTypeListening {
		return nil
	}
	n, err := auth.NormalizeActivity(*in, now)
	if err != nil {
		return nil
	}
	n.Art = ""
	return &n
}

// Peers GET /federation/peers (client-authenticated, not S2S): instances we've talked to.
func (h *Handler) Peers(c fiber.Ctx) error {
	list, err := h.svc.repo.ListPeers(c.Context())
	if err != nil {
		return fail(c, err, nil)
	}
	out := make([]fiber.Map, 0, len(list))
	for _, p := range list {
		// pending: relays queued for the peer; with last_error set they are waiting for
		// it to come back (see outbox.go).
		pending, _ := h.svc.repo.CountOutbox(c.Context(), p.Domain)
		out = append(out, fiber.Map{
			"domain":         p.Domain,
			"federation_url": p.FederationURL,
			"api_url":        p.APIURL,
			"first_seen":     p.FirstSeen,
			"last_seen":      p.LastSeen,
			"blocked":        p.Blocked,
			"allowed":        h.svc.fcfg.IsAllowedPeer(p.Domain),
			"last_error":     p.LastError,
			"last_failure":   p.LastFailure,
			"pending":        pending,
		})
	}
	return c.JSON(out)
}
