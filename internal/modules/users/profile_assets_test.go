package users

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type assetUsers struct {
	auth.UserRepository
	writes int
	last   *auth.ProfileUpdate
}

func (r *assetUsers) UpdateProfile(_ context.Context, id int64, p *auth.ProfileUpdate) (*auth.User, error) {
	r.writes++
	r.last = p
	return &auth.User{ID: id}, nil
}

func TestProfileImagesStayOnInstanceCDN(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nebula.PublicURL = "https://cdn.example/files/"
	repo := &assetUsers{}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, &auth.User{ID: 7}); return c.Next() })
	app.Patch("/users/@me", NewHandler(repo, nil, nil, cfg).PatchMe)
	for _, field := range []string{"avatar", "banner"} {
		for _, tc := range []struct {
			url    string
			status int
		}{
			{"", 200}, {"https://cdn.example/files/v1/object", 200},
			{"https://cdn.example/files/v1/attachments/42/a%20b.png", 200},
			{"https://cdn.example/files/v1/profile-media/avatars/7/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png", 400},
			{"https://cdn.example/files/v1/profile-media/banners/8/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.png", 400},
			{"https://cdn.example/files/v1/%70rofile-media/avatars/7/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png", 400},
			{"https://other.example/v1/image", 400}, {"https://cdn.example.other.example/files/v1/object", 400},
			{"https://cdn.example@other.example/files/v1/object", 400}, {"https://cdn.example/files/elsewhere", 400},
		} {
			body, _ := json.Marshal(map[string]string{field: tc.url})
			before := repo.writes
			res, err := app.Test(httptest.NewRequest("PATCH", "/users/@me", strings.NewReader(string(body))))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != tc.status || (repo.writes != before) != (tc.status == 200) {
				t.Errorf("%s %q: status %d, writes %d", field, tc.url, res.StatusCode, repo.writes-before)
			}
		}
	}
}

func TestEchoedManagedAvatarDoesNotReinstallCachedURL(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nebula.PublicURL = "https://cdn.test"
	stale := cfg.Nebula.PublicURL + "/v1/profile-media/avatars/7/" + strings.Repeat("a", 32) + ".png"
	repo := &assetUsers{}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: 7, Avatar: stale})
		return c.Next()
	})
	app.Patch("/users/@me", NewHandler(repo, nil, nil, cfg).PatchMe)
	body, _ := json.Marshal(map[string]string{"avatar": stale, "bio": "hello"})
	res, err := app.Test(httptest.NewRequest("PATCH", "/users/@me", strings.NewReader(string(body))))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || repo.last == nil || repo.last.Avatar != nil || repo.last.Bio == nil {
		t.Fatalf("stale URL written: HTTP %d, %+v", res.StatusCode, repo.last)
	}
}
