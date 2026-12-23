package users

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type presenceRepo struct {
	auth.UserRepository
	user   auth.User
	relays int
}

func (r *presenceRepo) UpdateProfile(_ context.Context, _ int64, p *auth.ProfileUpdate) (*auth.User, error) {
	if p.Presence != nil {
		if p.Presence.Status != nil {
			r.user.Presence.Status = *p.Presence.Status
		}
		if p.Presence.CustomStatus != nil {
			r.user.Presence.CustomStatus = *p.Presence.CustomStatus
		}
	}
	return &r.user, nil
}
func (r *presenceRepo) AfterPresenceChanged(context.Context, *auth.User) { r.relays++ }
func (r *presenceRepo) AfterProfileUpdated(context.Context, *auth.User)  {}

func TestRepeatPresencePatch(t *testing.T) {
	rdb, log := redistest.New()
	defer rdb.Close()
	repo := &presenceRepo{user: auth.User{ID: 7, Spaces: []int64{1, 2}, Presence: auth.UserPresence{Status: "online", Online: true}}}
	h := NewHandler(repo, nil, rdb, nil)
	h.SetFederator(repo)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { u := repo.user; c.Locals(auth.LocalsKeyUser, &u); return c.Next() })
	app.Patch("/users/@me", h.PatchMe)
	for _, tc := range []struct {
		patch   string
		changes int
	}{
		{`{"status":" ONLINE "}`, 0},
		{`{"status":"dnd"}`, 1},
		{`{"status":"dnd"}`, 1},
		{`{"custom_status":"busy"}`, 2},
		{`{"custom_status":" busy "}`, 2},
		{`{"custom_status":""}`, 3},
	} {
		res, err := app.Test(httptest.NewRequest("PATCH", "/users/@me", strings.NewReader(`{"presence":`+tc.patch+`}`)))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 || repo.relays != tc.changes || len(log.Published()) != 3*tc.changes {
			t.Fatalf("%s: status=%d relays=%d publishes=%d, want %d changes", tc.patch, res.StatusCode, repo.relays, len(log.Published()), tc.changes)
		}
	}
}
