package messages

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

type lostEdit struct{ Repository }

func (lostEdit) Update(context.Context, int64, int64, string, string, *string, *string, *MentionWrite) (*Message, error) {
	return nil, nil
}

func TestEditLostToDelete(t *testing.T) {
	w := newMirrorWorld()
	w.svc.federator = nil
	w.repo.stored[901] = &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Plaintext: "old"}
	w.svc.spaceAuth = &brPolicyAuth{fakeAuth: w.auth}
	w.svc.repo = lostEdit{w.repo}
	if _, err := w.svc.Edit(t.Context(), alice, mirrorRoom, 901, &EditMessageInput{Plaintext: "new"}); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("edit: %v", err)
	}
	app := fiber.New()
	app.Patch("/rooms/:id/messages/:msg_id", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: alice})
		return NewHandler(w.svc).Edit(c)
	})
	resp, err := app.Test(httptest.NewRequest("PATCH", "/rooms/"+id.Format(mirrorRoom)+"/messages/901", strings.NewReader(`{"plaintext":"new"}`)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("edit returned %d", resp.StatusCode)
	}
}

func TestRepeatedDeleteCountsOnce(t *testing.T) {
	w := newMirrorWorld()
	w.svc.federator = nil
	w.rooms.room.Type = rooms.TypeThread
	hooks := &countingHooks{}
	w.svc.SetThreadHooks(hooks)
	msg := &Message{ID: 901, RoomID: mirrorRoom, SenderID: alice, Mentions: []int64{bob}}
	w.rooms.totals[bob] = 2
	w.repo.stored[msg.ID] = msg
	// Both callers saw the live message before either delete committed.
	for range 2 {
		if err := w.svc.removeMessage(t.Context(), w.rooms.room, mirrorRoom, nil, msg, alice, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.rooms.decremented) != 1 || w.rooms.decremented[0] != bob {
		t.Errorf("mention decrements: %v", w.rooms.decremented)
	}
	if hooks.deleted != 1 {
		t.Errorf("thread count decremented %d times", hooks.deleted)
	}
}

func TestAbsentReactionIsSilent(t *testing.T) {
	w := newBrWorld(nil)
	ctx := t.Context()
	msg := w.send(t, BridgeSend{MessageID: 841, Content: "hello"})
	if err := w.repo.AddReaction(ctx, mirrorRoom, msg.ID, driver, "👍"); err != nil {
		t.Fatal(err)
	}
	sum, err := w.svc.RemoveReaction(ctx, alice, mirrorRoom, msg.ID, "👍")
	if err != nil || len(sum) != 1 || sum[0].Count != 1 || sum[0].Me {
		t.Fatalf("remaining: %+v, %v", sum, err)
	}
	if err := w.svc.RemoveReactionFederated(ctx, mirrorRoom, msg.ID, alice, "👍"); err != nil {
		t.Fatal(err)
	}
	p := PuppetRef{BridgeID: bridgeID, PuppetID: puppetTwo, Name: "Bob"}
	if _, err := w.svc.ReactAsPuppet(ctx, mirrorRoom, msg.ID, p, "👍", true); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.ReactAsPuppetFederated(ctx, mirrorRoom, msg.ID, p, "👍", true); err != nil {
		t.Fatal(err)
	}
	if n := len(eventsOf(w.mem, "MESSAGE_REACTION_REMOVE")); n != 0 || len(w.feed.reactions) != 0 {
		t.Errorf("absent reaction emitted %d gateway events and %v", n, w.feed.reactions)
	}
	for range 2 {
		if _, err := w.svc.RemoveReaction(ctx, driver, mirrorRoom, msg.ID, "👍"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(eventsOf(w.mem, "MESSAGE_REACTION_REMOVE")); n != 1 || len(w.feed.reactions) != 1 {
		t.Errorf("repeated removal emitted %d gateway events and %v", n, w.feed.reactions)
	}
}
