package rooms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/gofiber/fiber/v3"
)

type ackRepository struct {
	Repository
	room           Room
	row            RoomRow
	total          int
	baselineWrites int
	onMentionRead  func()
}

func TestAckHTTPKeepsUnreadMentionsUntilTail(t *testing.T) {
	last, read, baseline := int64(300), int64(100), int64(0)
	r := &ackRepository{room: Room{ID: 10, Type: TypePM, LastMessageID: &last}, row: RoomRow{LastReadMessageID: &read, MentionCountBaseline: &baseline}, total: 2}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("user", &auth.User{ID: 7}); return c.Next() })
	app.Post("/rooms/:id/ack", NewHandler(&Service{repo: r}).Ack)
	for _, messageID := range []string{"200", "300"} {
		req := httptest.NewRequest(http.MethodPost, "/rooms/10/ack", strings.NewReader(`{"last_read_message_id":"`+messageID+`"}`))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Fatalf("ACK %s returned %d", messageID, res.StatusCode)
		}
		want := 2
		if messageID == "300" {
			want = 0
		}
		if got := r.row.DisplayMentionCount(r.total); got != want {
			t.Fatalf("ACK %s: mention count %d, want %d", messageID, got, want)
		}
	}
}

func (r *ackRepository) GetByID(context.Context, int64) (*Room, error) {
	room := r.room
	return &room, nil
}
func (r *ackRepository) GetParticipants(context.Context, int64) ([]int64, error) {
	return []int64{7, 8}, nil
}
func (r *ackRepository) GetRoomRow(context.Context, int64, int64) (*RoomRow, error) {
	return &r.row, nil
}
func (r *ackRepository) UpdateReadState(_ context.Context, _, _, msgID int64) error {
	r.row.LastReadMessageID = &msgID
	return nil
}
func (r *ackRepository) GetMentionCount(context.Context, int64, int64) (int, error) {
	if r.onMentionRead != nil {
		r.onMentionRead()
	}
	return r.total, nil
}
func (r *ackRepository) SetMentionCountBaseline(_ context.Context, _, _, baseline int64) error {
	r.baselineWrites++
	r.row.MentionCountBaseline = &baseline
	return nil
}

func TestAckDoesNotClearMentionArrivingDuringRequest(t *testing.T) {
	for _, read := range []int64{100, 300} {
		t.Run(strconv.FormatInt(read, 10), func(t *testing.T) {
			last, baseline := int64(300), int64(0)
			r := &ackRepository{room: Room{ID: 10, Type: TypePM, LastMessageID: &last}, row: RoomRow{LastReadMessageID: &read, MentionCountBaseline: &baseline}, total: 2}
			r.onMentionRead = func() {
				newLast := int64(400)
				r.room.LastMessageID = &newLast
				r.total = 3
			}
			s := &Service{repo: r}
			if err := s.Ack(context.Background(), 7, 10, 300); err != nil {
				t.Fatal(err)
			}
			if r.baselineWrites != 0 {
				t.Fatal("ACK cleared a newer mention that arrived during the request")
			}
		})
	}
}

func TestAckPreservesMentionsBeyondCursor(t *testing.T) {
	for _, requested := range []int64{90, 100, 200, 300} {
		t.Run(strconv.FormatInt(requested, 10), func(t *testing.T) {
			last, read, baseline := int64(300), int64(100), int64(0)
			r := &ackRepository{room: Room{ID: 10, Type: TypePM, LastMessageID: &last}, row: RoomRow{LastReadMessageID: &read, MentionCountBaseline: &baseline}, total: 2}
			s := &Service{repo: r}
			if err := s.Ack(context.Background(), 7, 10, requested); err != nil {
				t.Fatal(err)
			}
			if requested < last {
				if r.baselineWrites != 0 || r.row.DisplayMentionCount(r.total) != 2 {
					t.Fatalf("ACK %d erased mentions after cursor: baseline writes %d, count %d", requested, r.baselineWrites, r.row.DisplayMentionCount(r.total))
				}
			} else if r.row.DisplayMentionCount(r.total) != 0 {
				t.Fatal("caught-up ACK failed to clear mentions")
			}
		})
	}
}
