package spaces

import (
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/gofiber/fiber/v3"
)

func TestEventPeoplePrivacyHTTP(t *testing.T) {
	w := newEventWorld(t)
	w.svc.userRepo = &profileUsers{users: map[int64]*auth.User{rfMemberID: person(rfMemberID)}}
	e := w.create(t, w.input(time.Hour, ""))
	if _, err := w.svc.AnswerEvent(t.Context(), person(rfMemberID), rfSpace, e.ID, RSVPDeclined, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		actor  int64
		status string
		want   int
	}{
		{rfPlainID, RSVPDeclined, 403}, {rfModID, RSVPDeclined, 200}, {rfPlainID, RSVPGoing, 200}, {rfPlainID, RSVPInterested, 200},
	} {
		app := fiber.New()
		app.Get("/spaces/:id/events/:eventId/people", func(c fiber.Ctx) error {
			c.Locals(auth.LocalsKeyUser, person(tc.actor))
			return NewHandler(w.svc, nil).EventPeople(c)
		})
		path := fmt.Sprintf("/spaces/%d/events/%d/people?status=%s", rfSpace, e.ID, tc.status)
		resp, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != tc.want || strings.Contains(string(body), fmt.Sprintf(`"id":"%d"`, rfMemberID)) != (tc.actor == rfModID) {
			t.Errorf("%d %s: %d %s", tc.actor, tc.status, resp.StatusCode, body)
		}
	}
}
