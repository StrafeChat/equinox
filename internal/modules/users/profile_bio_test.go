package users

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/gofiber/fiber/v3"
)

type bioUsers struct {
	auth.UserRepository
	saved string
}

func (r *bioUsers) GetByID(_ context.Context, id int64) (*auth.User, error) {
	return &auth.User{ID: id, Bot: true}, nil
}
func (r *bioUsers) UpdateProfile(_ context.Context, id int64, p *auth.ProfileUpdate) (*auth.User, error) {
	r.saved = *p.Bio
	return &auth.User{ID: id, Bio: r.saved, Bot: id == 8}, nil
}

type bioApps struct{ applications.Repository }

func (bioApps) GetByID(_ context.Context, id int64) (*applications.Application, error) {
	return &applications.Application{ID: id, OwnerID: 7, BotUserID: 8}, nil
}

// Exercise both real HTTP handlers: a bot owner and an account get exactly the same
// boundary, count emoji as one code point, and preserve rich multiline source on save.
func TestBioLimitParity(t *testing.T) {
	for _, route := range []string{"/users/@me", "/applications/8/bot"} {
		for _, tt := range []struct {
			name, bio string
			status    int
		}{
			{"rich multiline", "# Hello\n\n<details><summary>More</summary>\n\n$x^2$\n</details>", 200},
			{"old bot cap", strings.Repeat("x", 1001), 200},
			{"boundary emoji", strings.Repeat("🦊", 8000), 200},
			{"over boundary", strings.Repeat("🦊", 8001), 400},
			{"trimmed boundary", " \n" + strings.Repeat("é", 8000) + "\n ", 200},
		} {
			t.Run(route+"/"+tt.name, func(t *testing.T) {
				repo := &bioUsers{}
				h := NewHandler(repo, nil, nil, nil)
				h.SetApplications(bioApps{})
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, &auth.User{ID: 7}); return c.Next() })
				app.Patch("/users/@me", h.PatchMe)
				app.Patch("/applications/:id/bot", h.PatchBotProfile)
				body, _ := json.Marshal(map[string]string{"bio": tt.bio})
				req := httptest.NewRequest("PATCH", route, strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				res, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != tt.status {
					t.Fatalf("status %d want %d", res.StatusCode, tt.status)
				}
				if tt.status == 200 && repo.saved != strings.TrimSpace(tt.bio) {
					t.Fatal("bio source changed or truncated")
				}
				if tt.status == 400 && repo.saved != "" {
					t.Fatal("invalid bio was written")
				}
			})
		}
	}
}
