package webhooks

import (
	"errors"
	"testing"
)

func TestSharedWebhookLimits(t *testing.T) {
	ctx := t.Context()
	w := newBridgeWorld(t)
	w.svc.cfg.PerRoom = 2
	w.svc.cfg.PerSpace = 3
	w.svc.cfg.BridgesPerSpace = 1
	source := FollowSource{SpaceID: 77, RoomID: 700, SpaceName: "News"}
	target, err := w.svc.FollowTarget(ctx, w.user(owner), roomA, source)
	if err != nil {
		t.Fatal(err)
	}
	w.bridge(t, nil)
	var bridgeLimit *BridgeLimitError
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomB, CreateBridgeInput{Platform: "irc", Name: "IRC"}); !errors.As(err, &bridgeLimit) || bridgeLimit.Scope != "space" {
		t.Fatalf("bridge space limit: %v", err)
	}
	hook := w.create(t, owner, roomA, "Updates").Webhook
	// Another writer filled the room after the follow was authorized.
	var limit *LimitError
	if _, err := w.svc.CreateFollower(ctx, w.user(owner), target, source); !errors.As(err, &limit) || limit.Scope != "room" {
		t.Fatalf("late follow: %v", err)
	}
	if err := w.svc.Delete(ctx, w.user(owner), hook.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.CreateFollower(ctx, w.user(owner), target, source); err != nil {
		t.Fatal(err)
	}
	w.create(t, owner, roomB, "Releases")
	if _, err := w.svc.Create(ctx, w.user(owner), roomB, CreateInput{Name: "Full"}); !errors.As(err, &limit) || limit.Scope != "space" {
		t.Fatalf("combined space limit: %v", err)
	}
}

func TestWebhookMoveAtSpaceLimit(t *testing.T) {
	w := newWorld(t)
	w.svc.cfg.PerSpace = 1
	ctx := t.Context()
	old := w.create(t, owner, roomA, "Original").Webhook
	moved, err := w.svc.Patch(ctx, w.user(owner), old.ID, PatchInput{RoomID: ptr(int64(roomB)), Name: ptr("Moved")})
	if err != nil || moved.RoomID != roomB || moved.Name != "Moved" {
		t.Fatalf("move at capacity: %v", err)
	}
	if err := w.svc.deleteWebhook(ctx, old); !errors.Is(err, ErrUnknownWebhook) {
		t.Fatalf("stale delete: %v", err)
	}
	if err := w.svc.placeWebhook(ctx, moved, roomA); !errors.Is(err, ErrUnknownWebhook) {
		t.Fatalf("stale move: %v", err)
	}
	if got, err := w.repo.Get(ctx, old.ID); err != nil || got == nil || got.RoomID != roomB {
		t.Errorf("lost moved webhook: %v", err)
	}
}
