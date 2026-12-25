package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestBotRequestsAreCountedOnceByStatus(t *testing.T) {
	var got []int
	SetBotResolver(func(_ context.Context, token string) (*auth.User, error) {
		if token != "good" {
			return nil, nil
		}
		return &auth.User{ID: 5, Bot: true}, nil
	})
	SetBotRequestHook(func(botID int64, status int) {
		if botID != 5 {
			t.Errorf("bot %d", botID)
		}
		got = append(got, status)
	})
	t.Cleanup(func() { SetBotResolver(nil); SetBotRequestHook(nil) })

	need := RequireAuth(nil, nil)
	app := fiber.New()
	app.Use("/twice", need)
	app.Get("/twice", need, func(c fiber.Ctx) error { return c.SendStatus(http.StatusForbidden) })
	app.Get("/ok", need, func(c fiber.Ctx) error { return c.SendString("hi") })
	app.Get("/gone", need, func(fiber.Ctx) error { return fiber.NewError(http.StatusGone) })
	app.Get("/broken", need, func(fiber.Ctx) error { return context.Canceled })
	for _, path := range []string{"/ok", "/twice", "/gone", "/broken"} {
		for _, token := range []string{"good", "bad"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bot "+token)
			if _, err := app.Test(req); err != nil {
				t.Fatal(err)
			}
		}
	}
	if want := []int{200, 403, 410, 500}; !slices.Equal(got, want) {
		t.Fatalf("counted %v, want %v", got, want)
	}
}
