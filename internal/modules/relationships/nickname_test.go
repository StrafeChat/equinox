package relationships

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestNicknameCharacters(t *testing.T) {
	svc, repo, users, _ := newTestService(t)
	svc.redis = nil
	alice := users.byID[aliceID]
	alice.Relationships = []int64{bobID}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, alice); return c.Next() })
	app.Patch("/users/@me/relationships/:user_id", NewHandler(svc).Patch)
	for _, n := range []int{32, 33, 0} {
		nickname := strings.Repeat("ł", n)
		req := httptest.NewRequest("PATCH", "/users/@me/relationships/2", strings.NewReader(`{"nickname":"`+nickname+`"}`))
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		want := 204
		if n > 32 {
			want = 400
		}
		if res.StatusCode != want {
			t.Errorf("%d characters: status %d, want %d", n, res.StatusCode, want)
		}
		if got := repo.nicknames[[2]int64{aliceID, bobID}]; got != strings.Repeat("ł", min(n, 32)) {
			t.Errorf("%d characters: saved %q", n, got)
		}
	}
}
