package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Trusting bots across instances (issue #72). What a bot asks for and says about itself comes
// from its home, over the same authenticated request as the bot itself, never from whoever
// passes it on. A report of a bot can be passed to its home, without saying whose it was. And an
// instance's administrators can block one bot of a peer here: a ban on its shadow account.

var errBotBlocked = &spaces.OriginError{Status: http.StatusForbidden, Message: "this bot is blocked on this instance"}

// BotReports is the instance module's side: reports another instance passed on.
type BotReports interface {
	FileForeignReport(ctx context.Context, domain string, bot *auth.User, reason, details string) error
}

func (s *Service) SetBotReports(r BotReports) { s.reports = r }

// SetBans makes instance bans apply to bots of other instances here.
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

const blockTTL = 5 * time.Second

// botBlocked reports whether u is another instance's bot this one's administrators blocked.
func (s *Service) botBlocked(ctx context.Context, u *auth.User) bool {
	if s.bans == nil || u == nil || !u.Bot || !u.IsRemote() {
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
		logger.Err("federation", err, map[string]any{"bot": u.ID, "stage": "blocked bot"})
		return true
	}
	s.blocked.mu.Lock()
	defer s.blocked.mu.Unlock()
	if s.blocked.m == nil || len(s.blocked.m) >= maxBotAsksCache {
		s.blocked.m = map[int64]cachedBlock{}
	}
	s.blocked.m[u.ID] = cachedBlock{blocked: blocked, until: now.Add(blockTTL)}
	return blocked
}

// BotBlocked is botBlocked for a bot known by its home's id (discover.Federator).
func (s *Service) BotBlocked(ctx context.Context, domain string, botID int64) bool {
	u, err := s.users.GetByRemote(ctx, domain, botID)
	return err == nil && s.botBlocked(ctx, u)
}

// ---- what a bot asks for -------------------------------------------------------------------------

// botAsksTTL is how long a home's answer is kept, a failure for less.
const (
	botAsksTTL      = 10 * time.Minute
	botAsksRetry    = time.Minute
	maxBotAsksCache = 5000
)

type cachedAsks struct {
	asks  *spaces.BotAsks
	err   error
	until time.Time
}

type asksCache struct {
	mu sync.Mutex
	m  map[int64]cachedAsks
}

func (c *asksCache) get(botID int64) (cachedAsks, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[botID]
	return v, ok && time.Now().Before(v.until)
}

func (c *asksCache) put(botID int64, asks *spaces.BotAsks, err error) {
	ttl := botAsksTTL
	if err != nil {
		ttl = botAsksRetry
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= maxBotAsksCache {
		c.m = map[int64]cachedAsks{}
	}
	c.m[botID] = cachedAsks{asks: asks, err: err, until: time.Now().Add(ttl)}
}

// BotAsks is what a bot of another instance asks for now, from its home.
func (s *Service) BotAsks(ctx context.Context, bot *auth.User) (*spaces.BotAsks, error) {
	if c, ok := s.asks.get(bot.ID); ok {
		return c.asks, c.err
	}
	homeID, home, err := ParseFID(s.FIDOf(bot))
	if err != nil {
		return nil, err
	}
	var reply BotApplication
	if _, err := s.client.Do(ctx, home, http.MethodGet, "/bots/"+id.Format(homeID), nil, &reply); err != nil {
		s.asks.put(bot.ID, nil, err)
		return nil, err
	}
	asks := s.keepAsks(bot, &reply)
	return asks, nil
}

func (s *Service) keepAsks(bot *auth.User, reply *BotApplication) *spaces.BotAsks {
	perms, _ := strconv.ParseInt(reply.InstallPermissions, 10, 64)
	asks := &spaces.BotAsks{Permissions: perms & permissions.AllSpace, About: applications.CleanRemoteAbout(reply.About)}
	s.asks.put(bot.ID, asks, nil)
	return asks
}

// ---- a space's bots, for a mirror's moderators ---------------------------------------------------

type manageSpaceBot struct {
	Bot        string              `json:"bot"` // FID
	ApprovedBy *Profile            `json:"approved_by,omitempty"`
	ApprovedAt *time.Time          `json:"approved_at,omitempty"`
	Granted    string              `json:"granted"`
	Known      bool                `json:"known"`
	Asks       string              `json:"asks,omitempty"`
	NewAsks    string              `json:"new_asks,omitempty"`
	About      *applications.About `json:"about,omitempty"`
	Reports    []spaces.BotReport  `json:"reports,omitempty"`
}

type manageSpaceBots struct {
	Bots []manageSpaceBot `json:"bots"`
}

type manageBotReport struct {
	Bot     string `json:"bot"` // FID
	Reason  string `json:"reason,omitempty"`
	Details string `json:"details,omitempty"`
}

func bits(v int64) string { return strconv.FormatInt(v, 10) }

func unbits(raw string) int64 {
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return v & permissions.AllSpace
}

// runBotOp is manageAt for bots.list, bot.report and bot.reports.dismiss.
func (s *Service) runBotOp(ctx context.Context, op string, actor *auth.User, spaceID int64, params json.RawMessage) (any, error) {
	if op == "bots.list" {
		list, people, err := s.spaceSvc.ListSpaceBots(ctx, actor.ID, spaceID)
		if err != nil {
			return nil, err
		}
		out := manageSpaceBots{Bots: make([]manageSpaceBot, 0, len(list))}
		for i := range list {
			b := &list[i]
			fid, err := s.fidOfLocal(ctx, b.BotID)
			if err != nil {
				continue
			}
			w := manageSpaceBot{
				Bot: fid, ApprovedAt: b.ApprovedAt, Granted: bits(b.Granted), Known: b.Known,
				Asks: bits(b.Asks), NewAsks: bits(b.NewAsks), About: b.About, Reports: b.Reports,
			}
			if u := people[b.ApprovedBy]; u != nil {
				p := s.ProfileOf(u)
				w.ApprovedBy = &p
			}
			out.Bots = append(out.Bots, w)
		}
		return out, nil
	}
	var p manageBotReport
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	botID, err := s.ResolveLocalID(ctx, p.Bot)
	if err != nil {
		return nil, errBadParams
	}
	if op == "bot.report" {
		return nil, s.spaceSvc.ReportBot(ctx, actor.ID, spaceID, botID, p.Reason, p.Details)
	}
	return nil, s.spaceSvc.DismissBotReports(ctx, actor.ID, spaceID, botID)
}

func (s *Service) askBots(ctx context.Context, origin string, spaceID int64, user *auth.User, op string, params, result any) error {
	err := s.manage(ctx, origin, spaceID, user, op, params, result)
	if isUnknownAction(err) {
		return fmt.Errorf("%w: %s at %s", spaces.ErrOriginLacksOperation, op, origin)
	}
	return err
}

func (s *Service) RemoteListBots(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]spaces.SpaceBot, map[int64]*auth.User, error) {
	var reply manageSpaceBots
	if err := s.askBots(ctx, origin, spaceID, user, "bots.list", struct{}{}, &reply); err != nil {
		return nil, nil, err
	}
	out := make([]spaces.SpaceBot, 0, len(reply.Bots))
	people := map[int64]*auth.User{}
	for _, w := range reply.Bots {
		botID, err := s.ResolveLocalID(ctx, w.Bot)
		if err != nil {
			continue
		}
		b := spaces.SpaceBot{
			BotID: botID, ApprovedAt: w.ApprovedAt, Granted: unbits(w.Granted), Known: w.Known,
			Asks: unbits(w.Asks), NewAsks: unbits(w.NewAsks), About: applications.CleanRemoteAbout(w.About), Reports: w.Reports,
		}
		if w.ApprovedBy != nil {
			if u, err := s.resolveProfile(ctx, *w.ApprovedBy, origin); err == nil {
				b.ApprovedBy, people[u.ID] = u.ID, u
			}
		}
		out = append(out, b)
	}
	return out, people, nil
}

func (s *Service) RemoteReportBot(ctx context.Context, origin string, spaceID int64, user *auth.User, botID int64, reason, details string) error {
	fid, err := s.fidOfLocal(ctx, botID)
	if err != nil {
		return err
	}
	return s.askBots(ctx, origin, spaceID, user, "bot.report", manageBotReport{Bot: fid, Reason: reason, Details: details}, nil)
}

func (s *Service) RemoteDismissBotReports(ctx context.Context, origin string, spaceID int64, user *auth.User, botID int64) error {
	fid, err := s.fidOfLocal(ctx, botID)
	if err != nil {
		return err
	}
	return s.askBots(ctx, origin, spaceID, user, "bot.reports.dismiss", manageBotReport{Bot: fid}, nil)
}

// ---- reports passed to a bot's home ----------------------------------------------------------------

// BotReportEvent: POST /bots/report - someone on the requesting instance reported a bot of this
// one and agreed to it being passed on. Who they are is not in it.
type BotReportEvent struct {
	Bot     string `json:"bot"` // FID
	Reason  string `json:"reason"`
	Details string `json:"details,omitempty"`
}

// ForwardBotReport passes a report to the bot's home; it waits in the outbox while that is away.
func (s *Service) ForwardBotReport(bot *auth.User, reason, details string) {
	s.send(bot.HomeDomain, http.MethodPost, "/bots/report", BotReportEvent{Bot: s.FIDOf(bot), Reason: reason, Details: details})
}

// BotReport POST /bots/report.
func (h *Handler) BotReport(c fiber.Ctx) error {
	var body BotReportEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	botID, domain, err := ParseFID(body.Bot)
	if err != nil || !h.svc.IsLocalServer(domain) || h.svc.reports == nil {
		return noSuchBot(c)
	}
	bot, err := h.svc.users.GetByID(c.Context(), botID)
	if err != nil {
		return fail(c, err, nil)
	}
	if bot == nil || !bot.Bot || bot.IsRemote() || bot.IsDeleted() {
		return noSuchBot(c)
	}
	if err := h.svc.reports.FileForeignReport(c.Context(), RequesterDomain(c), bot, body.Reason, body.Details); err != nil {
		if errors.Is(err, spaces.ErrInvalidBotReport) {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		return fail(c, err, map[string]any{"peer": RequesterDomain(c)})
	}
	return c.SendStatus(http.StatusNoContent)
}
