package voice

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/webhook"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

var yes, no = true, false

// stageWorld is newWorld with wStage a stage room and Staff (alice) its moderators.
func stageWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.rooms.byID[wStage].Stage = &yes
	w.repo.roles[1].Permissions = permissions.PermMuteMembers
	return w
}

func (w *world) stage(actor, target int64, in StageInput) error {
	w.t.Helper()
	return w.svc.Stage(w.t.Context(), w.users.byID[actor], wStage, target, in)
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) stateOf(roomID, userID int64) *State {
	w.t.Helper()
	st, err := w.store.GetState(w.t.Context(), roomID, userID)
	if err != nil {
		w.t.Fatal(err)
	}
	return st
}

// joinStage joins through the service, so everything a join decides is what runs.
func (w *world) joinStage(userID int64) *JoinResult {
	w.t.Helper()
	res, err := w.svc.Join(w.t.Context(), w.users.byID[userID], wStage, JoinInput{})
	if err != nil {
		w.t.Fatal(err)
	}
	return res
}

func (w *world) grant(st *State) *livekit.ParticipantPermission {
	w.lk.mu.Lock()
	defer w.lk.mu.Unlock()
	return w.lk.granted[st.Identity()]
}

// tokenSources is what a join token lets its holder publish.
func tokenSources(t *testing.T, token string) []any {
	t.Helper()
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		t.Fatal(err)
	}
	video := claims["video"].(map[string]any)
	list, _ := video["canPublishSources"].([]any)
	if can, _ := video["canPublish"].(bool); !can {
		return nil
	}
	return list
}

// Everyone arrives in the audience, the owner and moderators included, with a token that can
// publish nothing.
func TestStageJoinIsTheAudience(t *testing.T) {
	w := stageWorld(t)
	for _, uid := range []int64{wCarol, wAlice, wOwner, wRemote} {
		res := w.joinStage(uid)
		if res.State.Speaker || !res.State.Suppress {
			t.Errorf("user %d joined as %+v", uid, res.State)
		}
		if src := tokenSources(t, res.Token); len(src) != 0 {
			t.Errorf("user %d may publish %v", uid, src)
		}
	}
	// An ordinary voice room is unchanged.
	res, err := w.svc.Join(t.Context(), w.users.byID[wCarol], wLounge, JoinInput{})
	if err != nil || res.State.Suppress || len(tokenSources(t, res.Token)) == 0 {
		t.Fatalf("voice room join %+v: %v", res, err)
	}
}

func TestStageHandThenOnStageThenOff(t *testing.T) {
	w := stageWorld(t)
	w.joinStage(wCarol)
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	st := w.stateOf(wStage, wCarol)
	if st.HandRaisedAt == nil || st.Speaker || !st.Suppress {
		t.Fatalf("after raising a hand: %+v", st)
	}
	raised := *st.HandRaisedAt
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	if again := w.stateOf(wStage, wCarol); !again.HandRaisedAt.Equal(raised) {
		t.Error("raising a raised hand moved them in the queue")
	}
	if err := w.stage(wCarol, wCarol, StageInput{Speaker: &yes}); !errors.Is(err, ErrNotInvited) {
		t.Fatalf("going on stage uninvited: %v", err)
	}

	// They asked, so they are on stage at once: muted, and allowed to publish.
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	st = w.stateOf(wStage, wCarol)
	if !st.Speaker || st.Suppress || !st.SelfMute || st.HandRaisedAt != nil || st.Invited {
		t.Fatalf("on stage: %+v", st)
	}
	if g := w.grant(st); g == nil || !g.CanPublish || !slices.Contains(g.CanPublishSources, livekit.TrackSource_MICROPHONE) {
		t.Fatalf("grant on stage: %+v", g)
	}

	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &no}))
	st = w.stateOf(wStage, wCarol)
	if st.Speaker || !st.Suppress {
		t.Fatalf("moved to the audience: %+v", st)
	}
	if g := w.grant(st); g == nil || g.CanPublish || !g.CanSubscribe {
		t.Fatalf("grant in the audience: %+v", g)
	}
	if !slices.Equal(w.repo.audits, []string{spaces.AuditMemberStage, spaces.AuditMemberStage}) {
		t.Errorf("audits %v", w.repo.audits)
	}
}

// Someone who did not ask is invited, and only their own yes puts them on stage.
func TestStageInvitation(t *testing.T) {
	w := stageWorld(t)
	w.joinStage(wCarol)
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	st := w.stateOf(wStage, wCarol)
	if !st.Invited || st.Speaker || !st.Suppress {
		t.Fatalf("invited: %+v", st)
	}
	w.must(w.stage(wCarol, wCarol, StageInput{Speaker: &no}))
	if st = w.stateOf(wStage, wCarol); st.Invited || st.Speaker {
		t.Fatalf("declined: %+v", st)
	}
	if err := w.stage(wCarol, wCarol, StageInput{Speaker: &yes}); !errors.Is(err, ErrNotInvited) {
		t.Fatalf("accepting a declined invitation: %v", err)
	}
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	w.must(w.stage(wCarol, wCarol, StageInput{Speaker: &yes}))
	if st = w.stateOf(wStage, wCarol); !st.Speaker || st.Invited || !st.SelfMute {
		t.Fatalf("accepted: %+v", st)
	}
	w.must(w.stage(wCarol, wCarol, StageInput{Speaker: &no})) // steps down by themselves
	if st = w.stateOf(wStage, wCarol); st.Speaker || !st.Suppress {
		t.Fatalf("stepped down: %+v", st)
	}
}

func TestStageRefusals(t *testing.T) {
	w := stageWorld(t)
	w.joinStage(wCarol)
	w.joinStage(wOwner)
	if err := w.stage(wCarol, wOwner, StageInput{Speaker: &yes}); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("a member inviting: %v", err)
	}
	if err := w.stage(wAlice, wCarol, StageInput{Hand: &yes}); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("raising someone else's hand: %v", err)
	}
	if err := w.stage(wAlice, wAlice, StageInput{Speaker: &yes}); !errors.Is(err, ErrNotInVoice) {
		t.Errorf("a moderator who is not there: %v", err)
	}
	if err := w.stage(wAlice, wRemote, StageInput{Speaker: &yes}); !errors.Is(err, ErrTargetNotInVoice) {
		t.Errorf("someone who is not there: %v", err)
	}
	if err := w.stage(wAlice, wCarol, StageInput{}); !errors.Is(err, spaces.ErrNothingToPatch) {
		t.Errorf("nothing to do: %v", err)
	}
	if err := w.svc.Stage(t.Context(), w.users.byID[wAlice], wLounge, wAlice, StageInput{Hand: &yes}); !errors.Is(err, ErrNotStage) {
		t.Errorf("a voice room: %v", err)
	}
	// The owner may be asked up, but only they step down.
	w.must(w.stage(wOwner, wOwner, StageInput{Speaker: &yes})) // holds every permission
	if err := w.stage(wAlice, wOwner, StageInput{Speaker: &no}); !errors.Is(err, ErrCannotModerateOwner) {
		t.Errorf("sending the owner off stage: %v", err)
	}
	if st := w.stateOf(wStage, wOwner); !st.Speaker {
		t.Errorf("the owner left the stage: %+v", st)
	}
	// Without Speak nobody asks and nobody is brought up.
	w.repo.overs[wStage] = []spaces.SpaceRoomRoleOverride{{SpaceID: wSpace, RoomID: wStage, RoleID: wEveryone, Deny: permissions.PermSpeak}}
	w.svc.OnSpacePermissionsChanged(t.Context(), wSpace)
	if err := w.stage(wCarol, wCarol, StageInput{Hand: &yes}); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("raising a hand without Speak: %v", err)
	}
	if err := w.stage(wOwner, wCarol, StageInput{Speaker: &yes}); !errors.Is(err, ErrCannotSpeak) {
		t.Errorf("inviting someone without Speak: %v", err)
	}
}

// Losing Speak takes a speaker off the stage, and getting it back does not return them.
func TestStageSpeakPermissionLost(t *testing.T) {
	w := stageWorld(t)
	w.joinStage(wCarol)
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	set := func(o ...spaces.SpaceRoomRoleOverride) {
		w.repo.mu.Lock()
		w.repo.overs[wStage] = o
		w.repo.mu.Unlock()
		w.svc.OnSpacePermissionsChanged(t.Context(), wSpace)
	}
	set(spaces.SpaceRoomRoleOverride{SpaceID: wSpace, RoomID: wStage, RoleID: wEveryone, Deny: permissions.PermSpeak})
	if st := w.stateOf(wStage, wCarol); st.Speaker || !st.Suppress {
		t.Fatalf("without Speak: %+v", st)
	}
	set()
	st := w.stateOf(wStage, wCarol)
	if st.Speaker || !st.Suppress {
		t.Fatalf("Speak back: %+v", st)
	}
	if g := w.grant(st); g == nil || g.CanPublish {
		t.Fatalf("grant with Speak back: %+v", g)
	}
}

func TestStageAudienceHasNoVideo(t *testing.T) {
	w := stageWorld(t)
	w.joinStage(wCarol)
	if _, err := w.svc.UpdateSelf(t.Context(), w.users.byID[wCarol], SelfInput{SelfVideo: &yes}); !errors.Is(err, ErrMissingPerm) {
		t.Fatalf("camera from the audience: %v", err)
	}
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	if _, err := w.svc.UpdateSelf(t.Context(), w.users.byID[wCarol], SelfInput{SelfVideo: &yes}); err != nil {
		t.Fatalf("camera on stage: %v", err)
	}
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &no}))
	if st := w.stateOf(wStage, wCarol); st.SelfVideo {
		t.Fatalf("still showing a camera: %+v", st)
	}
}

func (w *world) webhook(event string, st *State) {
	w.t.Helper()
	w.svc.HandleWebhook(w.t.Context(), &livekit.WebhookEvent{Event: event, Room: &livekit.Room{Name: RoomName(st.RoomID)},
		Participant: &livekit.ParticipantInfo{Identity: st.Identity()}})
}

// Losing the connection keeps the place on stage for a moment; leaving, being disconnected or
// being gone for longer does not.
func TestStageSeatSurvivesADroppedConnection(t *testing.T) {
	w := stageWorld(t)
	w.repo.roles[1].Permissions |= permissions.PermMoveMembers
	w.fed.local = map[string]int64{}
	onStage := func() *State {
		t.Helper()
		st := w.joinStage(wCarol).State
		w.fed.local[w.fed.FIDOf(w.users.byID[wCarol])] = wCarol
		w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
		w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
		return st
	}
	st := onStage()
	w.webhook(webhook.EventParticipantLeft, st)
	if w.stateOf(wStage, wCarol) != nil {
		t.Fatal("still there after the webhook")
	}
	res := w.joinStage(wCarol)
	if !res.State.Speaker || res.State.Suppress || !res.State.SelfMute {
		t.Fatalf("back after a drop: %+v", res.State)
	}
	// The seat is used up.
	w.must(w.svc.Leave(t.Context(), wCarol))
	if res = w.joinStage(wCarol); res.State.Speaker {
		t.Fatal("on stage again after leaving")
	}
	w.must(w.svc.Leave(t.Context(), wCarol))
	onStage()
	w.must(w.svc.Disconnect(t.Context(), w.users.byID[wAlice], wSpace, wCarol))
	if res = w.joinStage(wCarol); res.State.Speaker {
		t.Fatal("on stage again after a moderator's disconnect")
	}
}

// A token is valid for hours and says what was true when it was made. Whoever connects with
// one gets what is true now.
func TestConnectingAppliesWhatIsTrueNow(t *testing.T) {
	w := stageWorld(t)
	w.joinStage(wCarol)
	w.fed.local = map[string]int64{w.fed.FIDOf(w.users.byID[wCarol]): wCarol}
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	again := w.joinStage(wCarol) // a rejoin on stage: this token can publish
	if len(tokenSources(t, again.Token)) == 0 {
		t.Fatal("no microphone in a speaker's token")
	}
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &no}))
	w.lk.mu.Lock()
	w.lk.granted = nil
	w.lk.mu.Unlock()
	w.webhook(webhook.EventParticipantJoined, again.State)
	if g := w.grant(again.State); g == nil || g.CanPublish {
		t.Fatalf("connected with an old token: %+v", g)
	}
}

func TestStageMoveArrivesInTheAudience(t *testing.T) {
	w := stageWorld(t)
	w.repo.roles[1].Permissions |= permissions.PermMoveMembers
	w.put(w.state(wLounge, wCarol, "c1"))
	if status := w.patchVoice(t, `{"room_id":"11"}`); status != 204 {
		t.Fatalf("HTTP %d", status)
	}
	if st := w.stateOf(wStage, wCarol); st == nil || st.Speaker || !st.Suppress {
		t.Fatalf("moved into a stage: %+v", st)
	}
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	if status := w.patchVoice(t, `{"room_id":"10"}`); status != 204 {
		t.Fatalf("HTTP %d", status)
	}
	if st := w.stateOf(wLounge, wCarol); st == nil || st.Speaker || st.Suppress {
		t.Fatalf("moved out of a stage: %+v", st)
	}
}

func TestStageBotGoesStraightUp(t *testing.T) {
	w := stageWorld(t)
	w.users.byID[wCarol].Bot = true
	w.joinStage(wCarol)
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	if st := w.stateOf(wStage, wCarol); !st.Speaker || st.SelfMute {
		t.Fatalf("bot: %+v", st)
	}
}

// On a mirror everything is the origin's to decide, one's own hand included.
func TestStageOnAMirrorAsksTheOrigin(t *testing.T) {
	w := stageWorld(t).mirror()
	w.put(w.state(wStage, wCarol, "c1"))
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	w.must(w.stage(wAlice, wCarol, StageInput{Speaker: &yes}))
	if want := []string{"stage:11:3:3", "stage:11:2:3"}; !slices.Equal(w.fed.forward, want) {
		t.Fatalf("forwarded %v, want %v", w.fed.forward, want)
	}
	if st := w.stateOf(wStage, wCarol); st.HandRaisedAt != nil || st.Speaker {
		t.Fatalf("changed here: %+v", st)
	}
}

func TestStageChangesReachTheMirror(t *testing.T) {
	now := time.Now().UTC()
	base := State{SessionID: "s", Ident: "i"}
	for name, change := range map[string]func(*State){
		"hand":    func(s *State) { s.HandRaisedAt = &now },
		"speaker": func(s *State) { s.Speaker = true },
		"invited": func(s *State) { s.Invited = true },
	} {
		other := base
		change(&other)
		if !stateChanged(&base, &other) {
			t.Errorf("%s: not seen as a change", name)
		}
	}
	a, b := now, now.In(time.FixedZone("x", 3600))
	if stateChanged(&State{HandRaisedAt: &a}, &State{HandRaisedAt: &b}) {
		t.Error("the same moment read as a change")
	}
}

// Two writers of one state: neither undoes the other.
func TestStateLock(t *testing.T) {
	w := stageWorld(t)
	w.joinStage(wCarol)
	w.must(w.stage(wCarol, wCarol, StageInput{Hand: &yes}))
	release := w.store.Lock(context.Background(), wStage, wCarol)
	done := make(chan error, 1)
	go func() { done <- w.stage(wAlice, wCarol, StageInput{Speaker: &yes}) }()
	st := w.stateOf(wStage, wCarol)
	time.Sleep(40 * time.Millisecond)
	st.SelfDeaf = true
	w.must(w.store.PutState(t.Context(), st))
	release()
	w.must(<-done)
	if st := w.stateOf(wStage, wCarol); !st.SelfDeaf || !st.Speaker {
		t.Fatalf("a write was lost: %+v", st)
	}
}
