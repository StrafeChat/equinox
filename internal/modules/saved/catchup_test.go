package saved

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestMissedReminderHTTP(t *testing.T) {
	w := newWorld()
	w.save(t, 5, time.Second)
	w.save(t, 6, 2*time.Second)
	w.at = w.at.Add(time.Second)
	w.sweep(t.Context(), w.at)
	w.at = w.at.Add(catchUp + 2*time.Hour)
	w.sweep(t.Context(), w.at.Add(-catchUp))
	app := fiber.New()
	app.Get("/saved", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: 1})
		return NewHandler(w.Service, nil).List(c)
	})
	check := func(missed bool) {
		t.Helper()
		res, err := app.Test(httptest.NewRequest("GET", "/saved", nil))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct {
			Items []struct {
				ID     string     `json:"message_id"`
				Failed bool       `json:"reminder_failed"`
				Fired  *time.Time `json:"reminded_at"`
			}
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 200 || len(out.Items) != 2 {
			t.Fatalf("HTTP %d, %v", res.StatusCode, out)
		}
		for _, it := range out.Items {
			if it.Failed != (missed && it.ID == "6") || (it.Fired != nil) != (it.ID == "5") {
				t.Errorf("missed=%t, %+v", missed, it)
			}
		}
	}
	check(true)
	w.save(t, 6, time.Minute)
	check(false)
}

func TestReminderCatchUpBoundary(t *testing.T) {
	for _, late := range []time.Duration{catchUp, catchUp + time.Millisecond} {
		w := newWorld()
		w.save(t, 5, time.Second)
		from := w.at
		w.at = w.at.Add(late + time.Second)
		w.sweep(t.Context(), from)
		if (len(w.msgs.pushed) == 1) != (late == catchUp) {
			t.Errorf("late by %v, pushed %d", late, len(w.msgs.pushed))
		}
	}
}
