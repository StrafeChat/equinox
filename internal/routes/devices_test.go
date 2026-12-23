package routes

import (
	"context"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// usersByID answers GetByID from a map; every other method is the nil embedded interface
// and is never reached by the bot branch of the key gate.
type usersByID struct {
	auth.UserRepository
	m map[int64]*auth.User
}

func (u usersByID) GetByID(_ context.Context, id int64) (*auth.User, error) { return u.m[id], nil }

func TestBotKeyExchangeNeedsSharedVoiceRoom(t *testing.T) {
	const human, bot, other int64 = 1, 2, 3
	users := usersByID{m: map[int64]*auth.User{
		human: {ID: human},
		bot:   {ID: bot, Bot: true},
		other: {ID: other},
	}}
	inVoice := map[int64]int64{}
	c := &relationshipChecker{users: users, voiceRoom: func(_ context.Context, id int64) (int64, bool, error) {
		r, ok := inVoice[id]
		return r, ok, nil
	}}
	ctx := context.Background()
	check := func(a, b int64, want bool, why string) {
		t.Helper()
		got, err := c.CanExchangeKeys(ctx, a, b)
		if err != nil || got != want {
			t.Fatalf("%s: CanExchangeKeys(%d, %d) = %v, %v; want %v", why, a, b, got, err, want)
		}
	}

	check(human, bot, false, "nobody in voice")
	inVoice[bot] = 10
	check(human, bot, false, "only the bot in voice")
	inVoice[human] = 11
	check(human, bot, false, "different voice rooms")
	inVoice[human] = 10
	check(human, bot, true, "same voice room")
	check(bot, human, true, "same voice room, bot asking")

	users.m[human].Blocks = []int64{bot}
	check(human, bot, false, "a block still wins")
	users.m[human].Blocks = nil

	c.voiceRoom = nil
	check(human, bot, false, "voice off")
}

// In a room hosted elsewhere the relay about whoever just joined can be behind their keys: the
// gate asks the host before it refuses, and only about rooms one of the two is in.
func TestBotKeyExchangeAsksTheHostBeforeRefusing(t *testing.T) {
	const human, bot int64 = 1, 2
	users := usersByID{m: map[int64]*auth.User{human: {ID: human}, bot: {ID: bot, Bot: true}}}
	inVoice := map[int64]int64{}
	var asked []int64
	joins := false
	c := &relationshipChecker{
		users:     users,
		voiceRoom: func(_ context.Context, id int64) (int64, bool, error) { r, ok := inVoice[id]; return r, ok, nil },
		refreshVoice: func(_ context.Context, roomID int64) bool {
			asked = append(asked, roomID)
			if joins {
				inVoice[human] = roomID
			}
			return true
		},
	}
	can := func() bool {
		t.Helper()
		ok, err := c.CanExchangeKeys(context.Background(), human, bot)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if can() || len(asked) != 0 {
		t.Fatalf("nobody in voice: asked about %v", asked)
	}
	inVoice[bot] = 10
	if can() || len(asked) != 1 {
		t.Fatalf("the host does not have them either, yet allowed (asked %v)", asked)
	}
	joins = true
	if !can() {
		t.Fatal("the host has them in the call: refused")
	}
	asked = nil
	if !can() || len(asked) != 0 {
		t.Fatalf("already known here, asked about %v", asked)
	}
}

// Someone from another instance can be listed in the bot's room while their pointer still
// names an earlier call elsewhere.
func TestBotKeyExchangeGoesByWhoIsInTheRoom(t *testing.T) {
	const human, bot int64 = 1, 2
	users := usersByID{m: map[int64]*auth.User{human: {ID: human}, bot: {ID: bot, Bot: true}}}
	c := &relationshipChecker{
		users:       users,
		voiceRoom:   func(_ context.Context, id int64) (int64, bool, error) { return 10 + id, true, nil },
		inVoiceRoom: func(_ context.Context, roomID, id int64) (bool, error) { return roomID == 10+bot && id == human, nil },
	}
	if ok, err := c.CanExchangeKeys(context.Background(), human, bot); err != nil || !ok {
		t.Fatalf("%v, %v", ok, err)
	}
}
