package webhooks

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

// Each HTTP request goes through a separate service backed by the same
// disposable Scylla keyspace. One slot is left in each contest.
func TestLiveWebhookLimits(t *testing.T) {
	db := scratchKeyspace(t)
	if err := db.ExecStmt("CREATE TABLE cluster_leases (name text PRIMARY KEY, owner_token text, generation bigint, lease_expires_at timestamp, updated_at timestamp)"); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store := NewRepository(db)
	worldFor := func(roomMax, spaceMax int) *world {
		w := newWorld(t)
		w.svc.repo = NewRepository(db)
		w.svc.cfg.PerRoom = roomMax
		w.svc.cfg.PerSpace = spaceMax
		return w
	}
	race := func(t *testing.T, roomMax, spaceMax int, request func(int) (string, string, string)) {
		t.Helper()
		start := make(chan struct{})
		results := make(chan int, 6)
		for i := range cap(results) {
			app := worldFor(roomMax, spaceMax).app()
			method, path, body := request(i)
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("X-Test-User", "1")
			req.Header.Set("Content-Type", "application/json")
			go func() {
				<-start
				res, err := app.Test(req, fiber.TestConfig{Timeout: 15 * time.Second})
				if err != nil {
					t.Error(err)
					results <- 0
					return
				}
				res.Body.Close()
				results <- res.StatusCode
			}()
		}
		close(start)
		winners := 0
		for range cap(results) {
			switch code := <-results; code {
			case 200, 201:
				winners++
			case 409:
			default:
				t.Errorf("unexpected HTTP %d", code)
			}
		}
		if winners != 1 {
			t.Errorf("accepted %d writes for one slot", winners)
		}
	}
	clear := func(t *testing.T) {
		t.Helper()
		list, err := store.ListBySpace(ctx, fxSpace)
		if err != nil {
			t.Fatal(err)
		}
		for i := range list {
			if err := store.Delete(ctx, &list[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("space", func(t *testing.T) {
		defer clear(t)
		race(t, 10, 1, func(i int) (string, string, string) {
			return "POST", fmt.Sprintf("/rooms/%d/webhooks", roomA+i%2), `{"name":"News"}`
		})
		if n, err := store.CountBySpace(ctx, fxSpace); err != nil || n != 1 {
			t.Errorf("space has %d webhooks: %v", n, err)
		}
	})
	t.Run("room", func(t *testing.T) {
		defer clear(t)
		w := worldFor(10, 10)
		var ids []int64
		for range 3 {
			ids = append(ids, w.create(t, owner, roomB, "Original").Webhook.ID)
		}
		race(t, 1, 10, func(i int) (string, string, string) {
			if i < len(ids) {
				return "PATCH", fmt.Sprintf("/webhooks/%d", ids[i]), `{"room_id":"100","name":"Moved"}`
			}
			return "POST", "/rooms/100/webhooks", `{"name":"New"}`
		})
		if n, err := store.CountByRoom(ctx, roomA); err != nil || n != 1 {
			t.Errorf("destination has %d webhooks: %v", n, err)
		}
		for _, id := range ids {
			got, err := store.Get(ctx, id)
			if err != nil || got == nil {
				t.Fatalf("read webhook: %v", err)
			}
			if (got.Name == "Moved") != (got.RoomID == roomA) {
				t.Errorf("partial move of %d", id)
			}
		}
	})
	var n int
	if err := db.Session.Query("SELECT count(*) FROM cluster_leases").Scan(&n); err != nil || n != 0 {
		t.Errorf("remaining leases: %d, %v", n, err)
	}
}
