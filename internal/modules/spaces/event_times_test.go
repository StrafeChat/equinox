package spaces

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/gofiber/fiber/v3"
)

func TestWeeklyEventInputTimesHTTP(t *testing.T) {
	w := newEventWorld(t)
	h := NewHandler(w.svc, nil)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, person(rfModID)); return c.Next() })
	app.Post("/spaces/:id/events", h.CreateEvent)
	app.Patch("/spaces/:id/events/:eventId", h.PatchEvent)
	path := fmt.Sprintf("/spaces/%d/events", rfSpace)
	send := func(method, url string, in *EventInput, want int) {
		t.Helper()
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := app.Test(httptest.NewRequest(method, url, bytes.NewReader(data)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s %s: got %d want %d", method, url, resp.StatusCode, want)
		}
	}
	weekly := func(offset time.Duration) *EventInput {
		in := w.input(offset, "")
		in.Recurrence = ptr(RecurrenceWeekly)
		return in
	}
	send("POST", path, weekly(-week), 400)
	send("POST", path, weekly(-2*time.Hour), 400)
	send("POST", path, weekly(-time.Hour), 201)
	e := w.create(t, weekly(time.Hour))
	url := fmt.Sprintf("%s/%d", path, e.ID)
	send("PATCH", url, weekly(-week), 400)
	w.now = w.now.Add(2 * week)
	send("PATCH", url, &EventInput{Title: ptr("New title")}, 200)
	send("PATCH", url, &EventInput{EndAt: ptr(w.now.Add(4 * time.Hour))}, 200)
}
