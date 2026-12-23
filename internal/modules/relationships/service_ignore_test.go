package relationships

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type entry struct {
	Type     int
	Ignored  bool
	Nickname string
}

// entries is ListRelationships by person.
func entries(t *testing.T, svc *Service, userID int64) map[string]entry {
	t.Helper()
	list, err := svc.ListRelationships(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]entry{}
	for _, r := range list {
		if _, dup := out[r.ID]; dup {
			t.Errorf("%s is listed twice", r.ID)
		}
		e := entry{Type: r.Type, Ignored: r.UserIgnored}
		if r.Nickname != nil {
			e.Nickname = *r.Nickname
		}
		out[r.ID] = e
	}
	return out
}

// lastEvent is the newest gateway event: who got it, its type, and the entry it describes.
func lastEvent(t *testing.T, mem *redistest.Redis) (string, string, entry) {
	t.Helper()
	evs := mem.Published()
	if len(evs) == 0 {
		t.Fatal("nothing published")
	}
	ev := evs[len(evs)-1]
	raw, _ := json.Marshal(ev.Data)
	var d struct {
		Type     int    `json:"type"`
		Ignored  bool   `json:"user_ignored"`
		Nickname string `json:"nickname"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return ev.UserID, ev.Type, entry{Type: d.Type, Ignored: d.Ignored, Nickname: d.Nickname}
}

func TestIgnore(t *testing.T) {
	svc, _, users, fed := newTestService(t)
	rdb, mem := redistest.New()
	svc.redis = rdb
	ctx := context.Background()

	want := func(step, typ string, e entry) {
		t.Helper()
		to, gotType, got := lastEvent(t, mem)
		if to != id.Format(aliceID) || gotType != typ || (typ == "RELATIONSHIP_ADD" && got != e) {
			t.Errorf("%s: %s to %s with %+v, want %s to alice with %+v", step, gotType, to, got, typ, e)
		}
	}

	// A stranger on another instance: listed as no relationship, only alice hears, no relay.
	if err := svc.Ignore(ctx, aliceID, bobID); err != nil {
		t.Fatal(err)
	}
	want("ignore a stranger", "RELATIONSHIP_ADD", entry{Type: TypeNone, Ignored: true})
	if got := entries(t, svc, aliceID)["2"]; got != (entry{Type: TypeNone, Ignored: true}) {
		t.Errorf("listed %+v", got)
	}
	if len(entries(t, svc, bobID)) != 0 {
		t.Error("the ignored side shows something")
	}
	if n := len(mem.Published()); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
	wantCalls(t, fed)
	if err := svc.Unignore(ctx, aliceID, bobID); err != nil {
		t.Fatal(err)
	}
	want("unignore a stranger", "RELATIONSHIP_REMOVE", entry{})
	if len(entries(t, svc, aliceID)) != 0 {
		t.Error("still listed")
	}

	// A friend stays a friend, nickname and all.
	users.byID[aliceID].Relationships = []int64{carolID}
	users.byID[carolID].Relationships = []int64{aliceID}
	_ = svc.repo.SetNickname(ctx, aliceID, carolID, "Caz")
	if err := svc.Ignore(ctx, aliceID, carolID); err != nil {
		t.Fatal(err)
	}
	friend := entry{Type: TypeFriend, Ignored: true, Nickname: "Caz"}
	want("ignore a friend", "RELATIONSHIP_ADD", friend)
	if got := entries(t, svc, aliceID)["3"]; got != friend {
		t.Errorf("listed %+v", got)
	}

	// The ignore outlives the friendship.
	n := len(mem.Published())
	if err := svc.RemoveFriend(ctx, aliceID, carolID); err != nil {
		t.Fatal(err)
	}
	evs := mem.Published()[n:]
	if len(evs) != 2 || evs[0].UserID != id.Format(aliceID) || evs[0].Type != "RELATIONSHIP_ADD" || evs[1].UserID != id.Format(carolID) || evs[1].Type != "RELATIONSHIP_REMOVE" {
		t.Errorf("unfriending an ignored friend published %+v", evs)
	}
	if got := entries(t, svc, aliceID)["3"]; got != (entry{Type: TypeNone, Ignored: true}) {
		t.Errorf("after unfriending: %+v", got)
	}

	// Their request is not refused; alice's copy says it is from someone ignored.
	if err := svc.SendRequestByID(ctx, carolID, aliceID); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, ev := range mem.Published() {
		if ev.Type == "RELATIONSHIP_REQUEST" && ev.UserID == id.Format(aliceID) {
			_, found = ev.Data["user_ignored"]
		}
	}
	if !found {
		t.Error("the request does not say it is from someone ignored")
	}
	if got := entries(t, svc, aliceID)["3"]; got != (entry{Type: TypeIncomingRequest, Ignored: true}) {
		t.Errorf("request listed %+v", got)
	}
}

func TestIgnoreRefusals(t *testing.T) {
	svc, _, users, _ := newTestService(t)
	ctx := context.Background()
	if err := svc.Ignore(ctx, aliceID, aliceID); err != ErrSelfRequest {
		t.Errorf("self: %v", err)
	}
	if err := svc.Ignore(ctx, aliceID, 99); err != ErrUserNotFound {
		t.Errorf("nobody: %v", err)
	}
	if err := svc.Unignore(ctx, aliceID, carolID); err != nil {
		t.Errorf("unignoring someone not ignored: %v", err)
	}
	// A deleted account can still be taken off, and is pruned from the list.
	users.byID[aliceID].Ignores = []int64{99}
	if len(entries(t, svc, aliceID)) != 0 || len(users.byID[aliceID].Ignores) != 0 {
		t.Error("a deleted account stayed ignored")
	}
}

// The ignore list is the owner's alone: a serialized user must never carry it.
func TestIgnoresAreNotSerialized(t *testing.T) {
	raw, err := json.Marshal(&auth.User{ID: 1, Ignores: []int64{424242}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if _, ok := m["ignores"]; ok {
		t.Error("ignores leaked into the user object")
	}
}
