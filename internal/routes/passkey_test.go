package routes

import (
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestPasskeyRegistrationLimits(t *testing.T) {
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		id := int64(101)
		if c.Get("X-Test-Account") == "other" {
			id++
		}
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: id})
		return c.Next()
	})
	for _, step := range []string{"begin", "finish"} {
		app.Post("/"+step, passkeyRegistrationLimiter(step), func(c fiber.Ctx) error { return c.SendStatus(204) })
	}
	for _, path := range []string{"/begin", "/finish"} {
		check := func(account string, want int) {
			t.Helper()
			req := httptest.NewRequest("POST", path, nil)
			req.Header.Set("X-Test-Account", account)
			res, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != want || want == 429 && res.Header.Get("Retry-After") == "" {
				t.Fatalf("%s %s: HTTP %d, want %d, retry %q", path, account, res.StatusCode, want, res.Header.Get("Retry-After"))
			}
		}
		for range 10 {
			check("person", 204)
		}
		check("person", 429)
		check("other", 204)
	}
}
