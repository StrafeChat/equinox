package applications

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type botApps struct {
	Repository
	app Application
}

func (r *botApps) GetByID(context.Context, int64) (*Application, error) {
	a := r.app
	return &a, nil
}
func (r *botApps) Update(_ context.Context, a *Application) error { r.app = *a; return nil }
func (r *botApps) AttachBot(_ context.Context, appID, botID int64, at time.Time) error {
	r.app.BotUserID = botID
	r.app.UpdatedAt = at
	return nil
}
func (r *botApps) SetBotToken(context.Context, int64, int64, string) error { return nil }

type botUsers struct {
	auth.UserRepository
	onCreate func()
}

func (u botUsers) UsernameTaken(context.Context, string) (bool, error) { return false, nil }
func (u botUsers) Create(context.Context, *auth.User) error {
	if u.onCreate != nil {
		u.onCreate()
	}
	return nil
}

func TestAddBotKeepsVisibility(t *testing.T) {
	for _, tc := range []struct {
		name           string
		public, change bool
	}{
		{"private", false, false}, {"public", true, false}, {"made private during creation", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &botApps{app: Application{ID: 42, Name: "Helper", OwnerID: 7, BotPublic: tc.public}}
			users := botUsers{}
			if tc.change {
				users.onCreate = func() { repo.app.BotPublic = false }
			}
			h := NewHandler(NewService(repo, users))
			app := fiber.New()
			app.Post("/applications/:id/bot", func(c fiber.Ctx) error {
				c.Locals(auth.LocalsKeyUser, &auth.User{ID: 7})
				return h.AddBot(c)
			})
			resp, err := app.Test(httptest.NewRequest("POST", "/applications/42/bot", nil))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 201 || repo.app.BotUserID != 42 || repo.app.BotPublic != (tc.public && !tc.change) {
				t.Fatalf("HTTP %d, bot %d, public %t", resp.StatusCode, repo.app.BotUserID, repo.app.BotPublic)
			}
		})
	}
}
