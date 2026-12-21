package auth

import (
	"context"
	"encoding/json"
	"testing"
)

func TestAutomaticIdlePreservesManualPresence(t *testing.T) {
	for _, tc := range []struct {
		status              string
		online              bool
		wantSelf, wantOther string
	}{
		{"online", true, "idle", "idle"}, {"", true, "idle", "idle"}, {"offline", true, "idle", "idle"},
		{"idle", true, "idle", "idle"}, {"dnd", true, "dnd", "dnd"}, {"invisible", true, "invisible", "offline"}, {"online", false, "offline", "offline"},
	} {
		p := UserPresence{Status: tc.status, Online: tc.online, AutomaticIdle: true, CustomStatus: "busy"}
		if got := ToPublicPresence(p, false); got.Status != tc.wantSelf || got.CustomStatus != "busy" {
			t.Fatalf("self %+v: %+v", tc, got)
		}
		if got := ToPublicPresence(p, true).Status; got != tc.wantOther {
			t.Fatalf("others %+v: %s", tc, got)
		}
		p.AutomaticIdle = false
		if p.Status != tc.status {
			t.Fatal("automatic return changed the saved status")
		}
	}
}
func TestAutomaticIdleIsNotCachedOrStored(t *testing.T) {
	u := &User{ID: 1, Presence: UserPresence{Online: true, Status: "online", AutomaticIdle: true}}
	raw, _ := json.Marshal(u.Presence)
	if string(raw) != `{"status":"online","custom_status":""}` {
		t.Fatalf("ephemeral flag exposed: %s", raw)
	}
	cached := cachedToUser(userToCached(u), "")
	if cached.Presence.AutomaticIdle {
		t.Fatal("automatic idle leaked into the profile cache")
	}
	if data, err := u.Presence.MarshalUDT("AutomaticIdle", nil); err != nil || data != nil {
		t.Fatal("automatic idle can be stored in the presence UDT")
	}
}
func TestAutomaticIdleBatchRead(t *testing.T) {
	SetAutomaticIdleReader(func(_ context.Context, ids []int64) (map[int64]bool, error) {
		if len(ids) != 1 || ids[0] != 1 {
			t.Fatalf("ineligible users read: %v", ids)
		}
		return map[int64]bool{1: true}, nil
	})
	t.Cleanup(func() { SetAutomaticIdleReader(nil) })
	users := []*User{{ID: 1, Presence: UserPresence{Online: true, Status: "online"}}, {ID: 2, Presence: UserPresence{Online: true, Status: "dnd"}}, nil, {ID: 3, Bot: true, Presence: UserPresence{Online: true}}}
	refreshAutomaticIdle(context.Background(), users)
	if ToPublicPresence(users[0].Presence, true).Status != "idle" || users[0].Presence.Status != "online" {
		t.Fatal("idle was not applied as a live overlay")
	}
	if ToPublicPresence(users[1].Presence, true).Status != "dnd" {
		t.Fatal("manual status changed")
	}
}
