package spaces

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gocql/gocql"
	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/safego"
)

// What the people running a space know about the bots in it (issue #72): what they approved,
// what each bot asks for now, what it says about itself, and what members reported. A bot never
// holds more than someone here granted it, so one that starts to ask for more only shows as
// asking. The space's origin keeps all of it; a mirror's members ask the origin.

// MaxBotReportDetails caps what a member writes about a bot.
const MaxBotReportDetails = 2000

// maxBotReports is how many reports of one bot are shown, the newest.
const maxBotReports = 50

var ErrInvalidBotReport = errors.New("invalid report")

// BotAsks is what a bot asks for today, from the instance it lives on.
type BotAsks struct {
	Permissions int64
	About       *applications.About
}

// BotDirectory reads bots' applications, here or at their homes. An error means it is not known.
type BotDirectory interface {
	BotAsks(ctx context.Context, bot *auth.User) (*BotAsks, error)
}

// SetBotDirectory wires what bots ask for in; without it nothing is recorded or shown of that.
func (s *Service) SetBotDirectory(d BotDirectory) { s.bots = d }

// BotInstall is what was approved for a bot in a space.
type BotInstall struct {
	BotID      int64
	ApprovedBy int64 // 0 for a bot added before this was recorded
	ApprovedAt *time.Time
	Asked      int64
}

// BotReport is a member's report, without who made it: that is not shown to anyone here.
type BotReport struct {
	Reason    string    `json:"reason"`
	Details   string    `json:"details"`
	CreatedAt time.Time `json:"created_at"`
}

// SpaceBot is one bot of a space, for those who manage it.
type SpaceBot struct {
	BotID      int64
	ApprovedBy int64
	ApprovedAt *time.Time
	Granted    int64
	// Known is whether its instance said what it asks for; the next three are empty otherwise.
	Known   bool
	Asks    int64
	NewAsks int64 // asked for since it was last approved, and not granted
	About   *applications.About
	Reports []BotReport
}

// BotTrustStore keeps installs and reports.
type BotTrustStore interface {
	ListBotInstalls(ctx context.Context, spaceID int64) (map[int64]BotInstall, error)
	PutBotInstall(ctx context.Context, spaceID int64, in BotInstall) error
	ListBotReports(ctx context.Context, spaceID int64) (map[int64][]BotReport, error)
	PutBotReport(ctx context.Context, spaceID, botID, reporterID int64, r BotReport) error
	DeleteBotReports(ctx context.Context, spaceID, botID int64) error
	ForgetBot(ctx context.Context, spaceID, botID int64) error
	ForgetSpaceBots(ctx context.Context, spaceID int64) error
}

func (r *repo) ListBotInstalls(ctx context.Context, spaceID int64) (map[int64]BotInstall, error) {
	iter := r.cql(ctx, "SELECT bot_id, approved_by, approved_at, asked FROM space_bot_installs WHERE space_id = ?", spaceID).Iter()
	out := map[int64]BotInstall{}
	for {
		var in BotInstall // fresh each time: a null approved_at must not keep the last row's
		if !iter.Scan(&in.BotID, &in.ApprovedBy, &in.ApprovedAt, &in.Asked) {
			break
		}
		out[in.BotID] = in
	}
	return out, iter.Close()
}

func (r *repo) PutBotInstall(ctx context.Context, spaceID int64, in BotInstall) error {
	return r.cql(ctx, "INSERT INTO space_bot_installs (space_id, bot_id, approved_by, approved_at, asked) VALUES (?, ?, ?, ?, ?)",
		spaceID, in.BotID, in.ApprovedBy, in.ApprovedAt, in.Asked).Exec()
}

func (r *repo) ListBotReports(ctx context.Context, spaceID int64) (map[int64][]BotReport, error) {
	iter := r.cql(ctx, "SELECT bot_id, reason, details, created_at FROM space_bot_reports WHERE space_id = ?", spaceID).Iter()
	out := map[int64][]BotReport{}
	var botID int64
	var rep BotReport
	for iter.Scan(&botID, &rep.Reason, &rep.Details, &rep.CreatedAt) {
		out[botID] = append(out[botID], rep)
	}
	return out, iter.Close()
}

func (r *repo) PutBotReport(ctx context.Context, spaceID, botID, reporterID int64, rep BotReport) error {
	return r.cql(ctx, "INSERT INTO space_bot_reports (space_id, bot_id, reporter_id, reason, details, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		spaceID, botID, reporterID, rep.Reason, rep.Details, rep.CreatedAt).Exec()
}

func (r *repo) DeleteBotReports(ctx context.Context, spaceID, botID int64) error {
	return r.cql(ctx, "DELETE FROM space_bot_reports WHERE space_id = ? AND bot_id = ?", spaceID, botID).Exec()
}

func (r *repo) ForgetBot(ctx context.Context, spaceID, botID int64) error {
	b := r.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.Query("DELETE FROM space_bot_installs WHERE space_id = ? AND bot_id = ?", spaceID, botID)
	b.Query("DELETE FROM space_bot_reports WHERE space_id = ? AND bot_id = ?", spaceID, botID)
	return r.session.Session.ExecuteBatch(b)
}

func (r *repo) ForgetSpaceBots(ctx context.Context, spaceID int64) error {
	b := r.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.Query("DELETE FROM space_bot_installs WHERE space_id = ?", spaceID)
	b.Query("DELETE FROM space_bot_reports WHERE space_id = ?", spaceID)
	return r.session.Session.ExecuteBatch(b)
}

// botTrustFederator is this file's part of the Federator: the same for a space hosted elsewhere.
type botTrustFederator interface {
	RemoteListBots(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]SpaceBot, map[int64]*auth.User, error)
	RemoteReportBot(ctx context.Context, origin string, spaceID int64, user *auth.User, botID int64, reason, details string) error
	RemoteDismissBotReports(ctx context.Context, origin string, spaceID int64, user *auth.User, botID int64) error
}

// asksOf is what a bot asks for now, nil when its instance does not say.
func (s *Service) asksOf(ctx context.Context, bot *auth.User) *BotAsks {
	if s.bots == nil || bot == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	asks, err := s.bots.BotAsks(ctx, bot)
	if err != nil {
		return nil
	}
	return asks
}

// recordInstall keeps what the bot asked for when actorID approved it. perms is what they were
// ready to grant, which a link may have asked for beyond the bot's own defaults.
func (s *Service) recordInstall(ctx context.Context, actorID, spaceID int64, bot *auth.User, perms int64) {
	if s.trust == nil {
		return
	}
	now := time.Now().UTC()
	in := BotInstall{BotID: bot.ID, ApprovedBy: actorID, ApprovedAt: &now, Asked: perms & permissions.AllSpace}
	if asks := s.asksOf(ctx, bot); asks != nil {
		in.Asked |= asks.Permissions
	}
	if err := s.trust.PutBotInstall(ctx, spaceID, in); err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "bot": bot.ID, "stage": "record install"})
	}
}

// botGrant is the permissions a bot's own role carries.
func botGrant(roles []SpaceRole, botID int64) int64 {
	for i := range roles {
		if roles[i].BotID == botID {
			return roles[i].Permissions
		}
	}
	return 0
}

// ListSpaceBots is the bots of a space with what is known of each, for someone with Manage
// Space, and the people who approved them.
func (s *Service) ListSpaceBots(ctx context.Context, actorID, spaceID int64) ([]SpaceBot, map[int64]*auth.User, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	} else if origin != "" {
		return s.fed.RemoteListBots(ctx, origin, spaceID, actor)
	}
	if _, err := s.CanManageCommands(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	}
	if s.trust == nil {
		return []SpaceBot{}, nil, nil
	}
	ids, err := s.readSpaceBots(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	bots, err := s.userRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	roles, err := s.repo.ListSpaceRoles(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	installs, err := s.trust.ListBotInstalls(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	reports, err := s.trust.ListBotReports(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	asks := make([]*BotAsks, len(bots))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, bot := range bots {
		wg.Add(1)
		slots <- struct{}{}
		go safego.Run("spaces", func() {
			defer wg.Done()
			defer func() { <-slots }()
			asks[i] = s.asksOf(ctx, bot)
		})
	}
	wg.Wait()
	out := make([]SpaceBot, 0, len(bots))
	var approvers []int64
	for i, bot := range bots {
		if bot == nil {
			continue
		}
		in, recorded := installs[bot.ID]
		b := SpaceBot{BotID: bot.ID, ApprovedBy: in.ApprovedBy, ApprovedAt: in.ApprovedAt, Granted: botGrant(roles, bot.ID), Reports: reports[bot.ID]}
		slices.SortFunc(b.Reports, func(x, y BotReport) int { return y.CreatedAt.Compare(x.CreatedAt) })
		b.Reports = b.Reports[:min(len(b.Reports), maxBotReports)]
		if a := asks[i]; a != nil {
			b.Known, b.Asks, b.About = true, a.Permissions, a.About
			if !recorded {
				// Added before approvals were recorded: what it asks for today is where counting
				// starts, or its next change would never show.
				in = BotInstall{BotID: bot.ID, Asked: a.Permissions}
				if err := s.trust.PutBotInstall(ctx, spaceID, in); err != nil {
					logger.Err("spaces", err, map[string]any{"space_id": spaceID, "bot": bot.ID, "stage": "record install"})
				}
			}
			if !permissions.Has(b.Granted, permissions.PermAdministrator) {
				b.NewAsks = a.Permissions &^ in.Asked &^ b.Granted
			}
		}
		if b.ApprovedBy != 0 {
			approvers = append(approvers, b.ApprovedBy)
		}
		out = append(out, b)
	}
	people := map[int64]*auth.User{}
	if len(approvers) > 0 {
		list, err := s.userRepo.GetByIDs(ctx, approvers)
		if err != nil {
			return nil, nil, err
		}
		for _, u := range list {
			if u != nil {
				people[u.ID] = u
			}
		}
	}
	return out, people, nil
}

// ReportBot tells the people running a space about a bot in it. The reporter must be in the
// space; reporting the same bot again replaces what they said.
func (s *Service) ReportBot(ctx context.Context, reporterID, spaceID, botID int64, reason, details string) error {
	details = strings.TrimSpace(details)
	if reason == "" || len(reason) > 32 || utf8.RuneCountInString(details) > MaxBotReportDetails {
		return ErrInvalidBotReport
	}
	if origin, actor, err := s.remoteSpace(ctx, reporterID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteReportBot(ctx, origin, spaceID, actor, botID, reason, details)
	}
	if s.trust == nil {
		return ErrInvalidBotReport
	}
	for _, uid := range []int64{reporterID, botID} {
		if ok, err := s.repo.IsMember(ctx, spaceID, uid); err != nil {
			return err
		} else if !ok {
			return ErrNotMember
		}
	}
	if bot, err := s.userRepo.GetByID(ctx, botID); err != nil {
		return err
	} else if bot == nil || !bot.Bot {
		return ErrInvalidBot
	}
	return s.trust.PutBotReport(ctx, spaceID, botID, reporterID, BotReport{Reason: reason, Details: details, CreatedAt: time.Now().UTC()})
}

// DismissBotReports drops the reports of a bot once someone with Manage Space dealt with them.
func (s *Service) DismissBotReports(ctx context.Context, actorID, spaceID, botID int64) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteDismissBotReports(ctx, origin, spaceID, actor, botID)
	}
	if _, err := s.CanManageCommands(ctx, actorID, spaceID); err != nil {
		return err
	}
	if s.trust == nil {
		return nil
	}
	if err := s.trust.DeleteBotReports(ctx, spaceID, botID); err != nil {
		return err
	}
	s.audit(ctx, spaceID, actorID, AuditBotReportsDismiss, id.Format(botID), nil, "")
	return nil
}

// forgetBot drops what was kept about a bot that is leaving.
func (s *Service) forgetBot(ctx context.Context, spaceID, userID int64) {
	if s.trust == nil {
		return
	}
	if u, err := s.userRepo.GetByID(ctx, userID); err == nil && u != nil && !u.Bot {
		return
	}
	if err := s.trust.ForgetBot(ctx, spaceID, userID); err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "bot": userID, "stage": "forget bot"})
	}
}

// RemoveEverywhere takes a bot, or a person of another instance, out of every space hosted here,
// for the instance's administrators: their decision, so the space's log names no person of the
// space. A space the person owns keeps them: nobody else could be given it here.
func (s *Service) RemoveEverywhere(ctx context.Context, userID int64, reason string) error {
	u, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	if u == nil {
		return ErrNotMember
	}
	action := AuditMemberBlocked
	if u.Bot {
		action = AuditBotBlocked
	}
	var failed error
	for _, spaceID := range slices.Clone(u.Spaces) {
		if s.mirrorOrigin(ctx, spaceID) != "" {
			continue // its origin decides who is in it
		}
		sp, err := s.repo.GetByID(ctx, spaceID)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		if sp == nil || sp.OwnerID == userID {
			continue
		}
		if ok, err := s.repo.IsMember(ctx, spaceID, userID); err != nil {
			failed = errors.Join(failed, err)
			continue
		} else if !ok {
			continue
		}
		if err := s.removeMemberRow(ctx, spaceID, userID, nil); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		s.afterMemberRemoved(ctx, spaceID, userID, "kicked")
		s.audit(ctx, spaceID, 0, action, id.Format(userID), nil, reason)
		s.announceLeave(ctx, spaceID, userID, "kicked")
		s.fedMemberRemoved(ctx, spaceID, userID, "kicked")
	}
	return failed
}

// ---- over HTTP ----------------------------------------------------------------------------------

// ListBots GET /spaces/:id/bots
func (h *Handler) ListBots(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	list, people, err := h.svc.ListSpaceBots(c.Context(), user.ID, ids[0])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	out := make([]fiber.Map, 0, len(list))
	for i := range list {
		b := &list[i]
		m := fiber.Map{"bot_id": id.Format(b.BotID), "granted": id.Format(b.Granted), "reports": append([]BotReport{}, b.Reports...)}
		if b.ApprovedAt != nil {
			m["approved_at"] = b.ApprovedAt
		}
		if u := people[b.ApprovedBy]; u != nil {
			m["approved_by"] = userSummary(u)
		}
		if b.Known {
			m["asks"], m["new_asks"], m["about"] = id.Format(b.Asks), id.Format(b.NewAsks), b.About
		}
		out = append(out, m)
	}
	return c.JSON(out)
}

// DismissBotReports DELETE /spaces/:id/bots/:botId/reports
func (h *Handler) DismissBotReports(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "botId")
	if !ok {
		return nil
	}
	if err := h.svc.DismissBotReports(c.Context(), user.ID, ids[0], ids[1]); err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.SendStatus(http.StatusNoContent)
}
