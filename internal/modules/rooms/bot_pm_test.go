package rooms

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// Users for the bot PM tests: 10 and 11 are bots, 20 and 21 people, 30 a person on another
// instance; 21 has turned PMs from bots off.
type botPMUsers struct{ auth.UserRepository }

func (botPMUsers) GetByID(_ context.Context, uid int64) (*auth.User, error) {
	u := &auth.User{ID: uid, Bot: uid == 10 || uid == 11, BlockBotPMs: uid == 21}
	if uid == 30 {
		remote := int64(3)
		u.HomeDomain, u.RemoteID = "other.example", &remote
	}
	return u, nil
}

func (u botPMUsers) GetByIDs(ctx context.Context, ids []int64) ([]*auth.User, error) {
	out := make([]*auth.User, len(ids))
	for i, uid := range ids {
		out[i], _ = u.GetByID(ctx, uid)
	}
	return out, nil
}

// Everyone shares a space with everyone but 22 (whom the bots have never met).
type botPMShared struct{}

func (botPMShared) ShareSpace(_ context.Context, a, b int64) (bool, error) {
	return a != 22 && b != 22, nil
}

// botPMRooms is grantRooms plus a pre-existing encrypted PM between bot 10 and person 20.
type botPMRooms struct {
	grantRooms
	existing *Room
	switched []int64
}

func (r *botPMRooms) GetPMRoom(_ context.Context, a, b int64) (*Room, error) {
	if r.existing != nil && ((a == 10 && b == 20) || (a == 20 && b == 10)) {
		cp := *r.existing
		return &cp, nil
	}
	return nil, nil
}

func (r *botPMRooms) UpdateRoomE2EEEnabled(_ context.Context, roomID int64, enabled bool) error {
	if !enabled {
		r.switched = append(r.switched, roomID)
	}
	return nil
}

func botPMService(t *testing.T, policy string, existing *Room) (*Service, *botPMRooms, *redistest.Redis) {
	t.Helper()
	rdb, rec := redistest.New()
	t.Cleanup(func() { _ = rdb.Close() })
	repo := &botPMRooms{grantRooms: grantRooms{rooms: map[int64]*Room{}, participants: map[int64][]int64{}}, existing: existing}
	if existing != nil {
		repo.participants[existing.ID] = []int64{10, 20}
	}
	cfg := &config.Config{}
	cfg.Flags.PMPolicy = policy
	svc := NewService(repo, botPMUsers{}, rdb, cfg, nil, nil)
	svc.SetSharedSpaceChecker(botPMShared{})
	svc.SetFederator(&botPMFed{})
	return svc, repo, rec
}

// botPMFed answers for the other instance: err refuses, and a known origin is the name the PM
// already has there.
type botPMFed struct {
	Federator
	err      error
	origin   *Federation
	asked    []*RoomWithParticipants
	announce int
}

func (f *botPMFed) RoomFederation(context.Context, int64) *Federation { return nil }
func (f *botPMFed) AfterRoomCreated(context.Context, *RoomWithParticipants) {
	f.announce++
}

func (f *botPMFed) AnnounceBotPM(_ context.Context, rwp *RoomWithParticipants) (int64, *Federation, error) {
	f.asked = append(f.asked, rwp)
	if f.err != nil {
		return 0, nil, f.err
	}
	if f.origin != nil {
		return rwp.ID, f.origin, nil
	}
	return rwp.ID, &Federation{OriginDomain: "here.example", OriginID: "1"}, nil
}

// A PM with a bot across instances exists here only once the other instance agreed, and it
// is not announced a second time as a PM between people would be.
func TestBotPMAcrossInstancesAsksFirst(t *testing.T) {
	ctx := context.Background()
	for _, refusal := range []error{ErrBotPMsOff, ErrBlocked, ErrBotPMUnsupported, ErrBotPMUnreachable} {
		svc, repo, rec := botPMService(t, "shared", nil)
		svc.SetFederator(&botPMFed{err: refusal})
		if _, _, err := svc.CreatePM(ctx, 10, 30); !errors.Is(err, refusal) {
			t.Fatalf("err %v, want %v", err, refusal)
		}
		if len(repo.rooms) != 0 || len(rec.Published()) != 0 {
			t.Fatalf("%v: a refused PM left %d rooms and %d events", refusal, len(repo.rooms), len(rec.Published()))
		}
	}
	svc, repo, _ := botPMService(t, "shared", nil)
	fed := &botPMFed{origin: &Federation{OriginDomain: "other.example", OriginID: "77"}}
	svc.SetFederator(fed)
	rwp, created, err := svc.CreatePM(ctx, 10, 30)
	if err != nil || !created || len(repo.rooms) != 1 {
		t.Fatalf("created %v rooms %d: %v", created, len(repo.rooms), err)
	}
	if rwp.E2EEOn() || rwp.Federation != fed.origin || fed.announce != 0 || len(fed.asked) != 1 {
		t.Fatalf("room %+v federation %+v, announced %d times", rwp.Room, rwp.Federation, fed.announce)
	}
}

// Without federation there is no one to ask.
func TestBotPMToAnotherInstanceWithoutFederation(t *testing.T) {
	svc, _, _ := botPMService(t, "open", nil)
	svc.federator = nil
	if _, _, err := svc.CreatePM(context.Background(), 10, 30); !errors.Is(err, ErrBotPMUnreachable) {
		t.Fatalf("err %v", err)
	}
}

// Who may start a PM with a bot, under both PM policies: a bot reaches only people it shares
// a space with who allow it (open PMs do not widen that), never another bot; a person may PM
// a bot by the usual rules. Living on different instances changes none of it.
func TestBotPMRules(t *testing.T) {
	for _, policy := range []string{"shared", "open"} {
		for _, tc := range []struct {
			name          string
			actor, target int64
			want          error
		}{
			{"bot to member", 10, 20, nil},
			{"member to bot", 20, 10, nil},
			{"bot to someone who turned bot PMs off", 10, 21, ErrBotPMsOff},
			{"person who turned bot PMs off opens one", 21, 10, nil},
			{"bot to a stranger", 10, 22, ErrPMNotAllowed},
			{"bot to bot", 10, 11, ErrBotToBot},
			{"bot to another instance", 10, 30, nil},
			{"another instance to bot", 30, 10, nil},
		} {
			t.Run(policy+"/"+tc.name, func(t *testing.T) {
				svc, _, _ := botPMService(t, policy, nil)
				rwp, _, err := svc.CreatePM(context.Background(), tc.actor, tc.target)
				if !errors.Is(err, tc.want) {
					t.Fatalf("err %v, want %v", err, tc.want)
				}
				if err == nil && (rwp.E2EEEnabled == nil || *rwp.E2EEEnabled || rwp.E2EEOn()) {
					t.Fatalf("a PM with a bot was created encrypted: %+v", rwp.E2EEEnabled)
				}
			})
		}
	}
}

// A PM between two people stays end-to-end encrypted by default.
func TestPeoplePMStaysEncrypted(t *testing.T) {
	svc, _, _ := botPMService(t, "open", nil)
	rwp, _, err := svc.CreatePM(context.Background(), 20, 21)
	if err != nil {
		t.Fatal(err)
	}
	if rwp.E2EEEnabled != nil || !rwp.E2EEOn() {
		t.Fatalf("a PM between people is not encrypted by default: %+v", rwp.E2EEEnabled)
	}
}

// A PM with a bot opened before bot PMs were plaintext is switched when either side opens it,
// and both sides hear about it.
func TestExistingBotPMSwitchesToPlaintext(t *testing.T) {
	svc, repo, rec := botPMService(t, "shared", &Room{ID: 500, Type: TypePM})
	rwp, created, err := svc.CreatePM(context.Background(), 20, 10)
	if err != nil || created {
		t.Fatalf("created %v, %v", created, err)
	}
	if rwp.E2EEOn() || len(repo.switched) != 1 || repo.switched[0] != 500 {
		t.Fatalf("existing bot PM not switched: on=%v switched=%v", rwp.E2EEOn(), repo.switched)
	}
	got := map[string]bool{}
	for _, e := range rec.Published() {
		if e.Type == "ROOM_UPDATE" {
			got[e.UserID] = true
		}
	}
	if !got["10"] || !got["20"] {
		t.Fatalf("ROOM_UPDATE went to %v, want both participants", got)
	}
}

// Bots are kept out of group PMs, whether creating one or being added to one.
func TestBotsStayOutOfGroupPMs(t *testing.T) {
	svc, repo, _ := botPMService(t, "open", nil)
	if _, err := svc.CreateGroupPM(context.Background(), 20, "g", []int64{21, 10}); !errors.Is(err, ErrBotGroupPM) {
		t.Fatalf("group with a bot: %v", err)
	}
	if _, err := svc.CreateGroupPM(context.Background(), 10, "g", []int64{20, 21}); !errors.Is(err, ErrBotGroupPM) {
		t.Fatalf("group created by a bot: %v", err)
	}
	repo.rooms[groupRoom] = &Room{ID: groupRoom, Type: TypeGroupPM, CreatorID: 20}
	repo.participants[groupRoom] = []int64{20, 21}
	if err := svc.AddParticipant(context.Background(), 20, groupRoom, 10); !errors.Is(err, ErrBotGroupPM) {
		t.Fatalf("adding a bot: %v", err)
	}
}
