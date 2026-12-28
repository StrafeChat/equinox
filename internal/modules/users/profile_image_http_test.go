package users

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/gofiber/fiber/v3"
)

type changingImages struct {
	auth.UserRepository
	u auth.User
}

func (r *changingImages) ReplaceProfileImages(_ context.Context, uid int64, p *auth.ProfileUpdate) (*auth.User, auth.ProfileImages, error) {
	old := auth.ProfileImages{Avatar: r.u.Avatar, Banner: r.u.Banner}
	if p.Avatar != nil {
		r.u.Avatar = *p.Avatar
	}
	if p.Banner != nil {
		r.u.Banner = *p.Banner
	}
	u := r.u
	return &u, old, nil
}

func TestReleaseReplacedProfileImages(t *testing.T) {
	deleted := make(chan string, 4)
	neb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing upload credentials")
		}
		switch r.Method {
		case "DELETE":
			deleted <- r.URL.Path
		case "PUT":
			w.WriteHeader(http.StatusCreated)
			return
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
		w.WriteHeader(204)
	}))
	defer neb.Close()
	cfg := &config.Config{}
	cfg.Nebula.BaseURL = neb.URL
	cfg.Nebula.PublicURL = "https://cdn.example"
	cfg.Nebula.AvatarMaxBytes = 1024
	cfg.Nebula.UploadSecret = "test"
	const shared = "/v1/avatars/7/a.png"
	repo := &changingImages{u: auth.User{ID: 7, Avatar: cfg.Nebula.PublicURL + shared, Banner: neb.URL + shared}}
	h := NewHandler(repo, nil, nil, cfg)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: 7, Avatar: cfg.Nebula.PublicURL + "/v1/avatars/7/stale.png"})
		return c.Next()
	})
	app.Patch("/users/@me", h.PatchMe)
	app.Post("/users/@me/avatar", h.PostAvatar)
	send := func(req *http.Request) {
		t.Helper()
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d", req.URL, res.StatusCode)
		}
	}
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	f, err := form.CreateFormFile("file", "avatar.png")
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("image"))
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/users/@me/avatar", &buf)
	req.Header.Set("Content-Type", form.FormDataContentType())
	send(req)
	uploaded := strings.TrimPrefix(repo.u.Avatar, cfg.Nebula.PublicURL)
	if uploaded == shared || !strings.HasPrefix(uploaded, "/v1/avatars/7/") {
		t.Fatalf("unexpected upload %q", uploaded)
	}
	select {
	case key := <-deleted:
		t.Fatalf("premature deletion %q", key)
	case <-time.After(100 * time.Millisecond):
	}
	for _, tc := range []struct{ body, key string }{{`{"banner":""}`, shared}, {`{"avatar":""}`, uploaded}} {
		send(httptest.NewRequest("PATCH", "/users/@me", strings.NewReader(tc.body)))
		select {
		case key := <-deleted:
			if key != tc.key {
				t.Fatalf("deleted %q, want %q", key, tc.key)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing deletion %q", tc.key)
		}
	}
}
