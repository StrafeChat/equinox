package federation

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Opening a PM with a bot, seen from x.test, asked by y.test. Local: bot 1, person 2, person 3
// who takes no PMs from bots, person 4 who blocked everyone below. Shadows of y.test: bot 100
// (@10) and person 101 (@11).

type bpRepo struct {
	Repository
	byRoom   map[int64]*RoomMapping
	byOrigin map[string]*RoomMapping
}

func (r *bpRepo) GetRoomMapping(_ context.Context, roomID int64) (*RoomMapping, error) {
	return r.byRoom[roomID], nil
}
func (r *bpRepo) GetRoomByOrigin(_ context.Context, domain string, oid int64) (*RoomMapping, error) {
	return r.byOrigin[domain+"/"+strconv.FormatInt(oid, 10)], nil
}
func (r *bpRepo) PutRoomMapping(_ context.Context, m *RoomMapping) error {
	r.byRoom[m.RoomID] = m
	r.byOrigin[m.OriginDomain+"/"+strconv.FormatInt(m.OriginRoomID, 10)] = m
	return nil
}

type bpRooms struct {
	rooms.Repository
	byID map[int64]*rooms.Room
	who  map[int64][]int64
}

func (r *bpRooms) Create(_ context.Context, room *rooms.Room, ids []int64) error {
	cp := *room
	r.byID[room.ID], r.who[room.ID] = &cp, append([]int64(nil), ids...)
	return nil
}
func (r *bpRooms) GetByID(_ context.Context, rid int64) (*rooms.Room, error) { return r.byID[rid], nil }
func (r *bpRooms) GetByIDs(_ context.Context, ids []int64) ([]*rooms.Room, error) {
	out := make([]*rooms.Room, len(ids))
	for i, rid := range ids {
		out[i] = r.byID[rid]
	}
	return out, nil
}
func (r *bpRooms) GetParticipants(_ context.Context, rid int64) ([]int64, error) {
	return r.who[rid], nil
}
func (r *bpRooms) GetPMRoom(_ context.Context, a, b int64) (*rooms.Room, error) {
	for rid, w := range r.who {
		if len(w) == 2 && r.byID[rid].Type == rooms.TypePM && (w[0] == a && w[1] == b || w[0] == b && w[1] == a) {
			return r.byID[rid], nil
		}
	}
	return nil, nil
}
func (r *bpRooms) ListByUser(_ context.Context, uid int64) ([]rooms.RoomRow, error) {
	var out []rooms.RoomRow
	for rid, w := range r.who {
		for _, x := range w {
			if x == uid {
				out = append(out, rooms.RoomRow{RoomID: rid})
			}
		}
	}
	return out, nil
}
func (r *bpRooms) UpdateRoomE2EEEnabled(_ context.Context, rid int64, on bool) error {
	r.byID[rid].E2EEEnabled = &on
	return nil
}

type bpShared struct{ no map[int64]bool }

func (s bpShared) ShareSpace(_ context.Context, a, b int64) (bool, error) {
	return !s.no[a] && !s.no[b], nil
}

type bpWorld struct {
	app    *fiber.App
	s      *Service
	rooms  *bpRooms
	repo   *bpRepo
	users  *adUsers
	shared bpShared
}

func newBPWorld(t *testing.T) *bpWorld {
	t.Helper()
	ten, eleven := int64(10), int64(11)
	w := &bpWorld{
		users: &adUsers{byID: map[int64]*auth.User{
			1:   {ID: 1, Username: "xbot", Bot: true},
			2:   {ID: 2, Username: "person"},
			3:   {ID: 3, Username: "nobots", BlockBotPMs: true},
			4:   {ID: 4, Username: "blocker", Blocks: []int64{100, 101}},
			100: {ID: 100, Username: "ybot", DisplayName: "ybot", Bot: true, HomeDomain: "y.test", RemoteID: &ten},
			101: {ID: 101, Username: "yman", DisplayName: "yman", HomeDomain: "y.test", RemoteID: &eleven},
		}},
		rooms:  &bpRooms{byID: map[int64]*rooms.Room{}, who: map[int64][]int64{}},
		repo:   &bpRepo{byRoom: map[int64]*RoomMapping{}, byOrigin: map[string]*RoomMapping{}},
		shared: bpShared{no: map[int64]bool{}},
	}
	cfg := &config.Config{}
	cfg.Flags.PMPolicy = "shared"
	roomSvc := rooms.NewService(w.rooms, w.users, nil, cfg, nil, nil)
	roomSvc.SetSharedSpaceChecker(w.shared)
	w.s = &Service{cfg: cfg, fcfg: config.FederationConfig{Domain: "x.test"}, users: w.users, roomRepo: w.rooms, roomSvc: roomSvc, repo: w.repo}
	h := NewHandler(w.s)
	w.app = fiber.New()
	w.app.Use(func(c fiber.Ctx) error { c.Locals(localsKeyDomain, "y.test"); return c.Next() })
	w.app.Post("/rooms", h.RoomCreate)
	w.app.Post("/rooms/bot_pm", h.BotPMOpen)
	return w
}

const (
	bpBot    = `{"fid":"@10:y.test","username":"ybot","display_name":"ybot","bot":true}`
	bpPerson = `{"fid":"@11:y.test","username":"yman","display_name":"yman"}`
)

func (w *bpWorld) open(t *testing.T, roomID, user, target string) int {
	t.Helper()
	return botReq(t, w.app, "POST", "/rooms/bot_pm", `{"room":{"origin_domain":"y.test","origin_room_id":"`+roomID+`"},"user":`+user+`,"target":"@`+target+`"}`)
}

func TestBotPMOpenRules(t *testing.T) {
	for _, tc := range []struct {
		name, user, target string
		want               int
	}{
		{"bot to a person", bpBot, "2:x.test", 201},
		{"person to a bot", bpPerson, "1:x.test", 201},
		{"bot to someone who takes none", bpBot, "3:x.test", 403},
		{"bot to someone who blocked it", bpBot, "4:x.test", 403},
		{"bot to a bot", bpBot, "1:x.test", 403},
		{"two people", bpPerson, "2:x.test", 403},
		{"nobody", bpBot, "9:x.test", 404},
		{"someone of another instance", bpBot, "2:z.test", 404},
		{"for a user of a third instance", `{"fid":"@10:z.test","username":"b","bot":true}`, "2:x.test", 403},
	} {
		w := newBPWorld(t)
		if got := w.open(t, "50", tc.user, tc.target); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
		if made := len(w.rooms.byID); (made == 1) != (tc.want == 201) {
			t.Errorf("%s: %d rooms made", tc.name, made)
		}
		for _, r := range w.rooms.byID {
			if r.E2EEOn() {
				t.Errorf("%s: the PM is encrypted, which a bot cannot read", tc.name)
			}
		}
	}
	w := newBPWorld(t)
	w.shared.no[100] = true
	if got := w.open(t, "50", bpBot, "2:x.test"); got != 403 {
		t.Errorf("a bot sharing no space: %d, want 403", got)
	}
}

// Asked again, it answers with the PM there is; one whose name the asker lost takes the new.
func TestBotPMOpenIsOnePerPair(t *testing.T) {
	w := newBPWorld(t)
	for _, want := range []int{201, 200} {
		if got := w.open(t, "50", bpBot, "2:x.test"); got != want {
			t.Fatalf("%d, want %d", got, want)
		}
	}
	if got := w.open(t, "51", bpBot, "2:x.test"); got != 200 || len(w.rooms.byID) != 1 {
		t.Fatalf("%d with %d rooms", got, len(w.rooms.byID))
	}
	if w.repo.byOrigin["y.test/51"] == nil || w.repo.byOrigin["y.test/51"].RoomID != w.repo.byOrigin["y.test/50"].RoomID {
		t.Fatal("the PM did not take the name the asker gave it")
	}
	// A room it already named cannot be made to stand for a second conversation.
	w.users.byID[5] = &auth.User{ID: 5, Username: "other"}
	if got := w.open(t, "51", bpBot, "5:x.test"); got != 409 {
		t.Fatalf("reused a room: %d", got)
	}
}

// The downgrade a hostile home could try: call one of its people a bot, and have the PMs they
// hold with someone here opened up.
func TestAPersonCannotBeTurnedIntoABot(t *testing.T) {
	w := newBPWorld(t)
	w.rooms.byID[70], w.rooms.who[70] = &rooms.Room{ID: 70, Type: rooms.TypePM}, []int64{101, 2}
	flagged := `{"fid":"@11:y.test","username":"yman","display_name":"yman","bot":true}`
	if got := w.open(t, "50", flagged, "2:x.test"); got != 403 {
		t.Fatalf("opened: %d", got)
	}
	if w.users.byID[101].Bot || !w.rooms.byID[70].E2EEOn() {
		t.Fatal("an encrypted PM was opened up")
	}
	// Nor by announcing the PM as an unencrypted one.
	body := `{"room":{"origin_domain":"y.test","origin_room_id":"52"},"type":1,"e2ee_enabled":false,"participants":[` + bpPerson + `,{"fid":"@2:x.test"}]}`
	if got := botReq(t, w.app, "POST", "/rooms", body); got != 201 {
		t.Fatalf("announce: %d", got)
	}
	if m := w.repo.byOrigin["y.test/52"]; m == nil || !w.rooms.byID[m.RoomID].E2EEOn() {
		t.Fatal("a PM between people was stored as plaintext on a peer's word")
	}
}

func TestSettledBotFlag(t *testing.T) {
	ctx := context.Background()
	w := newBPWorld(t)
	p := Profile{FID: "@11:y.test", Username: "yman", Bot: true}
	if u, err := w.s.EnsureShadow(ctx, "y.test", p); err != nil || !u.Bot {
		t.Fatalf("an account nobody has talked to may still turn out to be a bot: %+v, %v", u, err)
	}
	p.Bot = false
	if u, err := w.s.EnsureShadow(ctx, "y.test", p); err != nil || !u.Bot {
		t.Fatalf("a bot stays one: %+v, %v", u, err)
	}
}

func TestBotsAreLeftOutOfRelayedGroups(t *testing.T) {
	w := newBPWorld(t)
	body := `{"room":{"origin_domain":"y.test","origin_room_id":"60"},"type":2,"e2ee_enabled":true,"creator":"@11:y.test","participants":[` + bpPerson + `,` + bpBot + `,{"fid":"@2:x.test"},{"fid":"@1:x.test"}]}`
	if got := botReq(t, w.app, "POST", "/rooms", body); got != 201 {
		t.Fatalf("announce: %d", got)
	}
	who := w.rooms.who[w.repo.byOrigin["y.test/60"].RoomID]
	if len(who) != 2 || who[0] != 101 || who[1] != 2 {
		t.Fatalf("participants %v", who)
	}
	if got := botReq(t, w.app, "POST", "/rooms", `{"room":{"origin_domain":"y.test","origin_room_id":"61"},"type":1,"participants":[`+bpBot+`,{"fid":"@2:x.test"}]}`); got != 403 {
		t.Fatalf("a bot PM announced as a PM between people: %d", got)
	}
}

func TestBotPMErrorTellsAnOldInstanceFromARefusal(t *testing.T) {
	for _, tc := range []struct {
		err, want error
	}{
		{&StatusError{Status: 403, Body: `{"code":"bot_pms_off"}`}, rooms.ErrBotPMsOff},
		{&StatusError{Status: 403, Body: `{"code":"pm_refused"}`}, rooms.ErrBlocked},
		{&StatusError{Status: 404, Body: `{"code":"user_not_found"}`}, rooms.ErrUserNotFound},
		{&StatusError{Status: http.StatusNotFound, Body: "Not Found"}, rooms.ErrBotPMUnsupported},
		{&StatusError{Status: 500}, rooms.ErrBotPMUnreachable},
		{ErrRemoteUnavailable, rooms.ErrBotPMUnreachable},
	} {
		if got := botPMError(tc.err, "y.test"); !errors.Is(got, tc.want) {
			t.Errorf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
}
