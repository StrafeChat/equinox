package routes

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestProfilePatchLimitPerAccount(t *testing.T) {
	middleware.SetBotResolver(func(_ context.Context, token string) (*auth.User, error) {
		id := int64(1)
		if token == "second" {
			id = 2
		}
		return &auth.User{ID: id, Bot: true}, nil
	})
	defer middleware.SetBotResolver(nil)
	app := fiber.New()
	SetupUsersRoutes(Deps{App: app, Config: &config.Config{}})
	check := func(token string, want int) {
		t.Helper()
		// An empty patch reaches validation without writing a profile.
		req := httptest.NewRequest("PATCH", "/users/@me", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bot "+token)
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("status %d, want %d", res.StatusCode, want)
		}
		if want == 429 && res.Header.Get("Retry-After") == "" {
			t.Fatal("missing Retry-After")
		}
	}
	for range 20 {
		check("first", 400)
	}
	check("first", 429)
	check("second", 400)
}
