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

func (f *fakeBots) RemoveEverywhere(_ context.Context, botID int64, _ string) error {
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
	svc.mod.Members = bots
	svc.mod.TellHome = func(_ context.Context, b *auth.User, reason, _ string, _, _ int64) {
		*told = append(*told, b.HomeDomain+" "+reason)
	}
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
}

func TestBlockingAPersonOfAnotherInstance(t *testing.T) {
	ctx := context.Background()
	svc, mod, members, _ := botWorld(t)
	var told []int64
	svc.mod.OnBlockRemote = func(_ context.Context, u *auth.User) { told = append(told, u.ID) }
	if _, err := svc.BanUser(ctx, adminID, remoteID, BanInput{Reason: "threats"}); err != nil {
		t.Fatal(err)
	}
	if blocked, _, _ := svc.BanReason(ctx, remoteID); !blocked || len(members.removed) != 1 || len(told) != 1 || len(mod.audit) != 1 {
		t.Errorf("blocked %v, removed %v, told %v, audit %+v", blocked, members.removed, told, mod.audit)
	}
	if sessions := svc.mod.Sessions.(*fakeSessions); len(sessions.revoked) != 0 {
		t.Errorf("sessions revoked: %v", sessions.revoked)
	}
	if _, err := svc.BanUser(ctx, adminID, remoteID, BanInput{}); err != ErrAlreadyBanned {
		t.Errorf("again: %v", err)
	}
	if err := svc.UnbanUser(ctx, adminID, remoteID); err != nil {
		t.Fatal(err)
	}
	if blocked, _, _ := svc.BanReason(ctx, remoteID); blocked {
		t.Error("still blocked")
	}
}

func TestReportingAPersonReachesTheirHome(t *testing.T) {
	ctx := context.Background()
	svc, _, members, told := botWorld(t)
	in := CreateReportInput{TargetType: TargetUser, TargetID: "4", SpaceID: "500", RoomID: "600", MessageID: "700", Reason: "hate"}
	if rep, err := svc.CreateReport(ctx, aliceID, in); err != nil || rep.ToldHome || rep.ToldSpace || len(*told) != 0 || len(members.reported) != 0 {
		t.Fatalf("not asked for: %+v %v %v", rep, err, *told)
	}
	in.TellHome = true
	if rep, err := svc.CreateReport(ctx, mallory, in); err != nil || !rep.ToldHome || len(*told) != 1 || (*told)[0] != "other.example hate" {
		t.Fatalf("%+v %v %v", rep, err, *told)
	}
	in.TargetID = "2"
	if aliceID == 2 {
		if rep, err := svc.CreateReport(ctx, mallory, in); err != nil || rep.ToldHome || len(*told) != 1 {
			t.Fatalf("someone who lives here: %+v %v", rep, err)
		}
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
	in.TargetID = "2" // a person of this instance: their report goes nowhere else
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
	if err := svc.FileForeignReport(ctx, "other.example", bot, "nonsense", "", nil, nil, nil); !errors.Is(err, spaces.ErrInvalidBotReport) {
		t.Errorf("unknown reason: %v", err)
	}
	for range maxOpenForeignReports + 5 {
		if err := svc.FileForeignReport(ctx, "other.example", bot, "spam", "x", nil, nil, nil); err != nil {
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
