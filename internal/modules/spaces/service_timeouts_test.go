package spaces

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

const (
	toSpace, toOwner, toMod, toPlain, toAdmin, toMod2 int64 = 100, 1, 2, 3, 4, 5
	toEveryone, toModRole, toAdminRole                int64 = 100, 200, 201
)

type timeoutRepo struct {
	*orderRepo
	rows map[int64]Timeout
	fail error
}

func (r *timeoutRepo) ListMembers(_ context.Context, spaceID int64) ([]SpaceMember, error) {
	var out []SpaceMember
	for _, m := range r.members[spaceID] {
		out = append(out, *m)
	}
	return out, nil
}

func (r *timeoutRepo) PutTimeout(_ context.Context, t *Timeout) error {
	r.rows[t.UserID] = *t
	return r.fail
}

func (r *timeoutRepo) GetTimeout(_ context.Context, _, userID int64) (*Timeout, error) {
	t, ok := r.rows[userID]
	if r.fail != nil || !ok || !t.Until.After(time.Now()) {
		return nil, r.fail
	}
	return &t, nil
}

func (r *timeoutRepo) ListTimeouts(context.Context, int64) ([]Timeout, error) {
	var out []Timeout
	for _, t := range r.rows {
		if t.Until.After(time.Now()) {
			out = append(out, t)
		}
	}
	return out, r.fail
}

func (r *timeoutRepo) DeleteTimeout(_ context.Context, _, userID int64) error {
	delete(r.rows, userID)
	return r.fail
}

func timeoutWorld() (*Service, *timeoutRepo) {
	member := func(uid int64, roles ...int64) *SpaceMember {
		return &SpaceMember{SpaceID: toSpace, UserID: uid, RoleIDs: roles, JoinedAt: time.Now()}
	}
	r := &timeoutRepo{rows: map[int64]Timeout{}, orderRepo: &orderRepo{
		spaces: map[int64]*Space{toSpace: {ID: toSpace, OwnerID: toOwner, EveryoneRoleID: toEveryone}},
		roles: map[int64]map[int64]SpaceRole{toSpace: {
			toEveryone:  {SpaceID: toSpace, ID: toEveryone, Permissions: permissions.DefaultEveryone},
			toModRole:   {SpaceID: toSpace, ID: toModRole, Position: 1, Permissions: permissions.PermTimeoutMembers | permissions.PermKickMembers},
			toAdminRole: {SpaceID: toSpace, ID: toAdminRole, Position: 2, Permissions: permissions.PermAdministrator},
		}},
		members: map[int64]map[int64]*SpaceMember{toSpace: {
			toOwner: member(toOwner), toMod: member(toMod, toModRole), toPlain: member(toPlain),
			toAdmin: member(toAdmin, toAdminRole), toMod2: member(toMod2, toModRole),
		}},
		claimed: map[string]bool{},
	}}
	return NewService(r, noRooms{}, nil, nil, &config.Config{}), r
}

func TestTimeoutLeavesOnlyReading(t *testing.T) {
	ctx := context.Background()
	s, r := timeoutWorld()
	got, err := s.TimeOutMember(ctx, toMod, toSpace, toPlain, time.Hour, "  "+strings.Repeat("é", MaxBanReasonRunes+5))
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(got.Until); left > time.Hour || left < 59*time.Minute || len([]rune(got.Reason)) != MaxBanReasonRunes {
		t.Errorf("timeout = %+v", got)
	}
	perms, err := s.SpacePermissionBase(ctx, toPlain, toSpace)
	if err != nil || perms != permissions.DefaultEveryone&timedOutPerms || !permissions.Has(perms, permissions.PermViewRoom) {
		t.Errorf("holds %b, %v", perms, err)
	}
	if len(r.audits) != 1 || r.audits[0].ActionType != AuditMemberTimeout || !strings.Contains(r.audits[0].Changes, `"until"`) {
		t.Errorf("audit = %+v", r.audits)
	}

	// Its time over, everything is back without anybody doing anything.
	row := r.rows[toPlain]
	row.Until = time.Now().Add(-time.Second)
	r.rows[toPlain] = row
	if perms, _ := s.SpacePermissionBase(ctx, toPlain, toSpace); perms != permissions.DefaultEveryone {
		t.Errorf("after its end: %b", perms)
	}
	if err := s.EndTimeout(ctx, toMod, toSpace, toPlain); !errors.Is(err, ErrNotTimedOut) {
		t.Errorf("ending one that is over: %v", err)
	}

	// Not knowing is no reason to let them through.
	r.fail = errors.New("scylla: down")
	if perms, err := s.SpacePermissionBase(ctx, toPlain, toSpace); err == nil || perms != 0 {
		t.Errorf("unreadable: %b, %v", perms, err)
	}
}

func TestWhoMayTimeOutWhom(t *testing.T) {
	ctx := context.Background()
	s, _ := timeoutWorld()
	for _, c := range []struct {
		name          string
		actor, target int64
		d             time.Duration
		want          error
	}{
		{"without the permission", toPlain, toMod, time.Hour, ErrMissingPerm},
		{"too short", toMod, toPlain, time.Second, ErrInvalidTimeout},
		{"too long", toMod, toPlain, MaxTimeout + time.Second, ErrInvalidTimeout},
		{"the same rank", toMod, toMod2, time.Hour, ErrRoleHierarchy},
		{"oneself", toMod, toMod, time.Hour, ErrRoleHierarchy},
		{"the owner", toAdmin, toOwner, time.Hour, ErrCannotModerateOwner},
		{"an administrator, by the owner", toOwner, toAdmin, time.Hour, ErrCannotTimeoutAdmin},
		{"someone who is not here", toMod, 999, time.Hour, ErrMemberNotFound},
		{"by someone who is not here", 999, toPlain, time.Hour, ErrNotMember},
	} {
		if _, err := s.TimeOutMember(ctx, c.actor, toSpace, c.target, c.d, ""); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

func TestTimedOutModerator(t *testing.T) {
	ctx := context.Background()
	s, r := timeoutWorld()
	if _, err := s.TimeOutMember(ctx, toOwner, toSpace, toMod, time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.EndTimeout(ctx, toMod, toSpace, toMod); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("ended their own: %v", err)
	}
	if err := s.KickMember(ctx, toMod, toSpace, toPlain); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("kicked: %v", err)
	}
	staff, err := s.timeoutStaff(ctx, toSpace)
	if err != nil || len(staff) != 3 {
		t.Errorf("staff = %v, %v; want the owner, the administrator and the other moderator", staff, err)
	}
	// Made an administrator, they are free, and may end it for the record.
	r.members[toSpace][toMod].RoleIDs = []int64{toModRole, toAdminRole}
	s.InvalidateSnapshot(ctx, toSpace)
	if out, err := s.IsTimedOut(ctx, toSpace, toMod); err != nil || out {
		t.Errorf("administrator timed out: %v, %v", out, err)
	}
	if err := s.EndTimeout(ctx, toOwner, toSpace, toMod); err != nil || len(r.rows) != 0 {
		t.Errorf("end: %v, %v", err, r.rows)
	}
	if last := r.audits[len(r.audits)-1]; last.ActionType != AuditMemberTimeoutEnd {
		t.Errorf("audit = %+v", last)
	}
}

func TestReplaceMirrorTimeouts(t *testing.T) {
	ctx := context.Background()
	s, r := timeoutWorld()
	asked := time.Now()
	soon := asked.Add(time.Hour)
	r.rows[toPlain] = Timeout{UserID: toPlain, Until: soon, CreatedAt: asked.Add(-time.Minute)}
	r.rows[toMod] = Timeout{UserID: toMod, Until: soon, CreatedAt: asked.Add(time.Second)}
	if err := s.ReplaceMirrorTimeouts(ctx, toSpace, []Timeout{{UserID: toMod2, Until: soon}}, asked); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.rows[toPlain]; ok {
		t.Error("kept one the origin does not have")
	}
	if _, ok := r.rows[toMod]; !ok {
		t.Error("dropped one that came after the snapshot was asked for")
	}
	if !r.rows[toMod2].Until.Equal(soon) {
		t.Error("did not add the origin's")
	}
}

func TestTemporaryBanDuration(t *testing.T) {
	s, _ := timeoutWorld()
	for _, d := range []time.Duration{-1, time.Second, MaxBan + time.Second} {
		if err := s.BanMember(context.Background(), toOwner, toSpace, toPlain, d, ""); !errors.Is(err, ErrInvalidBanDuration) {
			t.Errorf("%v: %v", d, err)
		}
	}
}
