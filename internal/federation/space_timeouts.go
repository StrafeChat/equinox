package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Timeouts across instances (spaces/service_timeouts.go). The origin decides, and holds everyone
// to them. A mirror keeps those of its own people, so that they are told and are refused before
// asking; about anyone else it only tells its moderators, and stores nothing.
//
// A mirror's moderators use the timeout.* operations of /spaces/manage, and member.tempban for a
// ban that lifts itself: an operation of its own, because an origin that does not know such bans
// would take a duration on member.ban for a ban that stays.

// SpaceTimeoutEvent: POST /spaces/timeouts - someone was timed out, or, without Until, is not any
// more. By, Reason and CreatedAt are there only for an instance with a moderator who can time
// people out.
type SpaceTimeoutEvent struct {
	Space     SpaceRef   `json:"space"`
	User      string     `json:"user"`
	Until     *time.Time `json:"until,omitempty"`
	By        string     `json:"by,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// SpaceTimeoutWire is one of the asking instance's own people in a snapshot.
type SpaceTimeoutWire struct {
	User  string    `json:"user"`
	Until time.Time `json:"until"`
}

// manageTimed is timeout.set, timeout.end (User alone) and member.tempban.
type manageTimed struct {
	User     string `json:"user"`
	Duration int64  `json:"duration,omitempty"` // seconds
	Reason   string `json:"reason,omitempty"`
}

type manageTimeout struct {
	User      Profile   `json:"user"`
	By        *Profile  `json:"by,omitempty"`
	Until     time.Time `json:"until"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type manageTimeouts struct {
	Timeouts []manageTimeout `json:"timeouts"`
}

// ---- origin side ----------------------------------------------------------------------------

func (s *Service) AfterTimeoutChanged(ctx context.Context, t *spaces.Timeout, staff []int64) {
	peers := s.spacePeers(ctx, t.SpaceID)
	if len(peers) == 0 {
		return
	}
	users, err := s.users.GetByIDs(ctx, append([]int64{t.UserID, t.ByID}, staff...))
	if err != nil {
		logger.Err("federation", err, map[string]any{"space_id": t.SpaceID, "stage": "timeout"})
		return
	}
	var person, by *auth.User
	domains := map[string]struct{}{}
	for _, u := range users {
		if u == nil {
			continue
		}
		if u.ID == t.UserID {
			person = u
			continue
		}
		if u.ID == t.ByID {
			by = u
		}
		if _, ok := peers[u.HomeDomain]; ok && u.IsRemote() {
			domains[u.HomeDomain] = struct{}{}
		}
	}
	if person == nil {
		return
	}
	ev := SpaceTimeoutEvent{Space: s.spaceRef(ctx, t.SpaceID), User: s.FIDOf(person)}
	if !t.Until.IsZero() {
		ev.Until = &t.Until
	}
	if _, ok := peers[person.HomeDomain]; ok && person.IsRemote() {
		if _, full := domains[person.HomeDomain]; !full {
			s.fanOut(ctx, map[string]struct{}{person.HomeDomain: {}}, http.MethodPost, "/spaces/timeouts", ev)
		}
	}
	if ev.Until != nil {
		ev.Reason, ev.CreatedAt = t.Reason, &t.CreatedAt
		if by != nil {
			ev.By = s.FIDOf(by)
		}
	}
	s.fanOut(ctx, domains, http.MethodPost, "/spaces/timeouts", ev)
}

// snapshotTimeouts is which of peer's people are timed out, nil when that cannot be told.
func (s *Service) snapshotTimeouts(ctx context.Context, spaceID int64, peer string) *[]SpaceTimeoutWire {
	list, err := s.spaceSvc.HostedTimeouts(ctx, spaceID)
	if err == nil {
		out := []SpaceTimeoutWire{}
		until := make(map[int64]time.Time, len(list))
		ids := make([]int64, 0, len(list))
		for _, t := range list {
			until[t.UserID] = t.Until
			ids = append(ids, t.UserID)
		}
		if len(ids) == 0 {
			return &out
		}
		var users []*auth.User
		if users, err = s.users.GetByIDs(ctx, ids); err == nil {
			for _, u := range users {
				if u != nil && u.IsRemote() && u.HomeDomain == peer {
					out = append(out, SpaceTimeoutWire{User: s.FIDOf(u), Until: until[u.ID]})
				}
			}
			return &out
		}
	}
	logger.Err("federation", err, map[string]any{"space_id": spaceID, "stage": "snapshot timeouts"})
	return nil
}

// runTimeoutOp is runSpaceOp for timeout.* and member.tempban, at the origin.
func (s *Service) runTimeoutOp(ctx context.Context, op string, actor *auth.User, spaceID int64, params json.RawMessage) (any, error) {
	if op == "timeout.list" {
		list, users, err := s.spaceSvc.ListTimeouts(ctx, actor.ID, spaceID)
		if err != nil {
			return nil, err
		}
		out := manageTimeouts{Timeouts: make([]manageTimeout, 0, len(list))}
		for i := range list {
			if u := users[list[i].UserID]; u != nil {
				out.Timeouts = append(out.Timeouts, s.timeoutWire(&list[i], u, users[list[i].ByID]))
			}
		}
		return out, nil
	}
	var p manageTimed
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	target, err := s.ResolveLocalID(ctx, p.User)
	if err != nil {
		return nil, err
	}
	d := spaces.Seconds(p.Duration)
	switch op {
	case "timeout.set":
		t, err := s.spaceSvc.TimeOutMember(ctx, actor.ID, spaceID, target, d, p.Reason)
		if err != nil {
			return nil, err
		}
		u, err := s.users.GetByID(ctx, target)
		if err != nil || u == nil {
			return nil, errors.Join(err, ErrRemoteUserNotFound)
		}
		return s.timeoutWire(t, u, actor), nil
	case "timeout.end":
		return nil, s.spaceSvc.EndTimeout(ctx, actor.ID, spaceID, target)
	case "member.tempban":
		if d == 0 {
			return nil, spaces.ErrInvalidBanDuration
		}
		return nil, s.spaceSvc.BanMember(ctx, actor.ID, spaceID, target, d, p.Reason)
	}
	return nil, errUnknownAction
}

func (s *Service) timeoutWire(t *spaces.Timeout, u, by *auth.User) manageTimeout {
	w := manageTimeout{User: s.ProfileOf(u), Until: t.Until, Reason: t.Reason, CreatedAt: t.CreatedAt}
	if by != nil {
		p := s.ProfileOf(by)
		w.By = &p
	}
	return w
}

// ---- mirror side ----------------------------------------------------------------------------

func (s *Service) applySpaceTimeout(ctx context.Context, m *SpaceMapping, body SpaceTimeoutEvent) error {
	uid, err := s.ResolveLocalID(ctx, body.User)
	if err != nil {
		return nil // never known here: nobody to tell about
	}
	_, home, err := ParseFID(body.User)
	if err != nil {
		return err
	}
	t := &spaces.Timeout{SpaceID: m.SpaceID, UserID: uid, Reason: body.Reason}
	if body.Until != nil {
		t.Until = body.Until.UTC()
	}
	if body.CreatedAt != nil {
		t.CreatedAt = body.CreatedAt.UTC()
	}
	if body.By != "" {
		if by, err := s.ResolveLocalID(ctx, body.By); err == nil {
			t.ByID = by
		}
	}
	return s.spaceSvc.ApplyMirrorTimeout(ctx, t, s.IsLocalServer(home))
}

func (s *Service) applySnapshotTimeouts(ctx context.Context, origin string, spaceID int64, wire *[]SpaceTimeoutWire, asked time.Time) {
	if wire == nil {
		return
	}
	var list []spaces.Timeout
	for _, w := range *wire {
		_, home, err := ParseFID(w.User)
		if err != nil || !s.IsLocalServer(home) {
			continue
		}
		if uid, err := s.ResolveLocalID(ctx, w.User); err == nil {
			list = append(list, spaces.Timeout{UserID: uid, Until: w.Until.UTC()})
		}
	}
	if err := s.spaceSvc.ReplaceMirrorTimeouts(ctx, spaceID, list, asked); err != nil {
		logger.Err("federation", err, map[string]any{"peer": origin, "space_id": spaceID, "stage": "apply timeouts"})
	}
}

// askTimed runs one of the operations at the origin; targetID 0 names nobody.
func (s *Service) askTimed(ctx context.Context, origin string, spaceID int64, user *auth.User, op string, targetID int64, d time.Duration, reason string, result any) error {
	p := manageTimed{Duration: int64(d / time.Second), Reason: reason}
	if targetID != 0 {
		fid, err := s.fidOfLocal(ctx, targetID)
		if err != nil {
			return err
		}
		p.User = fid
	}
	err := s.manage(ctx, origin, spaceID, user, op, p, result)
	if isUnknownAction(err) {
		return fmt.Errorf("%w: %s at %s", spaces.ErrOriginLacksOperation, op, origin)
	}
	return err
}

func (s *Service) RemoteTimeout(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64, d time.Duration, reason string) (*spaces.Timeout, error) {
	var res manageTimeout
	if err := s.askTimed(ctx, origin, spaceID, user, "timeout.set", targetID, d, reason, &res); err != nil {
		return nil, err
	}
	return &spaces.Timeout{
		SpaceID: spaceID, UserID: targetID, Until: res.Until, ByID: user.ID,
		Reason: clampText(res.Reason, spaces.MaxBanReasonRunes), CreatedAt: res.CreatedAt,
	}, nil
}

func (s *Service) RemoteEndTimeout(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64) error {
	return s.askTimed(ctx, origin, spaceID, user, "timeout.end", targetID, 0, "", nil)
}

func (s *Service) RemoteTempBan(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64, d time.Duration, reason string) error {
	return s.askTimed(ctx, origin, spaceID, user, "member.tempban", targetID, d, reason, nil)
}

func (s *Service) RemoteListTimeouts(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]spaces.Timeout, map[int64]*auth.User, error) {
	var res manageTimeouts
	if err := s.askTimed(ctx, origin, spaceID, user, "timeout.list", 0, 0, "", &res); err != nil {
		return nil, nil, err
	}
	list, users := make([]spaces.Timeout, 0, len(res.Timeouts)), map[int64]*auth.User{}
	for _, w := range res.Timeouts {
		u, err := s.resolveProfile(ctx, w.User, origin)
		if err != nil {
			continue
		}
		users[u.ID] = u
		t := spaces.Timeout{
			SpaceID: spaceID, UserID: u.ID, Until: w.Until,
			Reason: clampText(w.Reason, spaces.MaxBanReasonRunes), CreatedAt: w.CreatedAt,
		}
		if w.By != nil {
			if by, err := s.resolveProfile(ctx, *w.By, origin); err == nil {
				users[by.ID] = by
				t.ByID = by.ID
			}
		}
		list = append(list, t)
	}
	return list, users, nil
}

// SpaceTimeouts POST /spaces/timeouts.
func (h *Handler) SpaceTimeouts(c fiber.Ctx) error {
	var body SpaceTimeoutEvent
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	m, err := h.mirrorFor(c, body.Space)
	if err != nil {
		return spaceFail(c, err, nil)
	}
	return h.applied(c, m, h.svc.applySpaceTimeout(c.Context(), m, body))
}
