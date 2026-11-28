package webhooks

import (
	"context"
	"errors"
	"testing"
)

type recFollowers struct{ gone []int64 }

func (r *recFollowers) Unfollowed(_ context.Context, wh *Webhook) { r.gone = append(r.gone, wh.ID) }

func TestFollowerWebhooks(t *testing.T) {
	w := newWorld(t)
	rec := &recFollowers{}
	w.svc.SetFollowerHooks(rec)
	ctx := context.Background()
	src := FollowSource{SpaceID: 77, RoomID: 700, SpaceName: "Strafe News", RoomName: "news"}

	// Manage Webhooks in the target, a plain text room hosted here.
	if _, err := w.svc.FollowTarget(ctx, w.user(viewer), roomA, src); err == nil {
		t.Fatal("a viewer made a follow")
	}
	if _, err := w.svc.FollowTarget(ctx, w.user(owner), roomE2EE, src); !errors.Is(err, ErrRoomEncrypted) {
		t.Fatalf("encrypted room: %v", err)
	}
	if _, err := w.svc.FollowTarget(ctx, w.user(owner), roomVoice, src); !errors.Is(err, ErrFollowRoom) {
		t.Fatalf("voice room: %v", err)
	}
	room, err := w.svc.FollowTarget(ctx, w.user(manager), roomA, src)
	if err != nil {
		t.Fatal(err)
	}
	wh, err := w.svc.CreateFollower(ctx, w.user(manager), room, src)
	if err != nil {
		t.Fatal(err)
	}
	if !wh.IsFollower() || wh.Name != "Strafe News" || wh.TokenHash != "" || !wh.FollowsFrom("", 700) {
		t.Fatalf("follower %+v", wh)
	}
	if a := w.spaces.last(); a.changes["via"].New != "follow" {
		t.Fatalf("audit %+v", a)
	}
	if _, err := w.svc.FollowTarget(ctx, w.user(manager), roomA, src); !errors.Is(err, ErrAlreadyFollowing) {
		t.Fatalf("twice: %v", err)
	}

	// Listed with the room's webhooks, saying what it follows; no token, no move, no pings.
	list, err := w.svc.ListRoom(ctx, w.user(manager), roomA)
	if err != nil || len(list) != 1 {
		t.Fatalf("list %v %v", list, err)
	}
	if v := w.svc.JSON(ctx, wh, View{}); v["source"].(map[string]interface{})["label"] != "Strafe News #news" {
		t.Fatalf("view %+v", v)
	}
	var ue *UnsupportedFieldError
	if _, err := w.svc.ResetToken(ctx, w.user(manager), wh.ID, ""); !errors.As(err, &ue) {
		t.Fatalf("token reset: %v", err)
	}
	to := int64(roomB)
	if _, err := w.svc.Patch(ctx, w.user(owner), wh.ID, PatchInput{RoomID: &to}); !errors.As(err, &ue) {
		t.Fatalf("move: %v", err)
	}
	if _, err := w.svc.authenticate(ctx, wh.ID, Credential{Token: "swh_anything"}); err == nil {
		t.Fatal("a follower executed with a token")
	}

	// Deleting it is unfollowing.
	if err := w.svc.Delete(ctx, w.user(manager), wh.ID, ""); err != nil {
		t.Fatal(err)
	}
	if len(rec.gone) != 1 || rec.gone[0] != wh.ID {
		t.Fatalf("unfollowed %v", rec.gone)
	}

	// The source going removes a follower, logged as such; another source's is left alone.
	wh2, _ := w.svc.CreateFollower(ctx, w.user(owner), room, src)
	w.svc.RemoveFollower(ctx, wh2.ID, "", 999)
	if got, _ := w.repo.Get(ctx, wh2.ID); got == nil {
		t.Fatal("removed by the wrong source")
	}
	w.svc.RemoveFollower(ctx, wh2.ID, "", 700)
	if got, _ := w.repo.Get(ctx, wh2.ID); got != nil {
		t.Fatal("source gone left the follower")
	}
	if a := w.spaces.last(); a.changes["via"].New != "source_gone" {
		t.Fatalf("audit %+v", a)
	}
}
