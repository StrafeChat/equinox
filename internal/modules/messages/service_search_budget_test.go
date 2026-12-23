package messages

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

type searchRooms struct {
	rooms.Repository
	count int
}

func (r searchRooms) ListBySpace(context.Context, int64) ([]rooms.RoomBySpaceRow, error) {
	rows := make([]rooms.RoomBySpaceRow, r.count)
	for i := range rows {
		rows[i].RoomID = int64(i + 1)
	}
	return rows, nil
}

func (r searchRooms) GetByIDs(_ context.Context, ids []int64) ([]*rooms.Room, error) {
	out := make([]*rooms.Room, len(ids))
	for i, id := range ids {
		out[i] = &rooms.Room{ID: id, Type: rooms.TypeSpaceText}
	}
	return out, nil
}

type searchHistory struct {
	Repository
	scanned atomic.Int64
}

func (r *searchHistory) ListSearchRows(_ context.Context, roomID int64, before *int64, limit int) ([]Message, error) {
	r.scanned.Add(int64(limit))
	top := roomID * 10000
	if before != nil {
		top = min(top, *before)
	}
	rows := make([]Message, limit)
	for i := range rows {
		rows[i] = Message{ID: top - int64(i) - 1, RoomID: roomID}
	}
	return rows, nil
}

func TestSearchSpaceScanBudget(t *testing.T) {
	for _, count := range []int{500, 23} {
		w := newMirrorWorld()
		history := &searchHistory{}
		w.svc.federator = nil
		w.svc.repo = history
		w.svc.rooms = searchRooms{count: count}
		app := fiber.New()
		app.Get("/spaces/:id/messages/search", func(c fiber.Ctx) error {
			c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice})
			return (&Handler{svc: w.svc}).SearchSpace(c)
		})
		res, err := app.Test(httptest.NewRequest("GET", "/spaces/7/messages/search?q=absent", nil), fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Rooms  int    `json:"rooms_searched"`
			Cursor string `json:"next_before_id"`
		}
		err = json.NewDecoder(res.Body).Decode(&page)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || page.Rooms != count || page.Cursor == "" {
			t.Fatalf("status %d, page %+v, err %v", res.StatusCode, page, err)
		}
		if n := history.scanned.Load(); n > spaceScanCap {
			t.Errorf("%d rooms scanned %d rows, budget %d", count, n, spaceScanCap)
		}
	}
}

func TestRoomFilterOmitsSystemNotices(t *testing.T) {
	w := newMirrorWorld()
	w.svc.federator = nil
	w.repo.stored[8] = &Message{ID: 8, RoomID: mirrorRoom, SystemType: SystemMessagePinned}
	w.repo.stored[7] = &Message{ID: 7, RoomID: mirrorRoom, SenderID: bob, Plaintext: "hello"}
	app := fiber.New()
	app.Get("/spaces/:id/messages/search", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice})
		return (&Handler{svc: w.svc}).SearchSpace(c)
	})
	res, err := app.Test(httptest.NewRequest("GET", "/spaces/7/messages/search?in=100", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var page struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(res.Body).Decode(&page); err != nil || res.StatusCode != 200 || len(page.Messages) != 1 || page.Messages[0].ID != "7" {
		t.Fatalf("room filter: HTTP %d, messages %+v, err %v", res.StatusCode, page.Messages, err)
	}
}
