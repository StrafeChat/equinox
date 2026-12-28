package voice

import (
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"testing"
)

func TestVoiceLobbyArrivals(t *testing.T) {
	w := newWorld(t)
	w.repo.roles[1].Permissions |= permissions.PermMoveMembers
	ctx := t.Context()
	user := w.users.byID[wCarol]
	join := func(room int64) {
		_, err := w.svc.Join(ctx, user, room, JoinInput{})
		w.must(err)
	}
	join(wLounge)
	join(wLounge)
	if status := w.patchVoice(t, `{"room_id":"11"}`); status != 204 {
		t.Fatalf("move: %d", status)
	}
	join(wStage)
	for _, in := range []SelfInput{{SelfMute: &yes}, {SelfDeaf: &yes}, {SelfVideo: &yes}, {SelfStream: &yes}} {
		_, err := w.svc.UpdateSelf(ctx, user, in)
		w.must(err)
	}
	if status := w.patchVoice(t, `{"room_id":"10"}`); status != 204 {
		t.Fatalf("return: %d", status)
	}
	join(wLounge)
	seen := map[string]bool{}
	for _, tc := range []struct {
		room     int64
		want     []string
		previous string
	}{
		{wLounge, []string{"joined", "reconnected", "left", "moved", "reconnected"}, "11"},
		{wStage, []string{"moved", "reconnected", "self", "self", "self", "self", "left"}, "10"},
	} {
		var got []string
		for _, ev := range w.voiceEvents(tc.room) {
			reason, _ := ev.Data["change"].(string)
			got = append(got, reason)
			arrival, _ := ev.Data["arrival_id"].(string)
			if reason == "moved" || reason == "joined" {
				if arrival == "" || seen[arrival] {
					t.Errorf("missing or repeated arrival: %v", ev.Data)
				}
				seen[arrival] = true
			} else if arrival != "" {
				t.Errorf("unexpected arrival for %s", reason)
			}
			if reason == "moved" && ev.Data["previous_room_id"] != tc.previous {
				t.Errorf("previous: %v", ev.Data)
			}
		}
		if !eq(got, tc.want) {
			t.Errorf("room %d: %v, want %v", tc.room, got, tc.want)
		}
	}
}

func TestMirrorVoiceChanges(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{{"joined", "joined"}, {"moved", "moved"}, {"", "updated"}, {"unknown", "updated"}} {
		w := newWorld(t).mirror()
		w.must(w.svc.ApplyRemoteVoiceState(t.Context(), w.room(wLounge), w.state(wLounge, wCarol, "s1"), StateChange{Reason: tc.reason, PreviousRoomID: wSecret}, 0))
		events := w.voiceEvents(wLounge)
		if len(events) != 1 || events[0].Data["change"] != tc.want || events[0].Data["previous_room_id"] != nil {
			t.Fatalf("reason %q: %+v", tc.reason, events)
		}
	}
}
