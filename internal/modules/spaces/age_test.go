package spaces

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/discordtemplate"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

func (u *failingUsers) GetByIDs(context.Context, []int64) ([]*auth.User, error) {
	return nil, errors.New("scylla: users read failed")
}

type failingUsers struct{ *profileUsers }

// ageWorld has an open room, an age-restricted one, a thread in it, and one 15-year-old.
func ageWorld(t *testing.T, teens ...int64) *visWorld {
	w := newVisWorld()
	w.showAgeRestricted(true)
	w.rooms.add(textRoom(roomPublic, "public"))
	adult := textRoom(roomStaff, "after-dark")
	adult.AgeRestricted = boolp(true)
	w.rooms.add(adult)
	w.rooms.add(threadRoom(roomThread, roomStaff, false))
	for _, uid := range teens {
		w.users.users[uid].DateOfBirth = time.Now().AddDate(-15, 0, 0)
	}
	w.settle(t)
	return w
}

func (w *visWorld) showAgeRestricted(on bool) {
	w.svc.cfg = &config.Config{}
	w.svc.cfg.Flags.AgeRestricted = on
}

func holds(t *testing.T, w *visWorld, uid, roomID int64) int64 {
	t.Helper()
	p, err := w.svc.EffectiveChannelPermissions(context.Background(), uid, rfSpace, roomID)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAgeRestrictedRoomGivesTeensNothing(t *testing.T) {
	ctx := context.Background()
	for _, teen := range []int64{rfOwnerID, rfAdminID, rfPlainID} {
		w := ageWorld(t, teen)
		for _, room := range []int64{roomStaff, roomThread} {
			if p := holds(t, w, teen, room); p != 0 {
				t.Errorf("teen %d holds %d in %d", teen, p, room)
			}
			if p := holds(t, w, rfMemberID, room); !permissions.Has(p, permissions.PermViewRoom) {
				t.Errorf("an adult holds %d in %d", p, room)
			}
			viewers, everyone := w.svc.ViewersOf(ctx, rfSpace, room)
			if everyone || len(viewers) != len(w.repo.members[rfSpace])-1 {
				t.Errorf("room %d is seen by %v, everyone %v", room, viewers, everyone)
			}
		}
		if p := holds(t, w, teen, roomPublic); !permissions.Has(p, permissions.PermViewRoom) {
			t.Errorf("teen %d holds %d in the open room", teen, p)
		}
		list, _, err := w.svc.VisibleSpaceRooms(ctx, teen, rfSpace)
		if err != nil || len(list) != 1 || list[0].ID != roomPublic {
			t.Errorf("teen %d is told of %v, %v", teen, list, err)
		}
	}
}

func TestAgeRestrictedSpaceCoversEveryRoom(t *testing.T) {
	w := ageWorld(t, rfPlainID)
	w.repo.spaces[rfSpace].AgeRestricted = true
	if p := holds(t, w, rfPlainID, roomPublic); p != 0 {
		t.Errorf("a teen holds %d", p)
	}
	if p := holds(t, w, rfMemberID, roomPublic); !permissions.Has(p, permissions.PermViewRoom) {
		t.Errorf("an adult holds %d", p)
	}
	if err := w.svc.admits(context.Background(), w.repo.spaces[rfSpace], rfPlainID); !errors.Is(err, ErrUnderage) {
		t.Errorf("a teen may join: %v", err)
	}
	if err := w.svc.admits(context.Background(), w.repo.spaces[rfSpace], rfMemberID); err != nil {
		t.Errorf("an adult may not: %v", err)
	}
}

// Whose age is unknown to this instance is their own instance's business; whose age cannot be read
// stays out.
func TestAgeWhenNotKnown(t *testing.T) {
	remote := int64(9)
	w := ageWorld(t, rfPlainID)
	w.users.users[rfPlainID].HomeDomain, w.users.users[rfPlainID].RemoteID = "b.example", &remote
	if holds(t, w, rfPlainID, roomStaff) == 0 {
		t.Error("judged someone from elsewhere")
	}
	w = ageWorld(t)
	w.svc.userRepo = &failingUsers{w.users}
	if holds(t, w, rfMemberID, roomStaff) != 0 {
		t.Error("let in someone it could not read")
	}
	if holds(t, w, rfMemberID, roomPublic) == 0 {
		t.Error("an open room does not need an age")
	}
	if !(*ages)(nil).keepsOut(1) {
		t.Error("a snapshot without ages is open")
	}
}

func TestMarkingARoomClosesItForTeens(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t, rfPlainID)
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{AgeRestricted: boolp(true)}); err != nil {
		t.Fatal(err)
	}
	if users, wide := w.sentTo("SPACE_ROOM_DELETE", roomPublic); wide || !reflect.DeepEqual(users, i64s(rfPlainID)) {
		t.Errorf("closed for %v, spaceWide %v", users, wide)
	}
	users, wide := w.sentTo("SPACE_ROOM_UPDATE", roomPublic)
	if wide || len(users) == 0 || reflect.DeepEqual(users, i64s(rfPlainID)) {
		t.Errorf("update to %v, spaceWide %v", users, wide)
	}
	w.settle(t)
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{AgeRestricted: boolp(false)}); err != nil {
		t.Fatal(err)
	}
	if users, _ := w.sentTo("SPACE_ROOM_CREATE", roomPublic); !reflect.DeepEqual(users, i64s(rfPlainID)) {
		t.Errorf("opened for %v", users)
	}
}

func TestMarkingASpace(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t, rfPlainID)
	sp, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{AgeRestricted: boolp(true)})
	if err != nil || !sp.AgeRestricted {
		t.Fatal(sp, err)
	}
	if users, _ := w.sentTo("SPACE_ROOM_DELETE", 0); !reflect.DeepEqual(users, i64s(rfPlainID)) {
		t.Errorf("closed for %v, once: they never had the other room", users)
	}
}

func TestTeensCannotChangeTheMark(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t, rfAdminID)
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{AgeRestricted: boolp(true)}); !errors.Is(err, ErrUnderageManager) {
		t.Errorf("room: %v", err)
	}
	if _, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{AgeRestricted: boolp(false)}); !errors.Is(err, ErrUnderageManager) {
		t.Errorf("space: %v", err)
	}
	if _, err := w.svc.CreateRoom(ctx, rfAdminID, rfSpace, &CreateRoomInput{Name: "x", Type: rooms.TypeSpaceText, AgeRestricted: true}); !errors.Is(err, ErrUnderageManager) {
		t.Errorf("a new room: %v", err)
	}
	if _, err := w.svc.CreateRoom(ctx, rfOwnerID, rfSpace, &CreateRoomInput{Name: "x", Type: rooms.TypeRoomSection, AgeRestricted: true}); !errors.Is(err, ErrInvalidRoomType) {
		t.Errorf("a section: %v", err)
	}
}

func TestMirrorTakesTheMark(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t, rfPlainID).mirror()
	marked := textRoom(roomPublic, "public")
	if err := w.svc.ApplyMirrorRoom(ctx, rfSpace, mirrored(marked), false); err != nil {
		t.Fatal(err)
	}
	if len(w.rooms.writes) != 0 {
		t.Errorf("an origin that does not say changed %v", w.rooms.writes)
	}
	marked.AgeRestricted = boolp(true)
	if err := w.svc.ApplyMirrorRoom(ctx, rfSpace, mirrored(marked), false); err != nil {
		t.Fatal(err)
	}
	if users, _ := w.sentTo("SPACE_ROOM_DELETE", roomPublic); !reflect.DeepEqual(users, i64s(rfPlainID)) {
		t.Errorf("closed for %v", users)
	}
	if holds(t, w, rfPlainID, roomPublic) != 0 {
		t.Error("still open")
	}
}

func TestRoomAgeRestricted(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t)
	for room, want := range map[int64]bool{roomPublic: false, roomStaff: true, roomThread: true} {
		if got, err := w.svc.RoomAgeRestricted(ctx, w.rooms.byID[room]); err != nil || got != want {
			t.Errorf("room %d: %v %v", room, got, err)
		}
	}
	w.repo.spaces[rfSpace].AgeRestricted = true
	if got, _ := w.svc.RoomAgeRestricted(ctx, w.rooms.byID[roomPublic]); !got {
		t.Error("the space's mark was not read")
	}
}

// Where the operator has them off, an age-restricted room is nobody's, its owner's included, and
// nothing becomes one; what already is can be opened again.
func TestInstanceWithoutAgeRestrictedRooms(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t)
	w.showAgeRestricted(false)
	w.settle(t)
	for _, uid := range []int64{rfOwnerID, rfAdminID, rfMemberID} {
		if p := holds(t, w, uid, roomStaff); p != 0 {
			t.Errorf("%d holds %d", uid, p)
		}
	}
	if viewers, everyone := w.svc.ViewersOf(ctx, rfSpace, roomThread); everyone || len(viewers) != 0 {
		t.Errorf("its thread is seen by %v, everyone %v", viewers, everyone)
	}
	if holds(t, w, rfMemberID, roomPublic) == 0 {
		t.Error("an open room is closed")
	}
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{AgeRestricted: boolp(true)}); !errors.Is(err, ErrAgeRestrictedOff) {
		t.Errorf("marking a room: %v", err)
	}
	if _, err := w.svc.CreateRoom(ctx, rfAdminID, rfSpace, &CreateRoomInput{Name: "x", Type: rooms.TypeSpaceText, AgeRestricted: true}); !errors.Is(err, ErrAgeRestrictedOff) {
		t.Errorf("making one: %v", err)
	}
	if _, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{AgeRestricted: boolp(true)}); !errors.Is(err, ErrAgeRestrictedOff) {
		t.Errorf("marking the space: %v", err)
	}
	w.repo.spaces[rfSpace].AgeRestricted = true
	if err := w.svc.admits(ctx, w.repo.spaces[rfSpace], rfMemberID); !errors.Is(err, ErrAgeRestrictedOff) {
		t.Errorf("joining: %v", err)
	}
	if sp, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{AgeRestricted: boolp(false)}); err != nil || sp.AgeRestricted {
		t.Errorf("unmarking: %v %v", sp, err)
	}
}

func TestTemplateLeavesOutWhatIsNotShownHere(t *testing.T) {
	tpl := &discordtemplate.Template{}
	tpl.Guild.Channels = []discordtemplate.Channel{{ID: 1, Name: "general"}, {ID: 2, Name: "after-dark", NSFW: true}}
	if p := buildTemplatePlan(tpl, false); len(p.rooms) != 1 || p.rooms[0].name != "general" || p.skipped != 1 {
		t.Errorf("off: %+v, %d skipped", p.rooms, p.skipped)
	}
	if p := buildTemplatePlan(tpl, true); len(p.rooms) != 2 || !p.rooms[1].restricted || p.skipped != 0 {
		t.Errorf("on: %+v, %d skipped", p.rooms, p.skipped)
	}
}

func TestSpoilerRooms(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t, rfPlainID)
	w.showAgeRestricted(false) // nothing to do with it
	w.settle(t)
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{Spoiler: boolp(true)}); err != nil || !w.rooms.byID[roomPublic].IsSpoiler() {
		t.Fatal(err)
	}
	if _, wide := w.sentTo("SPACE_ROOM_UPDATE", roomPublic); !wide {
		t.Error("everyone still sees the room")
	}
	if users, wide := w.sentTo("SPACE_ROOM_DELETE", roomPublic); wide || len(users) != 0 {
		t.Errorf("closed for %v", users)
	}
	if holds(t, w, rfPlainID, roomPublic) == 0 {
		t.Error("it keeps someone out")
	}
	if last := w.repo.audits[len(w.repo.audits)-1]; !strings.Contains(last.Changes, `"spoiler"`) {
		t.Errorf("the log has %s", last.Changes)
	}
	for typ, ok := range map[int]bool{rooms.TypeSpaceText: true, rooms.TypeSpaceVoice: true, rooms.TypeForum: true, rooms.TypeLink: false, rooms.TypeRoomSection: false} {
		in := &CreateRoomInput{Name: "x", Type: typ, Spoiler: true}
		if typ == rooms.TypeLink {
			in.LinkURL = "https://strafe.chat"
		}
		room, err := w.svc.CreateRoom(ctx, rfAdminID, rfSpace, in)
		if ok && (err != nil || !room.IsSpoiler()) {
			t.Errorf("type %d: %v", typ, err)
		}
		if !ok && !errors.Is(err, ErrInvalidRoomType) {
			t.Errorf("type %d was made: %v", typ, err)
		}
	}
}
