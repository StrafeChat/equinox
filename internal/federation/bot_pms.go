package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// PMs between a person and a bot of another instance. They are plaintext, as on one instance
// (rooms.CreatePM), so they are not announced like a PM between people (POST /rooms): the
// instance of whoever opens it asks the other's first (POST /rooms/bot_pm) and creates its own
// copy only once that said yes. Each side decides by its own records that one of the two is a
// bot, and nothing in the request says "plaintext": a peer cannot open a readable PM between
// two people, or turn one that exists into it. The person's home has the last word, being the
// only one that knows their "Allow PMs from bots" setting and their blocks.

var (
	errBotPMRoute = errors.New("a PM with a bot is opened through /rooms/bot_pm")
	errNotBotPM   = errors.New("neither account is a bot")
)

// Codes in a refusal. An answer without one comes from an instance that has no such endpoint.
const (
	codePMRefused  = "pm_refused" // blocked, or not allowed to: which of them is not said
	codeBotPMsOff  = "bot_pms_off"
	codeBotToBot   = "bot_to_bot"
	codeNoSuchUser = "user_not_found"
)

// BotPMRequest: POST /rooms/bot_pm - User, of the requesting instance, opens a PM with Target,
// of the receiving one. One of the two is a bot.
type BotPMRequest struct {
	Room   RoomRef `json:"room"` // what the requesting instance will call it
	User   Profile `json:"user"`
	Target string  `json:"target"` // FID
}

// BotPMReply names the PM: Room as asked, or the receiver's own when it had one already.
type BotPMReply struct {
	Room RoomRef `json:"room"`
}

// AnnounceBotPM implements rooms.Federator.
func (s *Service) AnnounceBotPM(ctx context.Context, rwp *rooms.RoomWithParticipants) (int64, *rooms.Federation, error) {
	users, err := s.users.GetByIDs(ctx, rwp.ParticipantIDs)
	if err != nil {
		return 0, nil, err
	}
	var local, remote *auth.User
	for _, u := range users {
		switch {
		case u == nil:
		case u.IsRemote():
			remote = u
		default:
			local = u
		}
	}
	if len(users) != 2 || local == nil || remote == nil {
		return 0, nil, rooms.ErrUserNotFound
	}
	if s.botBlocked(ctx, remote) {
		return 0, nil, rooms.ErrBlocked
	}
	peer := remote.HomeDomain
	// A PM that exists already may be registered under either side's name for it.
	ref := RoomRef{OriginDomain: s.fcfg.Domain, OriginRoomID: id.Format(rwp.ID)}
	mapped, err := s.repo.GetRoomMapping(ctx, rwp.ID)
	if err != nil {
		return 0, nil, err
	}
	if mapped != nil {
		ref = RoomRef{OriginDomain: mapped.OriginDomain, OriginRoomID: id.Format(mapped.OriginRoomID)}
	}
	var reply BotPMReply
	if _, err := s.client.Do(ctx, peer, http.MethodPost, "/rooms/bot_pm", BotPMRequest{Room: ref, User: s.ProfileOf(local), Target: s.FIDOf(remote)}, &reply); err != nil {
		return 0, nil, botPMError(err, peer)
	}
	if mapped != nil {
		return rwp.ID, &rooms.Federation{OriginDomain: ref.OriginDomain, OriginID: ref.OriginRoomID}, nil
	}
	m := &RoomMapping{RoomID: rwp.ID, OriginDomain: s.fcfg.Domain, OriginRoomID: rwp.ID}
	if reply.Room != ref {
		// The other side already had this PM (this one lost its copy, or never got it): it
		// goes on under the name it has there. Only the peer's own rooms can be named so.
		theirs, err := id.Parse(reply.Room.OriginRoomID)
		if err != nil || reply.Room.OriginDomain != peer {
			logger.Warn("federation", "%s answered a bot PM with a room that is not its own", peer)
			return 0, nil, rooms.ErrBotPMUnreachable
		}
		if known, err := s.repo.GetRoomByOrigin(ctx, peer, theirs); err != nil {
			return 0, nil, err
		} else if known != nil {
			if room, err := s.roomRepo.GetByID(ctx, known.RoomID); err != nil {
				return 0, nil, err
			} else if room != nil {
				logger.Warn("federation", "%s answered a bot PM with another conversation's room", peer)
				return 0, nil, rooms.ErrBotPMUnreachable
			}
		}
		m.OriginDomain, m.OriginRoomID = peer, theirs
	}
	if err := s.repo.PutRoomMapping(ctx, m); err != nil {
		return 0, nil, err
	}
	return rwp.ID, &rooms.Federation{OriginDomain: m.OriginDomain, OriginID: id.Format(m.OriginRoomID)}, nil
}

// botPMError turns the other instance's refusal into the one a local PM would get.
func botPMError(err error, peer string) error {
	var se *StatusError
	if errors.As(err, &se) {
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal([]byte(se.Body), &body)
		switch {
		case body.Code == codePMRefused:
			return rooms.ErrBlocked
		case body.Code == codeBotPMsOff:
			return rooms.ErrBotPMsOff
		case body.Code == codeBotToBot:
			return rooms.ErrBotToBot
		case body.Code == codeNoSuchUser:
			return rooms.ErrUserNotFound
		case se.Status == http.StatusNotFound, se.Status == http.StatusMethodNotAllowed:
			return rooms.ErrBotPMUnsupported
		}
	}
	logger.Err("federation", err, map[string]any{"peer": peer, "path": "/rooms/bot_pm"})
	return rooms.ErrBotPMUnreachable
}

func refuseBotPM(c fiber.Ctx, status int, code string, err error) error {
	return c.Status(status).JSON(fiber.Map{"error": err.Error(), "code": code})
}

// BotPMOpen POST /rooms/bot_pm.
func (h *Handler) BotPMOpen(c fiber.Ctx) error {
	var body BotPMRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	ctx, s, requester := c.Context(), h.svc, RequesterDomain(c)
	if _, domain, err := ParseFID(body.User.FID); err != nil || domain != requester {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": errForeignUser.Error()})
	}
	askedID, err := id.Parse(body.Room.OriginRoomID)
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid origin_room_id"})
	}
	targetID, domain, err := ParseFID(body.Target)
	if err != nil || !s.IsLocalServer(domain) {
		return refuseBotPM(c, http.StatusNotFound, codeNoSuchUser, rooms.ErrUserNotFound)
	}
	target, err := s.users.GetByID(ctx, targetID)
	if err != nil {
		return fail(c, err, nil)
	}
	if target == nil || target.IsRemote() || target.IsDeleted() || target.System {
		return refuseBotPM(c, http.StatusNotFound, codeNoSuchUser, rooms.ErrUserNotFound)
	}
	user, err := s.EnsureShadow(ctx, requester, body.User)
	if err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	if user.IsDeleted() || s.botBlocked(ctx, user) {
		return refuseBotPM(c, http.StatusForbidden, codePMRefused, rooms.ErrBlocked)
	}
	plain, err := s.roomSvc.PMIsPlaintext(ctx, user.ID, target.ID)
	if err != nil {
		return fail(c, err, nil)
	}
	if !plain {
		return refuseBotPM(c, http.StatusForbidden, codePMRefused, errNotBotPM)
	}

	existing, err := s.roomSvc.ExistingPM(ctx, user.ID, target.ID)
	if err != nil {
		return fail(c, err, nil)
	}
	if existing != nil {
		return h.reuseBotPM(c, existing, body.Room, askedID)
	}
	if body.Room.OriginDomain != requester {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "an instance may only announce rooms it created"})
	}
	if err := s.roomSvc.PMAllowed(ctx, user.ID, target.ID); err != nil {
		switch {
		case errors.Is(err, rooms.ErrBotPMsOff):
			return refuseBotPM(c, http.StatusForbidden, codeBotPMsOff, err)
		case errors.Is(err, rooms.ErrBotToBot):
			return refuseBotPM(c, http.StatusForbidden, codeBotToBot, err)
		case errors.Is(err, rooms.ErrBlocked), errors.Is(err, rooms.ErrPMNotAllowed):
			// One answer for both: a block is never announced to another instance.
			return refuseBotPM(c, http.StatusForbidden, codePMRefused, rooms.ErrBlocked)
		}
		return fail(c, err, map[string]any{"peer": requester})
	}
	// A room it named before belongs to another conversation.
	if known, err := s.repo.GetRoomByOrigin(ctx, requester, askedID); err != nil {
		return fail(c, err, nil)
	} else if known != nil {
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": "that room is already announced"})
	}
	off := false
	room := &rooms.Room{ID: id.Next(), Type: rooms.TypePM, E2EEEnabled: &off}
	if err := s.repo.PutRoomMapping(ctx, &RoomMapping{RoomID: room.ID, OriginDomain: requester, OriginRoomID: askedID}); err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	fed := &rooms.Federation{OriginDomain: requester, OriginID: id.Format(askedID)}
	if _, err := s.roomSvc.CreateMirror(ctx, room, []int64{user.ID, target.ID}, fed); err != nil {
		return fail(c, err, map[string]any{"peer": requester})
	}
	return c.Status(http.StatusCreated).JSON(BotPMReply{Room: body.Room})
}

// reuseBotPM answers for a PM this side already has. One from before PMs with bots were
// plaintext is switched, as opening it here would (rooms.CreatePM).
func (h *Handler) reuseBotPM(c fiber.Ctx, existing *rooms.Room, asked RoomRef, askedID int64) error {
	ctx, s, requester := c.Context(), h.svc, RequesterDomain(c)
	ref, err := s.roomRef(ctx, existing.ID)
	if err != nil {
		return fail(c, err, nil)
	}
	if ref != asked && ref.OriginDomain == requester && asked.OriginDomain == requester {
		// It was the requester's room and the requester has no record of it: its own copy was
		// never written. It is the one to name its rooms, so the PM takes the new name.
		if known, err := s.repo.GetRoomByOrigin(ctx, requester, askedID); err != nil {
			return fail(c, err, nil)
		} else if known != nil && known.RoomID != existing.ID {
			return c.Status(http.StatusConflict).JSON(fiber.Map{"error": "that room is already announced"})
		}
		if err := s.repo.PutRoomMapping(ctx, &RoomMapping{RoomID: existing.ID, OriginDomain: requester, OriginRoomID: askedID}); err != nil {
			return fail(c, err, map[string]any{"peer": requester})
		}
		ref = asked
	}
	if existing.E2EEOn() {
		rwp, err := s.roomSvc.LoadRoom(ctx, existing.ID)
		if err != nil {
			return fail(c, err, nil)
		}
		if err := s.roomSvc.SwitchBotPM(ctx, rwp); err != nil {
			return fail(c, err, map[string]any{"room_id": existing.ID})
		}
	}
	return c.JSON(BotPMReply{Room: ref})
}
