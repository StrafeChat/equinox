package rooms

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/gofiber/fiber/v3"
)

type unreadListRepository struct {
	Repository
	room Room
	row  RoomRow
}

func (r *unreadListRepository) ListByUser(context.Context, int64) ([]RoomRow, error) {
	return []RoomRow{r.row}, nil
}
func (r *unreadListRepository) GetByIDs(context.Context, []int64) ([]*Room, error) {
	return []*Room{&r.room}, nil
}
func (r *unreadListRepository) GetParticipants(context.Context, int64) ([]int64, error) {
	return nil, nil
}
func (r *unreadListRepository) GetMentionCounts(context.Context, int64) (map[int64]int, error) {
	return nil, nil
}

func TestListRoomsUsesCurrentRoomTailForUnreadOnLogin(t *testing.T) {
	space, old, latest := int64(99), int64(100), int64(300)
	r := &unreadListRepository{
		room: Room{ID: 61, Type: TypeSpaceText, SpaceID: &space, LastMessageID: &latest},
		row:  RoomRow{RoomID: 61, UserID: 7, LastMessageID: &old, LastReadMessageID: &old},
	}
	s := &Service{repo: r}
	list, err := s.ListRooms(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].LastMessageID == nil || *list[0].LastMessageID != latest {
		t.Fatalf("login advertised stale per-user tail instead of unread room tail: %+v", list)
	}
	if list[0].LastReadMessageID == nil || *list[0].LastReadMessageID != old {
		t.Fatal("room tail refresh changed the user's read position")
	}

	// The REST fallback must advertise the same unread boundary before history
	// is opened, using the real request handler and visibility rule.
	s.spaceChecker = &fakeSpaceChecker{perms: map[int64]int64{61: permissions.PermViewRoom}}
	app := fiber.New()
	app.Get("/rooms", func(c fiber.Ctx) error {
		c.Locals("user", &auth.User{ID: 7})
		return NewHandler(s).List(c)
	})
	res, err := app.Test(httptest.NewRequest(http.MethodGet, "/rooms", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var payload []map[string]interface{}
	if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || len(payload) != 1 || payload[0]["last_message_id"] != "300" || payload[0]["last_read_message_id"] != "100" {
		t.Fatalf("REST room list hid unread history: HTTP %d, %+v", res.StatusCode, payload)
	}
	// Clearing the canonical tail after deletion must not resurrect the old index value.
	r.room.LastMessageID = nil
	list, err = s.ListRooms(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if list[0].LastMessageID != nil {
		t.Fatal("empty room resurrected a stale per-user tail")
	}
}
