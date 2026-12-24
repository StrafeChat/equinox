package instance

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

type fakeBots struct {
	removed  []int64
	reported []int64 // spaces
	err      error
}

func (f *fakeBots) RemoveBotEverywhere(_ context.Context, botID int64, _ string) error {
	f.removed = append(f.removed, botID)
	return nil
}

func (f *fakeBots) ReportBot(_ context.Context, _, spaceID, _ int64, _, _ string) error {
	if f.err != nil {
		return f.err
	}
	f.reported = append(f.reported, spaceID)
	return nil
}

const farBot, homeBot int64 = 70, 71

func botWorld(t *testing.T) (*Service, *fakeModRepo, *fakeBots, *[]string) {
	svc, mod, _ := newModService(t)
	bots, told := &fakeBots{}, &[]string{}
	svc.mod.Bots = bots
	svc.mod.TellBotHome = func(b *auth.User, reason, _ string) { *told = append(*told, b.HomeDomain+" "+reason) }
	users := svc.mod.Users.(*fakeUsers).users
	users[farBot] = &auth.User{ID: farBot, Username: "farbot", Bot: true, HomeDomain: "other.example", RemoteID: &remoteOrigin}
	users[homeBot] = &auth.User{ID: homeBot, Username: "homebot", Bot: true}
	return svc, mod, bots, told
}

func TestBlockingAnotherInstancesBot(t *testing.T) {
	ctx := context.Background()
	svc, mod, bots, _ := botWorld(t)
	if _, err := svc.BanUser(ctx, adminID, farBot, BanInput{Reason: "spam"}); err != nil {
		t.Fatal(err)
	}
	if blocked, _, _ := svc.BanReason(ctx, farBot); !blocked || len(bots.removed) != 1 || len(mod.audit) != 1 {
		t.Errorf("blocked %v, removed %v, audit %+v", blocked, bots.removed, mod.audit)
	}
	if err := svc.UnbanUser(ctx, adminID, farBot); err != nil {
		t.Fatal(err)
	}
	if blocked, _, _ := svc.BanReason(ctx, farBot); blocked {
		t.Error("still blocked")
	}
	if _, err := svc.BanUser(ctx, adminID, remoteID, BanInput{}); err != ErrCannotBanRemote {
		t.Errorf("a person elsewhere: %v", err)
	}
}

func TestReportingABotReachesItsSpaceAndHome(t *testing.T) {
	ctx := context.Background()
	svc, _, bots, told := botWorld(t)
	in := CreateReportInput{TargetType: TargetUser, TargetID: "70", SpaceID: "500", Reason: "spam"}
	rep, err := svc.CreateReport(ctx, aliceID, in)
	if err != nil || !rep.ToldSpace || rep.ToldHome || len(*told) != 0 {
		t.Fatalf("%+v %v %v", rep, err, *told)
	}
	// Again, from another space: that one hears of it, and this queue has it already.
	in.SpaceID = "501"
	if rep, err = svc.CreateReport(ctx, aliceID, in); err != nil || !rep.ToldSpace || len(bots.reported) != 2 {
		t.Fatalf("%+v %v %v", rep, err, bots.reported)
	}
	bots.err = spaces.ErrNotMember
	if _, err = svc.CreateReport(ctx, aliceID, in); err != ErrDuplicateReport {
		t.Fatalf("again, with nowhere new to go: %v", err)
	}
	in.TellHome = true
	if rep, err = svc.CreateReport(ctx, mallory, in); err != nil || rep.ToldSpace || !rep.ToldHome || len(*told) != 1 || (*told)[0] != "other.example spam" {
		t.Fatalf("%+v %v %v", rep, err, *told)
	}
	in.TargetID = "71" // it lives here
	if rep, err = svc.CreateReport(ctx, mallory, in); err != nil || rep.ToldHome || len(*told) != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	in.TargetID = "2" // a person's report goes nowhere else
	bots.err = nil
	if aliceID == 2 {
		if rep, err = svc.CreateReport(ctx, mallory, in); err != nil || rep.ToldSpace || rep.ToldHome {
			t.Fatalf("%+v %v", rep, err)
		}
	}
}

func TestReportsFromOtherInstances(t *testing.T) {
	ctx := context.Background()
	svc, mod, _, _ := botWorld(t)
	bot := &auth.User{ID: homeBot, Bot: true}
	if err := svc.FileForeignReport(ctx, "other.example", bot, "nonsense", ""); !errors.Is(err, spaces.ErrInvalidBotReport) {
		t.Errorf("unknown reason: %v", err)
	}
	for range maxOpenForeignReports + 5 {
		if err := svc.FileForeignReport(ctx, "other.example", bot, "spam", "x"); err != nil {
			t.Fatal(err)
		}
	}
	if len(mod.reports) != maxOpenForeignReports {
		t.Errorf("%d kept", len(mod.reports))
	}
	for _, r := range mod.reports {
		if r.ReporterID != 0 || r.FromDomain != "other.example" || r.TargetID != homeBot {
			t.Fatalf("%+v", r)
		}
	}
}
