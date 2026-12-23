package messages

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

type aroundHistory struct{ *fakeMessages }

func (h aroundHistory) List(_ context.Context, _ int64, before *int64, limit int) ([]Message, error) {
	return aroundPage(*before, -1, limit), nil
}
func (h aroundHistory) ListAfter(_ context.Context, _, after int64, limit int) ([]Message, error) {
	return aroundPage(after, 1, limit), nil
}

func aroundPage(start, step int64, limit int) []Message {
	if limit <= 0 {
		limit = 50 // Repository default
	}
	out := make([]Message, limit)
	for i := range out {
		out[i].ID = start + step*int64(i+1)
	}
	return out
}

func TestAroundLimit(t *testing.T) {
	w := newMirrorWorld()
	w.svc.federator = nil
	w.svc.repo = aroundHistory{w.repo}
	w.repo.stored[200] = &Message{ID: 200}
	for _, present := range []bool{true, false} {
		if !present {
			delete(w.repo.stored, 200)
		}
		for _, limit := range []int{1, 2, 3, 50, 99, 100} {
			got, _, err := w.svc.ListAroundWithReactions(context.Background(), alice, mirrorRoom, 200, limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != limit {
				t.Errorf("present=%t limit=%d: got %d messages", present, limit, len(got))
				continue
			}
			for i, m := range got {
				want := int64(200 - limit/2 + i)
				if !present && want >= 200 {
					want++
				}
				if m.ID != want {
					t.Errorf("present=%t limit=%d at %d: got %d want %d", present, limit, i, m.ID, want)
					break
				}
			}
		}
	}
}

func TestAroundSingleMessageHTTP(t *testing.T) {
	w := newMirrorWorld()
	w.svc.federator = nil
	w.svc.repo = aroundHistory{w.repo}
	w.repo.stored[200] = &Message{ID: 200, RoomID: mirrorRoom, SenderID: alice}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice}); return c.Next() })
	app.Get("/rooms/:id/messages", NewHandler(w.svc).List)
	res, err := app.Test(httptest.NewRequest("GET", "/rooms/100/messages?around=200&limit=1", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var page []struct{ ID string }
	if err := json.NewDecoder(res.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || len(page) != 1 || page[0].ID != "200" {
		t.Fatalf("status %d, page %v", res.StatusCode, page)
	}
}

// Older origins return both half-pages plus the target, or 101 rows for limit=1.
type oversizedOrigin struct{ *fakeFederator }

func (f oversizedOrigin) ListAroundRemote(context.Context, string, *rooms.Room, int64, int64, int) ([]Message, map[int64][]ReactionSummary, error) {
	return aroundPage(149, 1, 101), nil, nil
}

func TestAroundOlderOrigin(t *testing.T) {
	w := newMirrorWorld()
	w.svc.federator = oversizedOrigin{w.fed}
	got, _, err := w.svc.ListAroundWithReactions(context.Background(), alice, mirrorRoom, 200, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != 200 {
		t.Fatalf("expected only target from older origin, got %d messages", len(got))
	}
}
