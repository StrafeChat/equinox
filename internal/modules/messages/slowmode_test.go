package messages

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/redistest"
)

func TestRejectedSendDoesNotSpendSlowmode(t *testing.T) {
	w := newEmbedWorld()
	w.rooms.room.SlowmodeSeconds = 60
	w.svc.redis, _ = redistest.New()
	defer w.svc.redis.Close()
	h := NewHandler(w.svc)
	send := func(body string, want int) {
		t.Helper()
		status, reply := sendBody(t, h, &auth.User{ID: alice}, "POST", body)
		if status != want {
			t.Fatalf("status %d, want %d: %v", status, want, reply)
		}
	}
	w.policy.policy = &spaces.SendPolicy{VerificationLevel: spaces.VerificationHigh, JoinedAt: time.Now()}
	send(`{"plaintext":"hello"}`, 403)
	w.policy.policy = &spaces.SendPolicy{AutomodFlags: spaces.AutomodInviteLinks}
	send(`{"plaintext":"https://elsewhere.example/invite/abcdef"}`, 400)
	send(`{"plaintext":"corrected"}`, 201)
	send(`{"plaintext":"second"}`, 429)
}

func TestRejectedPuppetSendDoesNotSpendSlowmode(t *testing.T) {
	space := int64(mirrorSpace)
	w := newBrWorld(&rooms.Room{ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space, SlowmodeSeconds: 30})
	w.auth.policy = spaces.SendPolicy{AutomodFlags: spaces.AutomodInviteLinks}
	_, err := w.svc.CreateFromBridge(context.Background(), &BridgeSend{BridgeID: bridgeID, DriverID: driver, PuppetID: puppetOne, RoomID: mirrorRoom, Content: "https://elsewhere.example/invite/abcdef"})
	if !errors.Is(err, ErrAutomod) {
		t.Fatalf("want automod rejection, got %v", err)
	}
	w.send(t, BridgeSend{MessageID: 821, Content: "corrected"})
}

type failingSend struct {
	Repository
	beforeError func()
}

func (r failingSend) Create(context.Context, *Message) error {
	r.beforeError()
	return errors.New("insert failed")
}

func TestSlowmodeFailedInsertRedis(t *testing.T) {
	raw := os.Getenv("MESSAGES_TEST_REDIS")
	if raw == "" {
		t.Skip("set MESSAGES_TEST_REDIS to test the conditional release against Redis")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	defer rdb.Close()
	ctx := context.Background()
	space := int64(mirrorSpace)
	room := &rooms.Room{ID: id.Next(), Type: rooms.TypeSpaceText, SpaceID: &space, SlowmodeSeconds: 60}
	key := "slowmode:" + id.Format(alice) + ":" + id.Format(room.ID)
	defer rdb.Del(ctx, key)
	for _, replaced := range []bool{false, true} {
		s := &Service{redis: rdb, repo: failingSend{beforeError: func() {
			if n, err := rdb.Exists(ctx, key).Result(); err != nil || n != 1 {
				t.Fatalf("no reservation: %v", err)
			}
			if replaced {
				if err := rdb.Set(ctx, key, "next", time.Minute).Err(); err != nil {
					t.Fatal(err)
				}
			}
		}}}
		if err := s.createWithSlowmode(ctx, room, &Message{SenderID: alice}, 0); err == nil {
			t.Fatal("expected failed insert")
		}
		value, err := rdb.Get(ctx, key).Result()
		if (!replaced && err != redis.Nil) || (replaced && (err != nil || value != "next")) {
			t.Fatalf("replacement=%t, unexpected reservation after insert error: %v", replaced, err)
		}
	}
}
