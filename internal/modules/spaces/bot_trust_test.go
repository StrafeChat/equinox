package spaces

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

const trustBot int64 = 40

type trustRepo struct {
	*noteRepo
	installs map[int64]BotInstall
	reports  map[int64]map[int64]BotReport // bot, reporter
}

func (r *trustRepo) ListBotInstalls(context.Context, int64) (map[int64]BotInstall, error) {
	return r.installs, nil
}
func (r *trustRepo) PutBotInstall(_ context.Context, _ int64, in BotInstall) error {
	r.installs[in.BotID] = in
	return nil
}
func (r *trustRepo) ListBotReports(context.Context, int64) (map[int64][]BotReport, error) {
	out := map[int64][]BotReport{}
	for bot, by := range r.reports {
		for _, rep := range by {
			out[bot] = append(out[bot], rep)
		}
	}
	return out, nil
}
func (r *trustRepo) PutBotReport(_ context.Context, _, botID, reporterID int64, rep BotReport) error {
	if r.reports[botID] == nil {
		r.reports[botID] = map[int64]BotReport{}
	}
	r.reports[botID][reporterID] = rep
	return nil
}
func (r *trustRepo) DeleteBotReports(_ context.Context, _, botID int64) error {
	delete(r.reports, botID)
	return nil
}
func (r *trustRepo) ForgetBot(_ context.Context, _, botID int64) error {
	delete(r.reports, botID)
	delete(r.installs, botID)
	return nil
}
func (r *trustRepo) ForgetSpaceBots(context.Context, int64) error { return nil }

func (r *trustRepo) IsMember(_ context.Context, spaceID, userID int64) (bool, error) {
	return r.members[spaceID][userID] != nil, nil
}

type fixedAsks struct{ perms int64 }

func (f *fixedAsks) BotAsks(context.Context, *auth.User) (*BotAsks, error) {
	if f.perms < 0 {
		return nil, errors.New("its instance is away")
	}
	return &BotAsks{Permissions: f.perms}, nil
}

// trustWorld is noteWorld with a bot that was granted Send Messages.
func trustWorld() (*Service, *trustRepo, *fixedAsks) {
	_, notes := noteWorld()
	r := &trustRepo{noteRepo: notes, installs: map[int64]BotInstall{}, reports: map[int64]map[int64]BotReport{}}
	r.roles[apSpace][250] = SpaceRole{SpaceID: apSpace, ID: 250, Position: 1, BotID: trustBot, Permissions: permissions.PermSendMessages}
	r.members[apSpace][trustBot] = &SpaceMember{SpaceID: apSpace, UserID: trustBot, RoleIDs: []int64{250}}
	users := map[int64]*auth.User{trustBot: {ID: trustBot, Username: "bot", Bot: true, Spaces: []int64{apSpace}}}
	for uid := noOwner; uid <= noGone; uid++ {
		users[uid] = &auth.User{ID: uid, Username: "u"}
	}
	base, _ := noteWorld()
	s := NewService(r, noRooms{}, &profileUsers{users: users}, nil, base.cfg)
	asks := &fixedAsks{perms: permissions.PermSendMessages}
	s.SetBotDirectory(asks)
	return s, r, asks
}

func onlyBot(t *testing.T, s *Service, actor int64) SpaceBot {
	t.Helper()
	list, _, err := s.ListSpaceBots(context.Background(), actor, apSpace)
	if err != nil || len(list) != 1 {
		t.Fatalf("%+v %v", list, err)
	}
	return list[0]
}

func TestNewAsksAreWhatWasNeitherAskedNorGranted(t *testing.T) {
	ctx := context.Background()
	s, r, asks := trustWorld()
	bot := &auth.User{ID: trustBot, Bot: true}
	s.recordInstall(ctx, noManager, apSpace, bot, permissions.PermSendMessages|permissions.PermAttachFiles)
	if b := onlyBot(t, s, noManager); b.NewAsks != 0 || b.ApprovedBy != noManager || b.Granted != permissions.PermSendMessages || !b.Known {
		t.Errorf("just installed: %+v", b)
	}
	asks.perms |= permissions.PermAttachFiles // asked for when it was approved, not granted
	if b := onlyBot(t, s, noManager); b.NewAsks != 0 {
		t.Errorf("asked before: %d", b.NewAsks)
	}
	asks.perms |= permissions.PermBanMembers
	if b := onlyBot(t, s, noManager); b.NewAsks != permissions.PermBanMembers {
		t.Errorf("escalation: %d", b.NewAsks)
	}
	asks.perms = -1
	if b := onlyBot(t, s, noManager); b.Known || b.NewAsks != 0 {
		t.Errorf("its instance away: %+v", b)
	}
	// One added before approvals were kept starts counting now.
	delete(r.installs, trustBot)
	asks.perms = permissions.PermBanMembers
	if b := onlyBot(t, s, noManager); b.NewAsks != 0 || b.ApprovedBy != 0 {
		t.Errorf("unrecorded: %+v", b)
	}
	asks.perms |= permissions.PermKickMembers
	if b := onlyBot(t, s, noManager); b.NewAsks != permissions.PermKickMembers {
		t.Errorf("after that: %d", b.NewAsks)
	}
}

func TestBotReportsWhoMay(t *testing.T) {
	ctx := context.Background()
	s, r, _ := trustWorld()
	for _, tc := range []struct {
		name          string
		reporter, bot int64
		reason        string
		want          error
	}{
		{"a member", noPlain, trustBot, "spam", nil},
		{"the same member again", noPlain, trustBot, "other", nil},
		{"another member", noMod, trustBot, "spam", nil},
		{"someone outside", noGone, trustBot, "spam", ErrNotMember},
		{"about a person", noPlain, noMod, "spam", ErrInvalidBot},
		{"about a bot elsewhere", noPlain, 99, "spam", ErrNotMember},
		{"without a reason", noPlain, trustBot, "", ErrInvalidBotReport},
	} {
		if err := s.ReportBot(ctx, tc.reporter, apSpace, tc.bot, tc.reason, " d "); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if b := onlyBot(t, s, noManager); len(b.Reports) != 2 || b.Reports[0].Details != "d" {
		t.Errorf("%+v", b.Reports)
	}
	for _, actor := range []int64{noPlain, noMod} {
		if _, _, err := s.ListSpaceBots(ctx, actor, apSpace); !errors.Is(err, ErrMissingPerm) {
			t.Errorf("list as %d: %v", actor, err)
		}
		if err := s.DismissBotReports(ctx, actor, apSpace, trustBot); !errors.Is(err, ErrMissingPerm) {
			t.Errorf("dismiss as %d: %v", actor, err)
		}
	}
	if err := s.DismissBotReports(ctx, noManager, apSpace, trustBot); err != nil || len(r.reports) != 0 {
		t.Errorf("dismiss: %v, %v left", err, r.reports)
	}
}
