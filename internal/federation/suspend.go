package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Acting on one account of a peer without cutting the peer off (issue #88). This instance's
// administrators can block it here, which is a ban on its shadow account; and a report about it
// can be passed to the instance it lives on, without saying whose it was. Its home is not told of
// a block.

var errSuspended = &spaces.OriginError{Status: http.StatusForbidden, Message: "this account is blocked on this instance"}

// ForeignReports is the instance module's side: reports another instance passed on.
type ForeignReports interface {
	FileForeignReport(ctx context.Context, domain string, target *auth.User, reason, details string, spaceID, roomID, messageID *int64) error
}

func (s *Service) SetForeignReports(r ForeignReports) { s.reports = r }

// SetBans makes instance bans apply to accounts of other instances here.
func (s *Service) SetBans(b auth.BanChecker) { s.bans = b }

// blockCache keeps answers for a few seconds: a page of messages asks about each of them.
type blockCache struct {
	mu sync.Mutex
	m  map[int64]cachedBlock
}

type cachedBlock struct {
	blocked bool
	until   time.Time
}

const (
	blockTTL      = 5 * time.Second
	maxBlockCache = 5000
)

// suspended reports whether u is another instance's account this one's administrators blocked.
func (s *Service) suspended(ctx context.Context, u *auth.User) bool {
	if s.bans == nil || u == nil || !u.IsRemote() {
		return false
	}
	now := time.Now()
	s.blocked.mu.Lock()
	c, ok := s.blocked.m[u.ID]
	s.blocked.mu.Unlock()
	if ok && now.Before(c.until) {
		return c.blocked
	}
	blocked, _, err := s.bans.BanReason(ctx, u.ID)
	if err != nil {
		logger.Err("federation", err, map[string]any{"user_id": u.ID, "stage": "blocked account"})
		return true
	}
	s.blocked.mu.Lock()
	defer s.blocked.mu.Unlock()
	if s.blocked.m == nil || len(s.blocked.m) >= maxBlockCache {
		s.blocked.m = map[int64]cachedBlock{}
	}
	s.blocked.m[u.ID] = cachedBlock{blocked: blocked, until: now.Add(blockTTL)}
	return blocked
}

// suspendedID is suspended for someone known by their id here.
func (s *Service) suspendedID(ctx context.Context, userID int64) bool {
	u, err := s.users.GetByID(ctx, userID)
	return err == nil && s.suspended(ctx, u)
}

// Suspended is suspended for the other modules (auth.SetSuspensions).
func (s *Service) Suspended(ctx context.Context, u *auth.User) bool { return s.suspended(ctx, u) }

// BotBlocked is suspended for a bot known by its home's id (discover.Federator).
func (s *Service) BotBlocked(ctx context.Context, domain string, botID int64) bool {
	u, err := s.users.GetByRemote(ctx, domain, botID)
	return err == nil && s.suspended(ctx, u)
}

// AccountSuspended is what the instance calls once an account of a peer has been blocked: it
// stops being shown as online, and Presence keeps it so.
func (s *Service) AccountSuspended(ctx context.Context, u *auth.User) {
	s.blocked.mu.Lock()
	delete(s.blocked.m, u.ID)
	s.blocked.mu.Unlock()
	if st := stargate.CurrentActivityStore(); st != nil {
		for _, typ := range []string{auth.ActivityTypePlaying, auth.ActivityTypeListening} {
			if _, err := st.SetFederated(ctx, u.ID, typ, nil, time.Now().UnixMilli()); err != nil {
				logger.Warn("federation", "activity of blocked user %d not cleared: %v", u.ID, err)
			}
		}
	}
	online, status, custom := false, "offline", ""
	updated, err := s.users.UpdateProfile(ctx, u.ID, &auth.ProfileUpdate{
		Presence: &auth.PresenceUpdate{Online: &online, Status: &status, CustomStatus: &custom},
	})
	if err != nil {
		logger.Err("federation", err, map[string]any{"user_id": u.ID, "stage": "blocked account offline"})
		return
	}
	if updated != nil && s.redis != nil {
		stargate.PublishPresenceUpdate(ctx, s.redis, s.cfg.Stargate.Region, updated)
	}
}

// FindAccount looks up name@domain for an administrator, nil when there is nobody. Only an
// instance this one already knows is asked: the same box takes email addresses, and those are
// not to be sent to a mail provider.
func (s *Service) FindAccount(ctx context.Context, handle string) (*auth.User, error) {
	h, err := ParseHandle(handle)
	if err != nil || h.Domain == "" {
		return nil, nil
	}
	if !s.IsLocalServer(h.Domain) {
		if p, err := s.repo.GetPeer(ctx, h.Domain); err != nil || p == nil {
			return nil, err
		}
	}
	u, err := s.ResolveHandle(ctx, handle)
	switch {
	case err == nil:
		return u, nil
	case errors.Is(err, ErrRemoteUserNotFound), errors.Is(err, ErrPeerNotAllowed):
	default:
		// Away, or answering nonsense. The rest of the search still counts.
		logger.Warn("federation", "looking up an account at %s: %v", h.Domain, err)
	}
	return nil, nil
}

// ---- reports passed to a person's home -------------------------------------------------------------

// UserReportEvent: POST /users/report - someone on the requesting instance reported a person of
// this one and agreed to it being passed on. Who they are is not in it. Room and Message point at
// what it is about, in a space's room only: in a PM or group they would give the reporter away.
// Nothing of what the message says is sent.
type UserReportEvent struct {
	User    string      `json:"user"` // FID
	Reason  string      `json:"reason"`
	Details string      `json:"details,omitempty"`
	Room    *RoomRef    `json:"room,omitempty"`
	Message *MessageRef `json:"message,omitempty"`
}

// ForwardReport passes a report to the account's home; it waits in the outbox while that is away.
// roomID and messageID are 0 when there is nothing to point at.
func (s *Service) ForwardReport(ctx context.Context, u *auth.User, reason, details string, roomID, messageID int64) {
	if u.Bot {
		s.send(u.HomeDomain, http.MethodPost, "/bots/report", BotReportEvent{Bot: s.FIDOf(u), Reason: reason, Details: details})
		return
	}
	ev := UserReportEvent{User: s.FIDOf(u), Reason: reason, Details: details}
	if roomID != 0 && messageID != 0 {
		if ref, err := s.roomRef(ctx, roomID); err == nil {
			m := s.messageRef(ctx, roomID, messageID)
			ev.Room, ev.Message = &ref, &m
		}
	}
	s.send(u.HomeDomain, http.MethodPost, "/users/report", ev)
}

type evidence struct{ spaceID, roomID, messageID *int64 }

// evidenceFor finds what a report points at in this instance's own copy. A pointer to anything
// but a message u wrote in a room of a space the reporting instance is part of is left out.
func (s *Service) evidenceFor(ctx context.Context, requester string, u *auth.User, room *RoomRef, msg *MessageRef) evidence {
	if room == nil || msg == nil {
		return evidence{}
	}
	roomID, err := id.Parse(room.OriginRoomID)
	if err != nil {
		return evidence{}
	}
	if !s.IsLocalServer(room.OriginDomain) {
		m, err := s.repo.GetRoomByOrigin(ctx, room.OriginDomain, roomID)
		if err != nil || m == nil {
			return evidence{}
		}
		roomID = m.RoomID
	}
	r, err := s.roomRepo.GetByID(ctx, roomID)
	if err != nil || r == nil || r.SpaceID == nil {
		return evidence{}
	}
	if in, err := s.inSpace(ctx, *r.SpaceID, room.OriginDomain, requester); err != nil || !in {
		return evidence{}
	}
	msgID, err := id.Parse(msg.OriginMessageID) // a space's messages have the origin's ids everywhere
	if err != nil {
		return evidence{}
	}
	m, err := s.msgRepo.GetByID(ctx, roomID, msgID)
	if err != nil || m == nil || m.SenderID != u.ID || m.IsWebhookMessage() {
		return evidence{}
	}
	return evidence{spaceID: r.SpaceID, roomID: &roomID, messageID: &msgID}
}

// UserReport POST /users/report.
func (h *Handler) UserReport(c fiber.Ctx) error {
	var body UserReportEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	notFound := func() error {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": ErrRemoteUserNotFound.Error()})
	}
	userID, domain, err := ParseFID(strings.TrimSpace(body.User))
	if err != nil || !h.svc.IsLocalServer(domain) || h.svc.reports == nil {
		return notFound()
	}
	u, err := h.svc.users.GetByID(c.Context(), userID)
	if err != nil {
		return fail(c, err, nil)
	}
	if u == nil || u.Bot || u.System || u.IsRemote() || u.IsDeleted() {
		return notFound()
	}
	return h.fileReport(c, u, body.Reason, body.Details, h.svc.evidenceFor(c.Context(), RequesterDomain(c), u, body.Room, body.Message))
}

func (h *Handler) fileReport(c fiber.Ctx, u *auth.User, reason, details string, ev evidence) error {
	if err := h.svc.reports.FileForeignReport(c.Context(), RequesterDomain(c), u, reason, details, ev.spaceID, ev.roomID, ev.messageID); err != nil {
		if errors.Is(err, spaces.ErrInvalidBotReport) {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		return fail(c, err, map[string]any{"peer": RequesterDomain(c)})
	}
	return c.SendStatus(http.StatusNoContent)
}
