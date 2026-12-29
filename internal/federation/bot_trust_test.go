package federation

import (
	"context"
	"errors"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

type bannedIDs map[int64]bool

func (b bannedIDs) BanReason(_ context.Context, id int64) (bool, string, error) {
	return b[id], "", nil
}

func TestABlockedBotsMessagesComeInEmpty(t *testing.T) {
	ctx := context.Background()
	m := embedMirror(t, fiber.New())
	m.s.SetBans(bannedIDs{mmShadow: true})
	ev := m.event(901, mmShadow, "buy now")
	ev.Embeds = []messages.Embed{{Title: "t"}}
	msg, err := m.s.messageFromEvent(ctx, "a.example", m.sc, ev)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Flags != messages.FlagWithheld || msg.Plaintext != "" || len(msg.Embeds()) != 0 || msg.SenderID != mmShadow || msg.ID != 901 {
		t.Errorf("%+v", msg)
	}
	if _, err := m.s.applyMessageEvent(ctx, "a.example", m.sc, ev); !errors.Is(err, errSuspended) {
		t.Errorf("news of it: %v", err)
	}
	// A peer cannot make a message look withheld.
	m.s.blocked.m = nil
	m.s.SetBans(bannedIDs{})
	ev.Flags = messages.FlagWithheld
	if msg, err = m.s.messageFromEvent(ctx, "a.example", m.sc, ev); err != nil || msg.Flags != 0 || msg.Plaintext != "buy now" {
		t.Errorf("%+v %v", msg, err)
	}
}

func TestOnlyRemoteAccountsAreBlockedByFederation(t *testing.T) {
	rid := int64(5)
	s := &Service{bans: bannedIDs{1: true, 2: true, 3: true}}
	for name, tc := range map[string]struct {
		u    *auth.User
		want bool
	}{
		"a bot elsewhere":    {&auth.User{ID: 1, Bot: true, HomeDomain: "a.example", RemoteID: &rid}, true},
		"a person elsewhere": {&auth.User{ID: 2, HomeDomain: "a.example", RemoteID: &rid}, true},
		"a person here":      {&auth.User{ID: 1}, false},
		"a bot here":         {&auth.User{ID: 3, Bot: true}, false},
		"another bot":        {&auth.User{ID: 4, Bot: true, HomeDomain: "a.example", RemoteID: &rid}, false},
	} {
		if got := s.suspended(context.Background(), tc.u); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
