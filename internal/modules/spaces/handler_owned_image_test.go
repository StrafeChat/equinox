package spaces

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/profilemedia"
)

type ownedImageRepo struct {
	*profileRepo
	profilemedia.Index
	mayHaveWritten bool
	conflict       bool
}

func (r *ownedImageRepo) ImageOrigin(context.Context, int64) (string, error) { return "", nil }
func (r *ownedImageRepo) SwapSpaceImage(_ context.Context, _ int64, slot profilemedia.Slot, raw string, _ time.Time) (string, error) {
	if r.conflict {
		return "", profilemedia.ErrBusy
	}
	var field *string
	if slot == profilemedia.SpaceIcon {
		field = &r.space.Icon
	} else {
		field = &r.space.Banner
	}
	old := *field
	*field = raw
	if r.mayHaveWritten {
		return "", profilemedia.ErrUnknown
	}
	return old, nil
}
func (r *ownedImageRepo) Tracked(context.Context, int64, profilemedia.Slot, string) (bool, error) {
	return true, nil
}
func (r *ownedImageRepo) Remember(context.Context, int64, profilemedia.Slot, string) error {
	return nil
}
func (r *ownedImageRepo) Retire(context.Context, int64, profilemedia.Slot, string) error { return nil }
func (r *ownedImageRepo) Forget(context.Context, int64, profilemedia.Slot, string) error { return nil }
func (r *ownedImageRepo) ImageIndex() profilemedia.Index                                 { return r }
func TestSpaceImageReplacementHTTP(t *testing.T) {
	cfg, puts, deletes := uploadNebulaStub(t)
	r := &ownedImageRepo{profileRepo: profileFixture()}
	r.space.Banner = "https://another.test/v1/old.jpg"
	svc := NewService(r, nil, nil, nil, cfg)
	h := NewHandler(svc, cfg)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, &auth.User{ID: pfOwner}); return c.Next() })
	app.Post("/spaces/:id/icon", h.PostSpaceIcon)
	app.Post("/spaces/:id/banner", h.PostSpaceBanner)
	app.Delete("/spaces/:id/banner", h.DeleteSpaceBanner)
	upload := func(kind string, code int) string {
		body, ct := multipartFile(t, "file", "photo.png", []byte("png"))
		req := httptest.NewRequest("POST", "/spaces/100/"+kind, body)
		req.Header.Set("Content-Type", ct)
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != code {
			t.Fatalf("POST %s = %d, want %d", kind, res.StatusCode, code)
		}
		return (<-puts).key
	}
	readDeleted := func(want string) {
		t.Helper()
		select {
		case key := <-deletes:
			if key != want {
				t.Fatalf("deleted %q not %q", key, want)
			}
		case <-time.After(time.Second):
			t.Fatal("missing DELETE")
		}
	}
	icon := upload("icon", 200)
	if !strings.HasPrefix(icon, "profile-media/spaces/icons/100/") {
		t.Fatal(icon)
	}
	banner := upload("banner", 200)
	if !strings.HasPrefix(banner, "profile-media/spaces/banners/100/") {
		t.Fatal(banner)
	}
	next := upload("icon", 200)
	readDeleted(icon)
	if next == icon {
		t.Fatal("reused key")
	}
	if _, err := svc.UpdateSpaceIcon(t.Context(), 1, 100, r.space.Banner); err != errUploadSpaceImage {
		t.Fatal("URL-only write attached disposable banner", err)
	}
	res, err := app.Test(httptest.NewRequest("DELETE", "/spaces/100/banner", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	readDeleted(banner)
	live := r.space.Icon
	r.conflict = true
	rejected := upload("icon", 409)
	readDeleted(rejected)
	if r.space.Icon != live {
		t.Fatal("failed swap changed active space icon")
	}
	r.conflict = false
	r.mayHaveWritten = true
	upload("icon", 500)
	select {
	case key := <-deletes:
		t.Fatalf("uncertain write deleted object %s", key)
	default:
	}
}
