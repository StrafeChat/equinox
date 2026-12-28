package spaces

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Timeouts: for a while, a member keeps nothing but reading. What they may see does not change,
// so nothing about visibility (roomPermissions, ViewersOf) knows of timeouts; the mask is laid
// over the result in EffectiveChannelPermissions and SpacePermissionBase. The owner and
// administrators cannot be timed out, and one who becomes an administrator is free at once.
//
// It ends by itself at Until: nobody is told then, every reader compares it with the clock. It
// is kept apart from the membership, so leaving and rejoining does not end it.
//
// Only the person and those who can time others out learn of it, not the whole space, and the
// person learns until when but not by whom or why, which is written for the staff (as with bans).

const (
	MinTimeout = time.Minute
	MaxTimeout = 28 * 24 * time.Hour
	// MinBan and MaxBan bound a ban that lifts itself.
	MinBan = time.Minute
	MaxBan = 366 * 24 * time.Hour
)

// timedOutPerms is all a timed-out member holds, of what they would hold otherwise.
const timedOutPerms = permissions.PermViewRoom | permissions.PermReadMessageHistory

var (
	ErrInvalidTimeout     = errors.New("a timeout lasts between one minute and 28 days")
	ErrInvalidBanDuration = errors.New("a temporary ban lasts between one minute and 366 days")
	ErrCannotTimeoutAdmin = errors.New("administrators cannot be timed out")
	ErrNotTimedOut        = errors.New("this member is not timed out")
)

// Timeout maps to space_timeouts. ByID and Reason are empty where they are not known: an
// instance with a copy of the space is told only until when, about its own people.
type Timeout struct {
	SpaceID   int64
	UserID    int64
	Until     time.Time
	ByID      int64
	Reason    string
	CreatedAt time.Time
}

// timeoutFederator is the timeouts half of the Federator.
type timeoutFederator interface {
	RemoteTimeout(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64, d time.Duration, reason string) (*Timeout, error)
	RemoteEndTimeout(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64) error
	RemoteListTimeouts(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]Timeout, map[int64]*auth.User, error)
	RemoteTempBan(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64, d time.Duration, reason string) error
	// AfterTimeoutChanged tells the instance of the person, and those with a moderator who can
	// time people out (staff). t.Until is zero when it was ended.
	AfterTimeoutChanged(ctx context.Context, t *Timeout, staff []int64)
}

func cleanReason(reason string) string {
	reason = strings.TrimSpace(strings.ToValidUTF8(reason, ""))
	if r := []rune(reason); len(r) > MaxBanReasonRunes {
		reason = string(r[:MaxBanReasonRunes])
	}
	return reason
}

// TimedOutUntil is when someone's timeout in a space ends, zero without one. For the owner and
// administrators it says nothing: ask what they may do instead.
func (s *Service) TimedOutUntil(ctx context.Context, spaceID, userID int64) (time.Time, error) {
	if s.timeouts == nil {
		return time.Time{}, nil
	}
	t, err := s.timeouts.GetTimeout(ctx, spaceID, userID)
	if err != nil || t == nil {
		return time.Time{}, err
	}
	return t.Until, nil
}

// AttachOwnTimeout says on a space's map until when its reader is timed out there, if they are.
func (s *Service) AttachOwnTimeout(ctx context.Context, m map[string]interface{}, spaceID, userID int64) {
	until, err := s.TimedOutUntil(ctx, spaceID, userID)
	if err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "stage": "own timeout"})
	} else if !until.IsZero() {
		m["timed_out_until"] = until
	}
}

// IsTimedOut is whether a member is held to reading now.
func (s *Service) IsTimedOut(ctx context.Context, spaceID, userID int64) (bool, error) {
	until, err := s.TimedOutUntil(ctx, spaceID, userID)
	if err != nil || until.IsZero() {
		return false, err
	}
	base, err := s.SpacePermissionBase(ctx, userID, spaceID)
	if err != nil {
		return false, err
	}
	return !permissions.Has(base, permissions.PermAdministrator), nil
}

// underTimeout is perms as the member holds them now. It fails closed. Not for the owner or an
// administrator.
func (s *Service) underTimeout(ctx context.Context, spaceID, userID, perms int64) (int64, error) {
	until, err := s.TimedOutUntil(ctx, spaceID, userID)
	if err != nil {
		return 0, err
	}
	if !until.IsZero() {
		perms &= timedOutPerms
	}
	return perms, nil
}

// TimeOutMember holds a member to reading for d, from now; one who is timed out already gets
// the new time. Requires Time Out Members and a rank above theirs.
func (s *Service) TimeOutMember(ctx context.Context, actorID, spaceID, targetID int64, d time.Duration, reason string) (*Timeout, error) {
	if d < MinTimeout || d > MaxTimeout {
		return nil, ErrInvalidTimeout
	}
	reason = cleanReason(reason)
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteTimeout(ctx, origin, spaceID, actor, targetID, d, reason)
	}
	if err := s.assertCanTimeout(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	if err := s.canModerateMember(ctx, spaceID, actorID, targetID, permissions.PermTimeoutMembers); err != nil {
		if errors.Is(err, ErrNotMember) {
			return nil, ErrMemberNotFound
		}
		return nil, err
	}
	base, err := s.SpacePermissionBase(ctx, targetID, spaceID)
	if err != nil {
		if errors.Is(err, ErrNotMember) {
			err = ErrMemberNotFound
		}
		return nil, err
	}
	if permissions.Has(base, permissions.PermAdministrator) {
		return nil, ErrCannotTimeoutAdmin
	}
	was, err := s.TimedOutUntil(ctx, spaceID, targetID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	t := &Timeout{SpaceID: spaceID, UserID: targetID, Until: now.Add(d), ByID: actorID, Reason: reason, CreatedAt: now}
	if err := s.timeouts.PutTimeout(ctx, t); err != nil {
		return nil, err
	}
	until := change{New: t.Until}
	if !was.IsZero() {
		until.Old = was
	}
	s.audit(ctx, spaceID, actorID, AuditMemberTimeout, id.Format(targetID), map[string]change{"until": until}, reason)
	s.timeoutChanged(ctx, t)
	return t, nil
}

// EndTimeout ends a member's timeout early, or that of someone who left. The rank it takes is
// the one it takes to time them out.
func (s *Service) EndTimeout(ctx context.Context, actorID, spaceID, targetID int64) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteEndTimeout(ctx, origin, spaceID, actor, targetID)
	}
	if err := s.assertCanTimeout(ctx, actorID, spaceID); err != nil {
		return err
	}
	if err := s.canModerateMember(ctx, spaceID, actorID, targetID, permissions.PermTimeoutMembers); err != nil && !errors.Is(err, ErrNotMember) {
		return err
	}
	was, err := s.TimedOutUntil(ctx, spaceID, targetID)
	if err != nil {
		return err
	}
	if was.IsZero() {
		return ErrNotTimedOut
	}
	if err := s.timeouts.DeleteTimeout(ctx, spaceID, targetID); err != nil {
		return err
	}
	s.audit(ctx, spaceID, actorID, AuditMemberTimeoutEnd, id.Format(targetID), map[string]change{"until": {Old: was}}, "")
	s.timeoutChanged(ctx, &Timeout{SpaceID: spaceID, UserID: targetID})
	return nil
}

// ListTimeouts is who is timed out in a space, and the people it names. Requires Time Out
// Members.
func (s *Service) ListTimeouts(ctx context.Context, actorID, spaceID int64) ([]Timeout, map[int64]*auth.User, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	} else if origin != "" {
		return s.fed.RemoteListTimeouts(ctx, origin, spaceID, actor)
	}
	if err := s.assertCanTimeout(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	}
	list, err := s.timeouts.ListTimeouts(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	var ids []int64
	for _, t := range list {
		ids = append(ids, t.UserID, t.ByID)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	users := make(map[int64]*auth.User, len(ids))
	if len(ids) > 0 {
		found, err := s.userRepo.GetByIDs(ctx, ids)
		if err != nil {
			return nil, nil, err
		}
		for _, u := range found {
			if u != nil {
				users[u.ID] = u
			}
		}
	}
	return list, users, nil
}

func (s *Service) assertCanTimeout(ctx context.Context, actorID, spaceID int64) error {
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if !permissions.Has(base, permissions.PermTimeoutMembers) {
		return ErrMissingPerm
	}
	return nil
}

// timeoutStaff is the members who can time others out now.
func (s *Service) timeoutStaff(ctx context.Context, spaceID int64) ([]int64, error) {
	snap, err := s.permissionSnapshot(ctx, spaceID, 0)
	if err != nil {
		return nil, err
	}
	members, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	held, err := s.timeouts.ListTimeouts(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	bases := snap.memberBases(members)
	var out []int64
	for i, m := range members {
		if permissions.Has(bases[i], permissions.PermTimeoutMembers) && slices.ContainsFunc(held, func(t Timeout) bool { return t.UserID == m.UserID }) {
			bases[i] &^= permissions.PermTimeoutMembers
		}
		if m.UserID == snap.OwnerID || bases[i]&(permissions.PermTimeoutMembers|permissions.PermAdministrator) != 0 {
			out = append(out, m.UserID)
		}
	}
	return out, nil
}

// timeoutChanged tells whom it concerns, and has voice let go of the person or take them back.
func (s *Service) timeoutChanged(ctx context.Context, t *Timeout) {
	staff, err := s.timeoutStaff(ctx, t.SpaceID)
	if err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": t.SpaceID, "stage": "timeout staff"})
	}
	s.publishTimeout(ctx, t, staff)
	s.permissionsChanged(ctx, t.SpaceID)
	if s.fed != nil {
		s.fed.AfterTimeoutChanged(ctx, t, staff)
	}
}

func (s *Service) publishTimeout(ctx context.Context, t *Timeout, staff []int64) {
	if s.redis == nil {
		return
	}
	sc := stargate.InSpace(t.SpaceID)
	about := func() map[string]interface{} {
		m := map[string]interface{}{"space_id": id.Format(t.SpaceID), "user_id": id.Format(t.UserID), "until": nil}
		if !t.Until.IsZero() {
			m["until"] = t.Until
		}
		return m
	}
	stargate.PublishToUserIn(ctx, s.redis, t.UserID, sc, "SPACE_TIMEOUT_UPDATE", about(), s.stargateRegion())
	staff = slices.DeleteFunc(slices.Clone(staff), func(uid int64) bool { return uid == t.UserID })
	if len(staff) == 0 {
		return
	}
	full := about()
	if !t.Until.IsZero() {
		full["reason"], full["created_at"] = t.Reason, t.CreatedAt
		if t.ByID != 0 {
			full["by"] = id.Format(t.ByID)
		}
	}
	stargate.PublishToUsersIn(ctx, s.redis, staff, sc, "SPACE_TIMEOUT_UPDATE", full, s.stargateRegion())
}

// ---- a mirror's copy ------------------------------------------------------------------------

// ApplyMirrorTimeout takes what the origin said about one person. own says they live here: only
// then is it kept, and only until when. This instance's moderators hear the rest.
func (s *Service) ApplyMirrorTimeout(ctx context.Context, t *Timeout, own bool) error {
	t.Reason = cleanReason(t.Reason)
	if own {
		var err error
		if t.Until.After(time.Now()) {
			err = s.timeouts.PutTimeout(ctx, &Timeout{SpaceID: t.SpaceID, UserID: t.UserID, Until: t.Until, CreatedAt: time.Now().UTC()})
		} else {
			err = s.timeouts.DeleteTimeout(ctx, t.SpaceID, t.UserID)
		}
		if err != nil {
			return err
		}
	}
	staff, err := s.timeoutStaff(ctx, t.SpaceID)
	if err != nil {
		return err
	}
	s.publishTimeout(ctx, t, staff)
	return nil
}

// HostedTimeouts is every timeout in a space, for the federation module.
func (s *Service) HostedTimeouts(ctx context.Context, spaceID int64) ([]Timeout, error) {
	if s.timeouts == nil {
		return nil, nil
	}
	return s.timeouts.ListTimeouts(ctx, spaceID)
}

// ReplaceMirrorTimeouts makes the timeouts kept here those the origin listed in a snapshot, but
// for what a relay brought after it was asked for.
func (s *Service) ReplaceMirrorTimeouts(ctx context.Context, spaceID int64, list []Timeout, asked time.Time) error {
	have, err := s.timeouts.ListTimeouts(ctx, spaceID)
	if err != nil {
		return err
	}
	was, newer := make(map[int64]time.Time, len(have)), map[int64]bool{}
	for _, t := range have {
		if t.CreatedAt.After(asked) {
			newer[t.UserID] = true
		} else {
			was[t.UserID] = t.Until
		}
	}
	for i := range list {
		t := list[i]
		t.SpaceID = spaceID
		before, known := was[t.UserID]
		delete(was, t.UserID)
		if newer[t.UserID] || known && before.Equal(t.Until) {
			continue
		}
		if err := s.ApplyMirrorTimeout(ctx, &t, true); err != nil {
			return err
		}
	}
	for uid := range was {
		if err := s.ApplyMirrorTimeout(ctx, &Timeout{SpaceID: spaceID, UserID: uid}, true); err != nil {
			return err
		}
	}
	return nil
}
