package spaces

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type publicCountRepo struct {
	*visRepo
	fullReads, pages int
}

func (r *publicCountRepo) ListMembers(ctx context.Context, spaceID int64) ([]SpaceMember, error) {
	r.fullReads++
	return r.visRepo.ListMembers(ctx, spaceID)
}

func (r *publicCountRepo) ListMembersPage(ctx context.Context, spaceID, after int64, limit int) ([]SpaceMember, error) {
	r.pages++
	return r.visRepo.ListMembersPage(ctx, spaceID, after, limit)
}

func TestPublicCountsDoNotCacheAccess(t *testing.T) {
	w := newVisWorld()
	rdb, cache := redistest.New()
	defer rdb.Close()
	r := &publicCountRepo{visRepo: w.repo}
	w.svc.repo, w.svc.redis = r, rdb
	r.spaces[rfSpace].WidgetEnabled = true
	r.invites = []SpaceInvite{{SpaceID: rfSpace, Code: "preview"}}
	w.users.users[rfOwnerID].Presence = auth.UserPresence{Online: true}
	w.users.users[rfAdminID].Presence = auth.UserPresence{Online: true, Status: "invisible"}
	for i := int64(1000); i < 1100; i++ {
		r.members[rfSpace][i] = &SpaceMember{UserID: i, SpaceID: rfSpace}
	}
	h := NewHandler(w.svc, w.svc.cfg)
	app := fiber.New()
	app.Get("/widget/:id", h.Widget)
	app.Get("/invite/:code", h.InvitePreview)
	check := func(path string, status int) {
		t.Helper()
		res, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s HTTP %d, want %d", path, res.StatusCode, status)
		}
		if status != 200 {
			return
		}
		var body struct {
			Members int  `json:"member_count"`
			Online  *int `json:"presence_count"`
		}
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Members != len(r.members[rfSpace]) || body.Online != nil && *body.Online != 1 {
			t.Fatalf("%s wrong counts: %+v", path, body)
		}
	}
	widget := "/widget/" + id.Format(rfSpace)
	for range 2 {
		check("/invite/preview", 200)
		check(widget, 200)
	}
	if r.fullReads != 0 || r.pages != 4 {
		t.Fatalf("full reads %d, page reads %d, want 0 and 4", r.fullReads, r.pages)
	}
	key := "space:public:widget:" + id.Format(rfSpace)
	if cache.TTL(key) != 30*time.Second {
		t.Fatalf("widget cache TTL %s", cache.TTL(key))
	}
	r.invites = nil
	r.spaces[rfSpace].WidgetEnabled = false
	check("/invite/preview", 404)
	check(widget, 404)
}
