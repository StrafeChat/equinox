package scheduled

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestMissedScheduleHTTP(t *testing.T) {
	w := newWorld()
	it := w.schedule(t, time.Second, Draft{Plaintext: "later"})
	w.at = it.SendAt.Add(catchUp + time.Hour)
	w.sweep(ctx, w.at.Add(-catchUp))
	app := fiber.New()
	app.Get("/scheduled", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: 1})
		return NewHandler(w.Service).List(c)
	})
	res, err := app.Test(httptest.NewRequest("GET", "/scheduled", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		Items []struct {
			Status string
			Error  struct{ Code string }
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || len(out.Items) != 1 || out.Items[0].Status != "failed" || out.Items[0].Error.Code != "schedule_missed" {
		t.Errorf("missed schedule: HTTP %d, %+v", res.StatusCode, out)
	}
	next := w.at.Add(time.Hour)
	edited, err := w.Edit(ctx, 1, it.ID, nil, &next)
	if err != nil || w.JSON(edited)["status"] != "scheduled" {
		t.Fatalf("reschedule: %v", err)
	}
	w.sweepAfter(time.Hour)
	if len(w.msgs.sent) != 1 {
		t.Errorf("sent %d after reschedule", len(w.msgs.sent))
	}
}

func TestScheduleCatchUpBoundary(t *testing.T) {
	for _, late := range []time.Duration{catchUp, catchUp + time.Millisecond} {
		w := newWorld()
		w.schedule(t, time.Second, Draft{Plaintext: "later"})
		w.sweepAfter(late + time.Second)
		if (len(w.msgs.sent) == 1) != (late == catchUp) {
			t.Errorf("late by %v, sent %d", late, len(w.msgs.sent))
		}
	}
	w := newWorld()
	w.msgs.encrypted = true
	it := w.schedule(t, time.Second, Draft{Ciphertext: "sealed"})
	w.sweepAfter(catchUp + 2*time.Hour)
	if w.JSON(w.item(it.ID))["status"] != "due" || len(w.msgs.sent) != 0 {
		t.Error("a device must still be able to send its encrypted draft")
	}
}
