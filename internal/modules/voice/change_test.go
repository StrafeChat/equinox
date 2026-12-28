package voice

import (
	"slices"
	"testing"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/webhook"
)

// Exercise the actual Join, webhook, self-state and moderator paths, as a lobby
// bot watching a public room would see them.
func TestLobbyArrivalIsNotAFlagChangeOrTokenRefresh(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	user := w.users.byID[wCarol]
	w.fed.local = map[string]int64{w.fed.FIDOf(user): user.ID}
	w.repo.roles[1].Permissions = permissions.PermMoveMembers | permissions.PermMuteMembers | permissions.PermDeafenMembers
	join := func() *State {
		t.Helper()
		res, err := w.svc.Join(ctx, user, wLounge, JoinInput{})
		if err != nil {
			t.Fatal(err)
		}
		return res.State
	}
	initial := join()
	w.svc.HandleWebhook(ctx, &livekit.WebhookEvent{
		Event: webhook.EventParticipantJoined, Room: &livekit.Room{Name: RoomName(wLounge)},
		Participant: &livekit.ParticipantInfo{Identity: initial.Identity()},
	})
	on := true
	if _, err := w.svc.UpdateSelf(ctx, user, SelfInput{SelfMute: &on, SelfDeaf: &on, SelfVideo: &on, SelfStream: &on}); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.Moderate(ctx, w.users.byID[wAlice], wSpace, wCarol, ModerateInput{Mute: &on, Deaf: &on}); err != nil {
		t.Fatal(err)
	}
	tokenRefresh := join()
	if !initial.JoinedAt.Equal(tokenRefresh.JoinedAt) || initial.SessionID == tokenRefresh.SessionID {
		t.Fatal("renewing a token must preserve the room entry but rotate the media session")
	}
	evs := w.voiceEvents(wLounge)
	if len(evs) != 5 {
		t.Fatalf("got %d updates: %+v", len(evs), evs)
	}
	for i, want := range []struct {
		reason string
		fields []string
	}{
		{"joined", nil}, {"updated", []string{"connected"}},
		{"updated", []string{"self_mute", "self_deaf", "self_video", "self_stream"}},
		{"updated", []string{"mute", "deaf"}},
		{"updated", []string{"self_mute", "self_deaf", "self_video", "self_stream", "connected", "session_id"}},
	} {
		if evs[i].Data["reason"] != want.reason {
			t.Fatalf("event %d: %+v", i, evs[i].Data)
		}
		var fields []string
		if list, ok := evs[i].Data["changed_fields"].([]any); ok {
			for _, name := range list {
				fields = append(fields, name.(string))
			}
		}
		if !slices.Equal(fields, want.fields) {
			t.Fatalf("event %d fields %v; want %v", i, fields, want.fields)
		}
	}
	// A move back into the lobby is a new arrival; the token the client gets there isn't.
	for _, rid := range []int64{wStage, wLounge} {
		target := id.Format(rid)
		if err := w.svc.Moderate(ctx, w.users.byID[wAlice], wSpace, wCarol, ModerateInput{RoomID: &target}); err != nil {
			t.Fatal(err)
		}
	}
	moved := join()
	if moved.JoinedAt.Equal(initial.JoinedAt) {
		t.Fatal("move back reused the original room entry")
	}
	if err := w.svc.Leave(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	rejoined := join()
	if rejoined.JoinedAt.Equal(moved.JoinedAt) {
		t.Fatal("leave and rejoin reused the room entry")
	}
	var arrivals []string
	for _, ev := range w.voiceEvents(wLounge) {
		if ev.Data["left"] == true {
			continue
		}
		switch ev.Data["reason"] {
		case "joined":
			arrivals = append(arrivals, "joined")
		case "moved":
			if ev.Data["previous_room_id"] != id.Format(wStage) {
				t.Fatalf("missing public source: %+v", ev.Data)
			}
			arrivals = append(arrivals, "moved")
		}
	}
	if !slices.Equal(arrivals, []string{"joined", "moved", "joined"}) {
		t.Errorf("lobby entries %v", arrivals)
	}
}

func TestMirrorEntryUpdateAndLegacySyncStayDistinct(t *testing.T) {
	w := newWorld(t).mirror()
	ctx := t.Context()
	room := w.room(wLounge)
	st := w.state(wLounge, wRemote, "s1")
	for _, c := range []StateChange{{Reason: Joined}, {Reason: Updated, ChangedFields: []string{"self_mute"}}, {}} {
		if err := w.svc.ApplyRemoteChange(ctx, room, st, false, 0, c); err != nil {
			t.Fatal(err)
		}
	}
	events := w.voiceEvents(wLounge)
	if len(events) != 3 {
		t.Fatalf("got %+v", events)
	}
	for i, reason := range []string{"joined", "updated", "synced"} {
		if events[i].Data["reason"] != reason {
			t.Errorf("event %d: %+v", i, events[i].Data)
		}
	}
}

func TestPrivateSourceNotNamedInPublicArrival(t *testing.T) {
	w := newWorld(t).mirror()
	room := w.room(wLounge)
	st := w.state(wLounge, wAlice, "moved")
	if err := w.svc.ApplyRemoteChange(t.Context(), room, st, false, 0, StateChange{Reason: Moved, PreviousRoomID: wSecret}); err != nil {
		t.Fatal(err)
	}
	events := w.voiceEvents(wLounge)
	if len(events) != 1 {
		t.Fatalf("got %+v", events)
	}
	for _, ev := range events {
		if ev.Data["reason"] != "joined" || ev.Data["previous_room_id"] != nil {
			t.Fatalf("private source exposed: %+v", ev.Data)
		}
	}
}
