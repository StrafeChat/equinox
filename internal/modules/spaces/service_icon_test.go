package spaces

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type spaceImageRepo struct {
	*orderRepo
	fail bool
}

func (r *spaceImageRepo) ReplaceSpaceImage(_ context.Context, sid int64, kind, url string, _ time.Time) (string, error) {
	if r.fail {
		return "", errUpdateFailed
	}
	sp := r.spaces[sid]
	field := &sp.Icon
	if kind == "banner" {
		field = &sp.Banner
	}
	old := *field
	*field = url
	return old, nil
}

func TestSpaceImageCleanup(t *testing.T) {
	deleted := make(chan string, 16)
	neb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "DELETE" || req.Header.Get("Authorization") != "Bearer test" {
			t.Errorf("unexpected request %s", req.Method)
		}
		deleted <- req.URL.Path
		w.WriteHeader(204)
	}))
	defer neb.Close()
	cfg := &config.Config{}
	cfg.Nebula.BaseURL = neb.URL
	cfg.Nebula.PublicURL = "https://cdn.example"
	cfg.Nebula.UploadSecret = "test"
	r := &spaceImageRepo{orderRepo: roleFixtureRepo()}
	svc := NewService(r, noRooms{}, nil, nil, cfg)
	svc.runLater = func(fn func()) { fn() }
	sp := r.spaces[rfSpace]
	const icon = "/v1/spaces/icons/500/0123456789abcdef.png"
	const banner = "/v1/spaces/banners/500/abcdef0123456789.jpg"
	sp.Icon = cfg.Nebula.PublicURL + icon
	sp.Banner = neb.URL + banner
	app := fiber.New()
	app.Delete("/spaces/:id/banner", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, person(rfOwnerID))
		return NewHandler(svc, cfg).DeleteSpaceBanner(c)
	})
	res, err := app.Test(httptest.NewRequest("DELETE", "/spaces/500/banner", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || len(deleted) != 1 || <-deleted != banner {
		t.Fatalf("clear banner: HTTP %d", res.StatusCode)
	}
	r.fail = true
	if _, err := svc.UpdateSpaceIcon(t.Context(), rfOwnerID, rfSpace, "new"); err == nil {
		t.Fatal("write should fail")
	}
	r.fail = false
	if _, err := svc.UpdateSpaceIcon(t.Context(), rfOwnerID, rfSpace, neb.URL+icon); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 0 {
		t.Fatal("deleted an active image")
	}
	if _, err := svc.UpdateSpaceIcon(t.Context(), rfOwnerID, rfSpace, "https://remote.example/icon"); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || <-deleted != icon {
		t.Fatal("old icon not removed")
	}
	for _, raw := range []string{"https://remote.example" + icon, neb.URL + "/v1/spaces/icons/501/0123456789abcdef.png", neb.URL + icon + "?x", neb.URL + icon + "/../x", neb.URL + "/v1/avatars/500/0123456789abcdef.png"} {
		svc.releaseSpaceImage(t.Context(), rfSpace, raw, false)
	}
	if len(deleted) != 0 {
		t.Fatal("removed a foreign or malformed key")
	}
	for _, actor := range []int64{0, rfOwnerID} {
		w := newHookWorld()
		w.svc.cfg = cfg
		w.svc.runLater = svc.runLater
		space := w.repo.spaces[rfSpace]
		space.Icon = neb.URL + icon
		space.Banner = neb.URL + banner
		if err := w.svc.deleteSpaceCascade(t.Context(), actor, space); err != nil {
			t.Fatal(err)
		}
		if actor == 0 && len(deleted) != 0 {
			t.Fatal("dropping a mirror removed images")
		}
	}
	if len(deleted) != 2 || <-deleted != icon || <-deleted != banner {
		t.Fatal("space deletion left images behind")
	}
}
