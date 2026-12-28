package announcements

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// Drive the real publish entry point as Alice. Bob follows it both locally and
// remotely; Carol's remote follow in this test shares the same peer but not his grant.
func TestFollowingNeedsCurrentView(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	local, err := f.svc.Follow(ctx, userBob, annRoom, target)
	if err != nil {
		t.Fatal(err)
	}
	const peer = "c.example"
	if err := f.svc.RemoteFollow(ctx, peer, userBob, annRoom, 7); err != nil {
		t.Fatal(err)
	}
	// Another authorized follower on the same peer; use an origin actor id distinct
	// from both the remote webhook ids and the local webhook creator.
	carol := &auth.User{ID: 102}
	f.sp.perms[[2]int64{carol.ID, annRoom}] = f.sp.perms[[2]int64{bob, annRoom}]
	if err := f.svc.RemoteFollow(ctx, peer, carol, annRoom, 8); err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	h := NewHandler(f.svc, func(c fiber.Ctx, m *messages.Message) error { return c.JSON(fiber.Map{"id": m.ID}) })
	app.Post("/rooms/:id/messages/:message_id/crosspost", func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, userAlice); return c.Next() }, h.Publish)
	publish := func(id int64) {
		t.Helper()
		f.message(id, annRoom, alice, "news")
		req := httptest.NewRequest(http.MethodPost, "/rooms/10/messages/"+strconv.FormatInt(id, 10)+"/crosspost", nil)
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("publish: HTTP %d", res.StatusCode)
		}
	}
	publish(1)
	if len(f.msgs.created) != 1 || f.msgs.created[0].WebhookID != local.WebhookID ||
		len(f.fed.deliveries[peer]) != 1 || len(f.fed.deliveries[peer][0].Webhooks) != 2 {
		t.Fatalf("authorized followers missed publication")
	}
	delete(f.sp.perms, [2]int64{bob, annRoom})
	publish(2)
	room, _ := f.svc.rooms.GetByID(ctx, annRoom)
	f.svc.PublishedEdited(ctx, room, f.msgs.msgs[1])
	if len(f.msgs.created) != 1 || len(f.msgs.updated) != 0 {
		t.Fatal("local follow received content after access ended")
	}
	d := f.fed.deliveries[peer]
	if len(d) != 3 || d[1].Op != OpCreate || d[2].Op != OpUpdate {
		t.Fatalf("remote deliveries: %+v", d)
	}
	for _, change := range d[1:] {
		if len(change.Webhooks) != 1 || change.Webhooks[0] != 8 {
			t.Fatalf("remote follow received content after access ended: %+v", change)
		}
	}
	f.svc.PublishedDeleted(ctx, room, f.msgs.msgs[1])
	d = f.fed.deliveries[peer]
	if len(f.msgs.deleted) != 1 || len(d) != 4 || d[3].Op != OpDelete || len(d[3].Webhooks) != 2 {
		t.Fatal("lost access stopped deletion of a previous copy")
	}
}

// A local webhook row has an immutable creator. An old remote follow has no
// verifiable origin actor and must not silently borrow access from another follow.
func TestLegacyFollowsAndPermissionReadFailure(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	_, err := f.svc.Follow(ctx, userBob, annRoom, target)
	if err != nil {
		t.Fatal(err)
	}
	f.repo.followers[annRoom][0].ActorID = 0
	if err := f.repo.AddFollower(ctx, &Follower{SourceRoomID: annRoom, Domain: "peer.example", WebhookID: 7}); err != nil {
		t.Fatal(err)
	}
	f.message(1, annRoom, alice, "v1")
	if _, err := f.svc.Publish(ctx, userAlice, annRoom, 1); err != nil {
		t.Fatal(err)
	}
	if len(f.msgs.created) != 1 || len(f.fed.deliveries) != 0 {
		t.Fatal("legacy fallback accepted the wrong follows")
	}
	room, _ := f.svc.rooms.GetByID(ctx, annRoom)
	f.sp.errFor = map[int64]error{bob: errors.New("permission store unavailable")}
	f.svc.PublishedEdited(ctx, room, f.msgs.msgs[1])
	if len(f.msgs.updated) != 0 {
		t.Fatal("permission lookup error allowed an edit")
	}
	delete(f.sp.errFor, bob)
	f.svc.PublishedEdited(ctx, room, f.msgs.msgs[1])
	if len(f.msgs.updated) != 1 {
		t.Fatal("temporary permission failure discarded a valid follow")
	}
}

func TestQueuedContentRequiresSameCurrentPeerFollow(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	const peer = "c.example"
	for _, tc := range []struct {
		domain string
		hook   int64
		actor  *auth.User
	}{
		{peer, 1, userBob}, {peer, 2, userAlice}, {peer, 3, userAlice}, {"other.example", 4, userAlice},
	} {
		if err := f.svc.RemoteFollow(ctx, tc.domain, tc.actor, annRoom, tc.hook); err != nil {
			t.Fatal(err)
		}
	}
	delete(f.sp.perms, [2]int64{bob, annRoom})
	allowed, err := f.svc.AllowedRemoteHooks(ctx, annRoom, peer, []int64{1, 2, 4, 5})
	if err != nil || len(allowed) != 1 || allowed[0] != 2 {
		t.Fatalf("queued recipients %v, %v", allowed, err)
	}
	f.sp.errFor = map[int64]error{alice: errors.New("store unavailable")}
	if got, err := f.svc.AllowedRemoteHooks(ctx, annRoom, peer, []int64{2}); err == nil || len(got) != 0 {
		t.Fatalf("transient error should not send or consume relay: %v, %v", got, err)
	}
}
