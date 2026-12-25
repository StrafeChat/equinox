package messages

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

func TestLiveRoomPins(t *testing.T) {
	r, db := liveMessages(t)
	for _, stmt := range []string{
		"CREATE TABLE room_pins (room_id bigint, pinned_at timestamp, message_id bigint, pinned_by bigint, PRIMARY KEY (room_id,pinned_at,message_id)) WITH CLUSTERING ORDER BY (pinned_at DESC,message_id DESC)",
		"CREATE TABLE cluster_leases (name text PRIMARY KEY, owner_token text, generation bigint, lease_expires_at timestamp, updated_at timestamp)",
	} {
		if err := db.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	const room = 7
	for i := int64(1); i <= 60; i++ {
		if err := r.Create(ctx, &Message{RoomID: room, ID: i, SenderID: alice, Plaintext: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	newAPI := func() *fiber.App {
		s := &Service{repo: &repo{session: db}, rooms: participantRooms{&fakeRooms{room: &rooms.Room{ID: room}}}}
		h := NewHandler(s)
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice}); return c.Next() })
		app.Put("/rooms/:id/messages/:msg_id/pin", h.Pin)
		app.Delete("/rooms/:id/messages/:msg_id/pin", h.Unpin)
		return app
	}
	request := func(app *fiber.App, method string, mid int64) int {
		resp, err := app.Test(httptest.NewRequest(method, fmt.Sprintf("/rooms/7/messages/%d/pin", mid), nil), fiber.TestConfig{Timeout: 15 * time.Second})
		if err != nil {
			t.Error(err)
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	race := func(same bool) int {
		var wg sync.WaitGroup
		var results [6]int
		start := make(chan struct{})
		for i := range results {
			app := newAPI()
			mid := int64(i + 51)
			if same {
				mid = 1
			}
			wg.Go(func() { <-start; results[i] = request(app, "PUT", mid) })
		}
		close(start)
		wg.Wait()
		n := 0
		for _, code := range results {
			if code == 204 {
				n++
			} else if code != 400 {
				t.Errorf("unexpected HTTP status %d", code)
			}
		}
		return n
	}
	rows := func() int {
		var count int
		if err := db.Session.Query("SELECT count(*) FROM room_pins WHERE room_id=?", room).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if n := race(true); n != 6 {
		t.Errorf("successful identical requests %d", n)
	}
	if n := rows(); n != 1 {
		t.Errorf("one message has %d pin rows", n)
	}
	all, err := r.List(ctx, room, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	notices := 0
	for _, m := range all {
		if m.SystemType == SystemMessagePinned {
			notices++
		}
	}
	if notices != 1 {
		t.Errorf("one pin posted %d notices", notices)
	}
	// A duplicate left by a previous version, with a different timestamp.
	seed := func(mid int64, at time.Time) {
		if err := db.Session.Query("INSERT INTO room_pins (room_id,pinned_at,message_id,pinned_by) VALUES (?,?,?,?)", room, at, mid, alice).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Add(-time.Hour)
	seed(1, now)
	seed(2, now.Add(2*time.Hour)) // already unpinned, newer than the real pin
	if pins, err := r.ListPins(ctx, room, 1); err != nil || len(pins) != 1 || pins[0].MessageID != 1 {
		t.Fatalf("newest live pin: %v, %v", pins, err)
	}
	api := newAPI()
	if code := request(api, "DELETE", 1); code != 204 || rows() != 0 {
		t.Errorf("unpin returned %d leaving %d rows", code, rows())
	}
	seed(1, now)
	if code := request(api, "DELETE", 1); code != 204 || rows() != 0 {
		t.Errorf("repeated unpin: %d", code)
	}
	for mid := int64(2); mid <= 50; mid++ {
		seed(mid, now)
		if err := db.Session.Query("UPDATE messages SET pinned_at=?,pinned_by=? WHERE room_id=? AND id=?", now, alice, room, mid).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	if n := race(false); n != 1 || rows() != MaxPinsPerRoom {
		t.Errorf("last slot admitted %d requests, total %d", n, rows())
	}
	if code := request(api, "PUT", 2); code != 204 {
		t.Errorf("repeated pin at capacity: %d", code)
	}
	if _, err := r.SoftDelete(ctx, room, 2); err != nil {
		t.Fatal(err)
	}
	if code := request(api, "PUT", 2); code != 404 {
		t.Errorf("pin deleted message: %d", code)
	}
	if code := request(api, "PUT", 1); code != 204 || rows() != MaxPinsPerRoom {
		t.Errorf("reclaim deleted pin: HTTP %d, total %d", code, rows())
	}
	if pins, err := r.ListPins(ctx, room, MaxPinsPerRoom); err != nil || len(pins) != MaxPinsPerRoom {
		t.Errorf("live pins %d: %v", len(pins), err)
	}
}
