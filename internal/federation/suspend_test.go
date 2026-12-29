package federation

import (
	"context"
	"net/http"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// newSuspendWorld is x.test with y.test's person @11 (shadow 101) blocked, in PM 50 with person 2.
func newSuspendWorld(t *testing.T) *bpWorld {
	w := newBPWorld(t)
	w.s.SetBans(bannedIDs{101: true})
	auth.SetSuspensions(w.s.Suspended)
	t.Cleanup(func() { auth.SetSuspensions(nil) })
	w.rooms.byID[50], w.rooms.who[50] = &rooms.Room{ID: 50, Type: rooms.TypePM}, []int64{2, 101}
	_ = w.repo.PutRoomMapping(context.Background(), &RoomMapping{RoomID: 50, OriginDomain: "y.test", OriginRoomID: 5})
	h := NewHandler(w.s)
	w.app.Post("/rooms/typing", h.RoomTyping)
	w.app.Post("/rooms/reactions", h.ReactionAdd)
	w.app.Post("/rooms/pins", h.PinUpdate)
	return w
}

func TestABlockedPersonReachesNobodyHere(t *testing.T) {
	w := newSuspendWorld(t)
	room := `"room":{"origin_domain":"y.test","origin_room_id":"5"}`
	for path, body := range map[string]string{
		"/rooms/typing":    `{` + room + `,"user":"@11:y.test"}`,
		"/rooms/reactions": `{` + room + `,"user":"@11:y.test","message":{"origin_domain":"y.test","origin_message_id":"9"},"emoji":"x"}`,
		"/rooms/pins":      `{` + room + `,"user":"@11:y.test","message":{"origin_domain":"y.test","origin_message_id":"9"}}`,
		"/rooms":           `{"room":{"origin_domain":"y.test","origin_room_id":"77"},"type":1,"creator":"@11:y.test","participants":[` + bpPerson + `,{"fid":"@2:x.test"}]}`,
	} {
		if got := botReq(t, w.app, "POST", path, body); got != http.StatusForbidden {
			t.Errorf("%s: %d", path, got)
		}
	}
	ctx := context.Background()
	if err := w.s.roomSvc.PMAllowed(ctx, 2, 101); err != rooms.ErrBlocked {
		t.Errorf("a PM to them: %v", err)
	}
	if blocked, err := w.s.roomSvc.BlockedBetween(ctx, 2, 101); err != nil || !blocked {
		t.Errorf("a call: %v %v", blocked, err)
	}
	// Lifted: the same requests are not refused for who they are from.
	w.s.blocked.m = nil
	w.s.SetBans(bannedIDs{})
	if err := w.s.roomSvc.PMAllowed(ctx, 2, 101); err != nil {
		t.Errorf("after the block: %v", err)
	}
}

type susReports struct {
	n       int
	target  int64
	message *int64
}

func (r *susReports) FileForeignReport(_ context.Context, _ string, u *auth.User, _, _ string, _, _, messageID *int64) error {
	r.n, r.target, r.message = r.n+1, u.ID, messageID
	return nil
}

type susMsgs struct {
	messages.Repository
	m map[int64]*messages.Message
}

func (r susMsgs) GetByID(_ context.Context, roomID, mid int64) (*messages.Message, error) {
	if m := r.m[mid]; m != nil && m.RoomID == roomID {
		return m, nil
	}
	return nil, nil
}

func TestAReportFromAnotherInstancePointsOnlyAtWhatThePersonWroteInASharedSpace(t *testing.T) {
	w := newBPWorld(t)
	reports := &susReports{}
	w.s.SetForeignReports(reports)
	space := int64(900)
	w.rooms.byID[60] = &rooms.Room{ID: 60, Type: rooms.TypeSpaceText, SpaceID: &space}
	w.rooms.byID[61], w.rooms.who[61] = &rooms.Room{ID: 61, Type: rooms.TypePM}, []int64{2, 101}
	ctx := context.Background()
	_ = w.repo.PutRoomMapping(ctx, &RoomMapping{RoomID: 60, OriginDomain: "y.test", OriginRoomID: 6})
	_ = w.repo.PutRoomMapping(ctx, &RoomMapping{RoomID: 61, OriginDomain: "y.test", OriginRoomID: 7})
	w.s.msgRepo = susMsgs{m: map[int64]*messages.Message{
		500: {ID: 500, RoomID: 60, SenderID: 2}, 501: {ID: 501, RoomID: 60, SenderID: 3}, 502: {ID: 502, RoomID: 61, SenderID: 2},
	}}
	w.app.Post("/users/report", NewHandler(w.s).UserReport)
	send := func(user, room, msg string) int {
		return botReq(t, w.app, "POST", "/users/report", `{"user":"`+user+`","reason":"spam","room":{"origin_domain":"y.test","origin_room_id":"`+room+`"},"message":{"origin_domain":"y.test","origin_message_id":"`+msg+`"}}`)
	}
	for _, tc := range []struct {
		name, user, room, msg string
		status                int
		points                bool
	}{
		{"their message in a space", "@2:x.test", "6", "500", 204, true},
		{"someone else's message", "@2:x.test", "6", "501", 204, false},
		{"a PM", "@2:x.test", "7", "502", 204, false},
		{"a room not known here", "@2:x.test", "8", "500", 204, false},
		{"a bot has its own route", "@1:x.test", "6", "500", 404, false},
		{"not one of ours", "@11:y.test", "6", "500", 404, false},
		{"nobody", "@99:x.test", "6", "500", 404, false},
	} {
		*reports = susReports{}
		if got := send(tc.user, tc.room, tc.msg); got != tc.status || (reports.n == 1) != (tc.status == 204) || (reports.message != nil) != tc.points {
			t.Errorf("%s: %d %+v", tc.name, got, reports)
		}
	}
}

type susPeers struct {
	*bpRepo
	asked []string
}

func (r *susPeers) GetPeer(_ context.Context, domain string) (*Peer, error) {
	r.asked = append(r.asked, domain)
	return nil, nil
}

func TestLookingUpAnAddressAsksNobodyUnknown(t *testing.T) {
	w := newBPWorld(t)
	repo := &susPeers{bpRepo: w.repo}
	w.s.repo = repo // and no client: a request would panic
	if u, err := w.s.FindAccount(context.Background(), "alice@mail.example"); u != nil || err != nil || len(repo.asked) != 1 {
		t.Errorf("%v %v %v", u, err, repo.asked)
	}
}

func TestABlockedPersonStaysOffline(t *testing.T) {
	w := newSuspendWorld(t)
	u := w.users.byID[101]
	if w.s.applyRelayedPresence(context.Background(), u, auth.PublicPresence{Status: "online", CustomStatus: "hi"}) {
		t.Error("shown as online")
	}
}
