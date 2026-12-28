package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/gofiber/fiber/v3"
)

func TestLiveReactionLimit(t *testing.T) {
	r, db := liveMessages(t)
	for _, stmt := range []string{
		"CREATE TABLE cluster_leases (name text PRIMARY KEY, owner_token text, generation bigint, lease_expires_at timestamp, updated_at timestamp)",
		"CREATE TABLE message_reactions (room_id bigint, message_id bigint, emoji text, user_id bigint, created_at timestamp, PRIMARY KEY ((room_id,message_id),emoji,user_id))",
	} {
		if err := db.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	if err := r.Create(ctx, &Message{RoomID: mirrorRoom, ID: 901, SenderID: bob, Plaintext: "hello"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < MaxReactionsPerMessage; i++ {
		if err := r.AddReaction(ctx, mirrorRoom, 901, bob, fmt.Sprintf("custom:%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	put := func(emoji int) int {
		w := newMirrorWorld()
		w.svc.federator = nil
		w.svc.repo = &repo{session: db}
		w.auth.perms[alice] |= permissions.PermAddReactions
		app := fiber.New()
		app.Put("/rooms/:id/messages/:msg_id/reactions/:emoji", func(c fiber.Ctx) error {
			c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice})
			return NewHandler(w.svc).AddReaction(c)
		})
		req := httptest.NewRequest("PUT", fmt.Sprintf("/rooms/%d/messages/901/reactions/custom:%d", mirrorRoom, emoji), nil)
		res, err := app.Test(req, fiber.TestConfig{Timeout: 15 * time.Second})
		if err != nil {
			t.Error(err)
			return 0
		}
		res.Body.Close()
		return res.StatusCode
	}
	const writers = 6
	start := make(chan struct{})
	done := make(chan int, writers)
	for i := range writers {
		go func() { <-start; done <- put(100 + i) }()
	}
	close(start)
	codes := map[int]int{}
	for range writers {
		codes[<-done]++
	}
	rows, err := r.ListReactions(ctx, mirrorRoom, 901)
	if err != nil || len(rows) != MaxReactionsPerMessage || codes[200] != 1 || codes[400] != writers-1 {
		t.Fatalf("HTTP %v, rows %d, err %v", codes, len(rows), err)
	}
	if put(1) != 200 || put(1) != 200 {
		t.Fatal("joining or repeating an existing reaction at capacity failed")
	}
	rows, err = r.ListReactions(ctx, mirrorRoom, 901)
	if err != nil || len(rows) != MaxReactionsPerMessage+1 {
		t.Fatalf("rows after repeat: %d, err %v", len(rows), err)
	}
	var leases int
	if err := db.Session.Query("SELECT count(*) FROM cluster_leases").Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("outstanding reaction leases %d, err %v", leases, err)
	}
}

// Fail if the tooltip falls back to loading reactions for unrelated emoji.
type reactorsOnly struct{ Repository }

func (reactorsOnly) ListReactions(context.Context, int64, int64) ([]Reaction, error) {
	return nil, errors.New("unexpected full reaction scan")
}

func TestLiveReactionPeople(t *testing.T) {
	r, db := liveMessages(t)
	if err := db.ExecStmt("CREATE TABLE message_reactions (room_id bigint, message_id bigint, emoji text, user_id bigint, created_at timestamp, PRIMARY KEY ((room_id,message_id),emoji,user_id))"); err != nil {
		t.Fatal(err)
	}
	for uid, emoji := range map[int64]string{alice: "👍", bob: "👍", carol: "👋"} {
		if err := r.AddReaction(t.Context(), mirrorRoom, 901, uid, emoji); err != nil {
			t.Fatal(err)
		}
	}
	w := newBrWorld(nil)
	w.svc.repo = reactorsOnly{r}
	app := fiber.New()
	app.Get("/rooms/:id/messages/:msg_id/reactions/:emoji", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice})
		return NewHandler(w.svc).ListReactors(c)
	})
	res, err := app.Test(httptest.NewRequest("GET", fmt.Sprintf("/rooms/%d/messages/901/reactions/%%F0%%9F%%91%%8D", mirrorRoom), nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("reactors HTTP %d", res.StatusCode)
	}
	var users []struct {
		ID      string
		Deleted bool
	}
	if err := json.NewDecoder(res.Body).Decode(&users); err != nil {
		t.Fatal(err)
	}
	if len(users) != 2 || users[0].ID != id.Format(alice) || users[0].Deleted || users[1].ID != id.Format(bob) || !users[1].Deleted {
		t.Fatalf("wrong reactors: %+v", users)
	}
}
