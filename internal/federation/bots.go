package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Bots added across instances. Up to three instances take part:
//
//	home    where the application and its bot account live, and where the bot connects
//	asker   where the person adding it lives; they consent there, on their own instance
//	origin  where the space lives; it decides, as it does for every change to the space
//
// The asker reads the application from the bot's home (GET /bots/:id) for its consent screen
// and forwards the approval to the origin (the bot.install op). The origin checks the person
// may add bots, asks the home to vouch for the bot (POST /bots/accept: it exists and is
// public), runs the install a local bot gets, and tells the home (POST /bots/installed), which
// fetches the space as a new mirror so its bot sees it. Any two of the three may be the same
// instance. A bot whose home is the asker's keeps the older, shorter path: the consent
// happened where the bot lives, so its home has vouched already (InstallBot).
//
// What a home must not allow is being made to mirror spaces nobody asked it to: anyone can run
// an instance and claim a bot was installed. So /bots/installed needs the ticket /bots/accept
// gave for that space and bot, and accepting is rate limited per instance (routes).

var (
	errNoSuchBot = &spaces.OriginError{Status: http.StatusNotFound, Message: "that bot does not exist, or it is private"}
	// errBotHomeTooOld: the bot's home answered, but has no /bots endpoints.
	errBotHomeTooOld = &spaces.OriginError{Status: http.StatusBadGateway, Message: "the instance this bot runs on does not support adding it from other instances yet"}
	// errBotOriginTooOld: the space's origin still takes only the asking instance's own bots.
	errBotOriginTooOld = &spaces.OriginError{Status: http.StatusBadGateway, Message: "the instance hosting this space does not support adding bots from other instances yet"}
	errBadBotTicket    = errors.New("that bot was not accepted for this space")
)

// codeNoSuchBot marks this instance's own "no such bot", which is how an asker tells it from
// the 404 of an instance that has no such endpoint.
const codeNoSuchBot = "bot_not_found"

// BotApplication: GET /bots/:id - a public bot and the application behind it.
type BotApplication struct {
	ApplicationID string `json:"application_id"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Icon          string `json:"icon,omitempty"`
	// InstallPermissions is what "Add to Space" asks for, a decimal string.
	InstallPermissions string  `json:"install_permissions,omitempty"`
	Bot                Profile `json:"bot"`
	// About is what the home knows of it and its developer says; absent from an older instance.
	About *applications.About `json:"about,omitempty"`
}

// BotAcceptRequest: POST /bots/accept - a space's origin, about to add a bot of the
// receiving instance, asks it to vouch for the bot.
type BotAcceptRequest struct {
	Space         SpaceRef `json:"space"`
	ApplicationID string   `json:"application_id"`
}

type BotAcceptReply struct {
	Bot    Profile `json:"bot"`
	Ticket string  `json:"ticket"`
}

// BotInstalledEvent: POST /bots/installed - the bot is a member of the space now.
type BotInstalledEvent struct {
	Space  SpaceRef `json:"space"`
	Bot    string   `json:"bot"` // FID
	Ticket string   `json:"ticket"`
}

// ---- tickets -----------------------------------------------------------------------------

// botTicketTTL outlasts the outbox (outboxTTL), so an origin that could not reach the bot's
// home for days can still deliver the install.
const botTicketTTL = outboxTTL + 24*time.Hour

const botTicketPrefix = "strafe-bot-ticket-v1"

func botTicketPayload(origin, originSpaceID string, botUserID, expires int64) []byte {
	return []byte(strings.Join([]string{botTicketPrefix, origin, originSpaceID, id.Format(botUserID), strconv.FormatInt(expires, 10)}, "\n"))
}

// botTicket is this instance's word that `origin` may add the bot to that one space. It is
// signed rather than remembered, so any replica in any region can check it.
func (s *Signer) botTicket(origin, originSpaceID string, botUserID int64, now time.Time) string {
	exp := now.Add(botTicketTTL).Unix()
	return strconv.FormatInt(exp, 10) + "." + s.Sign(botTicketPayload(origin, originSpaceID, botUserID, exp))
}

func (s *Signer) validBotTicket(ticket, origin, originSpaceID string, botUserID int64, now time.Time) bool {
	rawExp, sig, ok := strings.Cut(ticket, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(rawExp, 10, 64)
	if err != nil || now.Unix() > exp {
		return false
	}
	return VerifySignature(s.PublicKeyBase64(), botTicketPayload(origin, originSpaceID, botUserID, exp), sig)
}

// ---- the bot's home ------------------------------------------------------------------------

// publicBot is an application of this instance anyone may add the bot of, or nil.
func (s *Service) publicBot(ctx context.Context, appID int64) (*applications.Application, *auth.User, error) {
	if s.apps == nil {
		return nil, nil, nil
	}
	app, err := s.apps.GetByID(ctx, appID)
	if err != nil || app == nil || !app.HasBot() || !app.BotPublic {
		return nil, nil, err
	}
	bot, err := s.users.GetByID(ctx, app.BotUserID)
	if err != nil || bot == nil || !bot.Bot || bot.IsDeleted() || bot.IsRemote() {
		return nil, nil, err
	}
	return app, bot, nil
}

func noSuchBot(c fiber.Ctx) error {
	return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": errNoSuchBot.Message, "code": codeNoSuchBot})
}

// BotGet GET /bots/:id - what a peer shows on its consent screen. A private bot is
// answered like one that does not exist.
func (h *Handler) BotGet(c fiber.Ctx) error {
	appID, err := id.Parse(c.Params("id"))
	if err != nil {
		return noSuchBot(c)
	}
	app, bot, err := h.svc.publicBot(c.Context(), appID)
	if err != nil {
		return fail(c, err, map[string]any{"application": appID})
	}
	if app == nil {
		return noSuchBot(c)
	}
	h.svc.meetPeer(c.Context(), RequesterDomain(c))
	return c.JSON(BotApplication{
		ApplicationID:      id.Format(app.ID),
		Name:               app.Name,
		Description:        app.Description,
		Icon:               app.Icon,
		InstallPermissions: strconv.FormatInt(app.InstallPermissions, 10),
		Bot:                h.svc.ProfileOf(bot),
		About:              applications.AboutOf(c.Context(), h.svc.users, app, bot),
	})
}

// BotAccept POST /bots/accept.
func (h *Handler) BotAccept(c fiber.Ctx) error {
	var body BotAcceptRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	if body.Space.OriginDomain != requester {
		return spaceFail(c, errNotSpaceOrigin, nil)
	}
	spaceID, err := id.Parse(body.Space.OriginSpaceID)
	if err != nil {
		return spaceFail(c, ErrInvalidFID, nil)
	}
	appID, err := id.Parse(body.ApplicationID)
	if err != nil {
		return noSuchBot(c)
	}
	app, bot, err := h.svc.publicBot(c.Context(), appID)
	if err != nil {
		return fail(c, err, map[string]any{"peer": requester, "application": appID})
	}
	if app == nil {
		return noSuchBot(c)
	}
	h.svc.meetPeer(c.Context(), requester)
	return c.JSON(BotAcceptReply{
		Bot:    h.svc.ProfileOf(bot),
		Ticket: h.svc.signer.botTicket(requester, id.Format(spaceID), bot.ID, time.Now()),
	})
}

// BotInstalled POST /bots/installed - mirror the space a bot of this instance was added to.
// It comes through the origin's outbox: a 4xx ends it, a 5xx is tried again.
func (h *Handler) BotInstalled(c fiber.Ctx) error {
	var body BotInstalledEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := RequesterDomain(c)
	if body.Space.OriginDomain != requester {
		return spaceFail(c, errNotSpaceOrigin, nil)
	}
	spaceID, err := id.Parse(body.Space.OriginSpaceID)
	if err != nil {
		return spaceFail(c, ErrInvalidFID, nil)
	}
	botID, domain, err := ParseFID(body.Bot)
	if err != nil || !h.svc.IsLocalServer(domain) {
		return spaceFail(c, ErrInvalidFID, nil)
	}
	if !h.svc.signer.validBotTicket(body.Ticket, requester, id.Format(spaceID), botID, time.Now()) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": errBadBotTicket.Error()})
	}
	bot, err := h.svc.users.GetByID(c.Context(), botID)
	if err != nil {
		return fail(c, err, nil)
	}
	if bot == nil || !bot.Bot || bot.IsRemote() || bot.IsDeleted() {
		return noSuchBot(c) // deleted since; its deletion is relayed to every peer
	}
	if err := h.svc.mirrorForBot(c.Context(), requester, spaceID, bot); err != nil {
		return spaceFail(c, err, map[string]any{"peer": requester, "space": spaceID, "bot": botID})
	}
	return c.SendStatus(http.StatusNoContent)
}

var errMirrorBusy = errors.New("this space is already being fetched")

// mirrorForBot makes this instance's copy of a space include its bot, building the copy if
// nobody here was in the space before. A bot that has left again by now is not an error.
func (s *Service) mirrorForBot(ctx context.Context, origin string, originSpaceID int64, bot *auth.User) error {
	m, err := s.repo.GetSpaceByOrigin(ctx, origin, originSpaceID)
	if err != nil {
		return err
	}
	if m != nil {
		// The member relay usually added it already; otherwise the origin's current state does.
		switch err := s.spaceSvc.AssertMember(ctx, bot.ID, m.SpaceID); {
		case err == nil:
			return nil
		case errors.Is(err, spaces.ErrNotMember):
			return s.ResyncMirror(ctx, m)
		default:
			return err
		}
	}
	// A large space can take longer to fetch than the origin waits. Its retry must not build
	// a second copy beside the one still being built.
	if s.redis != nil {
		prefix := ""
		if s.cfg != nil {
			prefix = s.cfg.Database.Redis.CachePrefix
		}
		lease := cluster.NewLease(s.redis, prefix, "federation:bot-mirror:"+origin+":"+id.Format(originSpaceID), 10*time.Minute)
		ok, err := lease.Acquire(ctx)
		if err != nil {
			return err
		}
		if !ok {
			return errMirrorBusy
		}
		defer lease.Release(context.WithoutCancel(ctx))
	}
	ref := SpaceRef{OriginDomain: origin, OriginSpaceID: id.Format(originSpaceID)}
	var snap SpaceSnapshot
	asked := time.Now()
	if _, err := s.client.Do(ctx, origin, http.MethodPost, "/spaces/sync", SpaceSyncRequest{Space: ref}, &snap); err != nil {
		if originForgot(err) {
			return nil // removed again, or the space is gone
		}
		return err
	}
	if snap.Space != ref {
		return errSpaceNotMirror
	}
	s.completeSnapshot(ctx, origin, &snap)
	if !snapshotHasMember(&snap, s.LocalFID(bot.ID)) {
		return nil
	}
	if _, err := s.applyJoinSnapshot(ctx, origin, bot, &snap); err != nil {
		return err
	}
	s.applyVoiceRooms(ctx, origin, snap.VoiceRooms, asked)
	return nil
}

func snapshotHasMember(snap *SpaceSnapshot, fid string) bool {
	for i := range snap.Members {
		if snap.Members[i].User.FID == fid {
			return true
		}
	}
	return false
}

// ---- the asker -----------------------------------------------------------------------------

// botHomeError turns a failed call to a bot's home into what the person adding it sees.
func botHomeError(err error, home, path string) error {
	var se *StatusError
	if errors.As(err, &se) {
		if se.Status == http.StatusNotFound || se.Status == http.StatusMethodNotAllowed {
			var body struct {
				Code string `json:"code"`
			}
			if json.Unmarshal([]byte(se.Body), &body) == nil && body.Code == codeNoSuchBot {
				return errNoSuchBot
			}
			return errBotHomeTooOld
		}
		if se.Status == http.StatusTooManyRequests {
			return &spaces.OriginError{Status: se.Status, Message: "the instance this bot runs on is busy - try again later"}
		}
	}
	if errors.Is(err, ErrPeerNotAllowed) || (se != nil && se.Status == http.StatusForbidden) {
		return &spaces.OriginError{Status: http.StatusForbidden, Message: ErrPeerNotAllowed.Error()}
	}
	logger.Err("federation", err, map[string]any{"peer": home, "path": path})
	return &spaces.OriginError{Status: http.StatusBadGateway, Message: "the instance this bot runs on could not be reached"}
}

// RemoteApplication is oauth.RemoteApps: a public bot of another instance and the
// application behind it, with the bot as this instance's shadow of it.
func (s *Service) RemoteApplication(ctx context.Context, home string, appID int64) (*applications.Application, *auth.User, error) {
	path := "/bots/" + id.Format(appID)
	var reply BotApplication
	if _, err := s.client.Do(ctx, home, http.MethodGet, path, nil, &reply); err != nil {
		return nil, nil, botHomeError(err, home, path)
	}
	bot, err := s.botShadow(ctx, home, reply.Bot)
	if err != nil {
		return nil, nil, err
	}
	asks := s.keepAsks(bot, &reply)
	return &applications.Application{
		ID:                 appID,
		Name:               clampText(reply.Name, applications.MaxName),
		Description:        clampText(reply.Description, applications.MaxDescription),
		Icon:               httpURLOnly(reply.Icon),
		BotUserID:          bot.ID,
		BotPublic:          true,
		InstallPermissions: asks.Permissions,
		About:              asks.About,
	}, bot, nil
}

// botShadow stores what a bot's home says about it. The home vouches only for its own bots.
func (s *Service) botShadow(ctx context.Context, home string, p Profile) (*auth.User, error) {
	if _, domain, err := ParseFID(p.FID); err != nil || domain != home || !p.Bot {
		return nil, errNoSuchBot
	}
	bot, err := s.EnsureShadow(ctx, home, p)
	if err != nil {
		return nil, err
	}
	if bot.IsDeleted() || !bot.Bot { // settledBotFlag: known here as a person
		return nil, errNoSuchBot
	}
	if s.botBlocked(ctx, bot) {
		return nil, errBotBlocked
	}
	return bot, nil
}

// ---- the space's origin ----------------------------------------------------------------------

// InstallForeignBot adds a bot of another instance than the actor's to a space hosted here
// (spaces.Federator, and the bot.install op for an actor elsewhere).
func (s *Service) InstallForeignBot(ctx context.Context, actorID, spaceID int64, home string, appID, perms int64) (int64, error) {
	// Before anyone else is asked: only someone who may add bots here can make this instance
	// call another.
	if err := s.spaceSvc.CanInstallBots(ctx, actorID, spaceID); err != nil {
		return 0, err
	}
	if s.IsLocalServer(home) {
		// This instance's own bot, added by a member who lives elsewhere.
		_, bot, err := s.publicBot(ctx, appID)
		if err != nil {
			return 0, err
		}
		if bot == nil {
			return 0, errNoSuchBot
		}
		return s.spaceSvc.InstallBot(ctx, actorID, spaceID, bot.ID, perms)
	}
	ref := SpaceRef{OriginDomain: s.fcfg.Domain, OriginSpaceID: id.Format(spaceID)}
	var reply BotAcceptReply
	if _, err := s.client.Do(ctx, home, http.MethodPost, "/bots/accept", BotAcceptRequest{Space: ref, ApplicationID: id.Format(appID)}, &reply); err != nil {
		return 0, botHomeError(err, home, "/bots/accept")
	}
	bot, err := s.botShadow(ctx, home, reply.Bot)
	if err != nil {
		return 0, err
	}
	granted, err := s.spaceSvc.InstallBot(ctx, actorID, spaceID, bot.ID, perms)
	if err != nil {
		return 0, err
	}
	// Queued behind the member relay AfterSpaceMemberAdded just sent, which the home ignores
	// when it has no copy of the space yet. The home is a peer of the space by now, so it may
	// fetch it.
	s.send(home, http.MethodPost, "/bots/installed", BotInstalledEvent{Space: ref, Bot: s.FIDOf(bot), Ticket: reply.Ticket})
	return granted, nil
}
