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
	apSpace, apOwner, apMod, apPlain, apBanned int64 = 100, 1, 2, 3, 4
	apEveryone, apModRole                      int64 = 100, 200
)

type appealRepo struct {
	*orderRepo
	ban *SpaceBan
}

func (r *appealRepo) GetBan(_ context.Context, spaceID, userID int64) (*SpaceBan, error) {
	if r.ban == nil || r.ban.SpaceID != spaceID || r.ban.UserID != userID {
		return nil, nil
	}
	b := *r.ban
	return &b, nil
}

func (r *appealRepo) DeleteBan(context.Context, int64, int64) error { r.ban = nil; return nil }

func (r *appealRepo) OpenBanAppeal(_ context.Context, _ *SpaceBan, text string, at time.Time) (bool, error) {
	if r.ban == nil || r.ban.AppealStatus != "" {
		return false, nil
	}
	r.ban.AppealText, r.ban.AppealStatus, r.ban.AppealAt = text, BanAppealOpen, &at
	return true, nil
}

func (r *appealRepo) DenyBanAppeal(_ context.Context, _ *SpaceBan, actorID int64, at time.Time) (bool, error) {
	if r.ban == nil || r.ban.AppealStatus != BanAppealOpen {
		return false, nil
	}
	r.ban.AppealStatus, r.ban.AppealDecidedBy, r.ban.AppealDecidedAt = BanAppealDenied, actorID, &at
	return true, nil
}

func appealWorld() (*Service, *appealRepo) {
	member := func(uid int64, roles ...int64) *SpaceMember {
		return &SpaceMember{SpaceID: apSpace, UserID: uid, RoleIDs: roles, JoinedAt: time.Now()}
	}
	r := &appealRepo{
		orderRepo: &orderRepo{
			spaces: map[int64]*Space{apSpace: {ID: apSpace, OwnerID: apOwner, EveryoneRoleID: apEveryone}},
			roles: map[int64]map[int64]SpaceRole{apSpace: {
				apEveryone: {SpaceID: apSpace, ID: apEveryone},
				apModRole:  {SpaceID: apSpace, ID: apModRole, Position: 1, Permissions: permissions.PermBanMembers},
			}},
			members: map[int64]map[int64]*SpaceMember{apSpace: {
				apOwner: member(apOwner), apMod: member(apMod, apModRole), apPlain: member(apPlain),
			}},
			claimed: map[string]bool{},
		},
		ban: &SpaceBan{SpaceID: apSpace, UserID: apBanned, Reason: "staff only", BannedBy: apMod, CreatedAt: time.Now()},
	}
	return NewService(r, noRooms{}, nil, nil, &config.Config{}), r
}

func TestBanAppealOncePerBan(t *testing.T) {
	ctx := context.Background()
	s, r := appealWorld()

	if _, err := s.AppealBan(ctx, apPlain, apSpace, "let me in"); !errors.Is(err, ErrNotBanned) {
		t.Fatalf("not banned: %v", err)
	}
	for _, text := range []string{"", " \n ", strings.Repeat("é", MaxBanAppealRunes+1)} {
		if _, err := s.AppealBan(ctx, apBanned, apSpace, text); !errors.Is(err, ErrInvalidBanAppeal) {
			t.Errorf("%d-byte text: %v", len(text), err)
		}
	}
	got, err := s.AppealBan(ctx, apBanned, apSpace, "  sorry  ")
	if err != nil || got.Appeal != BanAppealOpen || r.ban.AppealText != "sorry" {
		t.Fatalf("appeal = %+v, %v (stored %q)", got, err, r.ban.AppealText)
	}
	if _, err := s.AppealBan(ctx, apBanned, apSpace, "again"); !errors.Is(err, ErrAlreadyAppealed) {
		t.Errorf("second appeal: %v", err)
	}

	if err := s.DenyBanAppeal(ctx, apPlain, apSpace, apBanned); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("denied by a plain member: %v", err)
	}
	if err := s.DenyBanAppeal(ctx, apMod, apSpace, apBanned); err != nil {
		t.Fatal(err)
	}
	if err := s.DenyBanAppeal(ctx, apOwner, apSpace, apBanned); !errors.Is(err, ErrNoOpenBanAppeal) {
		t.Errorf("denied twice: %v", err)
	}
	if _, err := s.AppealBan(ctx, apBanned, apSpace, "again"); !errors.Is(err, ErrAlreadyAppealed) {
		t.Errorf("appeal after a denial: %v", err)
	}
	if len(r.audits) != 1 || r.audits[0].ActionType != AuditMemberBanAppealDeny || r.audits[0].UserID != apMod {
		t.Errorf("audit = %+v", r.audits)
	}
}

func TestUnbanAcceptsOpenAppeal(t *testing.T) {
	ctx := context.Background()
	s, r := appealWorld()
	if _, err := s.AppealBan(ctx, apBanned, apSpace, "sorry"); err != nil {
		t.Fatal(err)
	}
	if err := s.UnbanMember(ctx, apMod, apSpace, apBanned); err != nil {
		t.Fatal(err)
	}
	if len(r.audits) != 1 || !strings.Contains(r.audits[0].Changes, "accepted") {
		t.Errorf("audit = %+v", r.audits)
	}
	if own, err := s.OwnBan(ctx, apBanned, apSpace); err != nil || own.Banned {
		t.Errorf("still banned: %+v, %v", own, err)
	}
}

func TestResolveSpaceRef(t *testing.T) {
	ctx := context.Background()
	s, _ := appealWorld()
	if got, origin, err := s.resolveSpaceRef(ctx, "100"); got != 100 || origin != "" || err != nil {
		t.Errorf("local id: %d %q %v", got, origin, err)
	}
	for _, raw := range []string{"", "abc", "100@", "@b.example"} {
		if _, _, err := s.resolveSpaceRef(ctx, raw); !errors.Is(err, ErrInvalidSpaceRef) {
			t.Errorf("%q: %v", raw, err)
		}
	}
	if _, _, err := s.resolveSpaceRef(ctx, "100%40b.example"); !errors.Is(err, ErrFederationOff) {
		t.Errorf("another instance without federation: %v", err)
	}
}
