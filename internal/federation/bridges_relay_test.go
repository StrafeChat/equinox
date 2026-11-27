package federation

import (
	"context"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// Bridged messages across instances: the driving bot is the sender, the masquerade names the
// bridge and the puppet. A mirror keeps that only from the origin, only in a plaintext room.

func bridgedEvent(m *mirrorMsgs, msgID int64, name string) MessageEvent {
	ev := m.event(msgID, rpMemberB, "hello from discord")
	colour := 0xE74C3C
	ev.Masquerade = &MasqueradeWire{
		Kind: messages.MasqueradeBridge, Name: name, Avatar: "https://cdn.discordapp.com/avatars/81/a.png", Colour: &colour,
		Bridge: &BridgeWire{ID: "6000", Name: "Discord #general", Platform: "other", PlatformName: "Mastodon", PuppetID: "6101",
			ExternalBot: true, ProfileURL: "https://example.social/@alice"},
	}
	return ev
}

func TestABridgedMessageFromTheOrigin(t *testing.T) {
	ctx := context.Background()
	m := msgMirror(t, fiber.New())
	if _, err := m.s.applyMessageEvent(ctx, "a.example", m.sc, bridgedEvent(m, 911, "Alice")); err != nil {
		t.Fatal(err)
	}
	got := m.store.stored[911]
	if got == nil || got.SenderID != rpMemberB || got.WebhookID == nil || *got.WebhookID != 6000 || !got.IsBridgeMessage() || got.IsWebhookMessage() {
		t.Fatalf("stored %+v", got)
	}
	q := got.Masquerade()
	if q.Name != "Alice" || q.Bridge != "6000" || q.Puppet != "6101" || q.Platform != "other" || q.PlatformName != "Mastodon" ||
		q.WebhookName != "Discord #general" || !q.ExternalBot || q.ProfileURL != "https://example.social/@alice" ||
		q.Colour == nil || *q.Colour != 0xE74C3C || q.Avatar != "https://cdn.discordapp.com/avatars/81/a.png" {
		t.Errorf("masquerade %+v", q)
	}

	// Relayed on, it says the same (and never an external user id: the wire has none).
	wire := m.s.messageEvent(ctx, m.event(911, rpMemberB, "").Room, got, nil)
	if wire.Sender == nil || wire.Masquerade == nil || wire.Masquerade.Bridge == nil || wire.Masquerade.Bridge.PuppetID != "6101" ||
		wire.Masquerade.Bridge.PlatformName != "Mastodon" || wire.Webhook != nil {
		t.Errorf("wire %+v", wire)
	}

	// A reserved name becomes "Bridged user"; the message stays.
	if _, err := m.s.applyMessageEvent(ctx, "a.example", m.sc, bridgedEvent(m, 912, "Ｓｔｒａｆｅ")); err != nil {
		t.Fatal(err)
	}
	if q := m.store.stored[912].Masquerade(); q == nil || q.Name != "Bridged user" {
		t.Errorf("reserved name kept: %+v", q)
	}
}

func TestABridgedMessageOnlyFromTheOriginAndInPlaintext(t *testing.T) {
	ctx := context.Background()
	// Another instance says a member's message is someone else's: it stays the member's.
	m := msgMirror(t, fiber.New())
	if _, err := m.s.applyMessageEvent(ctx, "c.example", m.sc, bridgedEvent(m, 921, "Alice")); err == nil {
		if got := m.store.stored[921]; got != nil && (got.WebhookID != nil || got.Masquerade() != nil) {
			t.Fatalf("a non-origin's masquerade was kept: %+v", got)
		}
	}

	// An encrypted room never holds a masquerade (nor any plaintext the server wrote).
	m = msgMirror(t, fiber.New())
	on := true
	m.sc.room.E2EEEnabled = &on
	if _, err := m.s.applyMessageEvent(ctx, "a.example", m.sc, bridgedEvent(m, 922, "Alice")); err == nil {
		if got := m.store.stored[922]; got != nil && (got.WebhookID != nil || got.Masquerade() != nil) {
			t.Fatalf("an encrypted room kept the masquerade: %+v", got)
		}
	}

	// A masquerade without its bridge, or with ids that don't parse, is the bot's own message.
	m = msgMirror(t, fiber.New())
	ev := bridgedEvent(m, 923, "Alice")
	ev.Masquerade.Bridge.PuppetID = "not-an-id"
	if _, err := m.s.applyMessageEvent(ctx, "a.example", m.sc, ev); err != nil {
		t.Fatal(err)
	}
	if got := m.store.stored[923]; got == nil || got.WebhookID != nil || got.Masquerade() != nil || got.SenderID != rpMemberB {
		t.Errorf("bad ids kept: %+v", got)
	}
}

func TestPuppetReactionsOnlyFromTheOrigin(t *testing.T) {
	m := msgMirror(t, fiber.New())
	wire := &PuppetWire{BridgeID: "6000", PuppetID: "6101", Name: "Bob", Avatar: "https://cdn.discordapp.com/b.png", Platform: "other", PlatformName: "Mastodon"}
	p, ok := m.s.puppetFromEvent("a.example", m.sc, wire)
	if !ok || p.BridgeID != 6000 || p.PuppetID != 6101 || p.Name != "Bob" || p.Platform != "other" || p.PlatformName != "Mastodon" || p.Avatar == "" {
		t.Fatalf("from the origin: %v %+v", ok, p)
	}
	if _, ok := m.s.puppetFromEvent("c.example", m.sc, wire); ok {
		t.Error("a reaction by a puppet from an instance that is not the origin was taken")
	}
	// Unknown platforms are "other"; a known one carries no name; a bad name is replaced.
	p, _ = m.s.puppetFromEvent("a.example", m.sc, &PuppetWire{BridgeID: "6000", PuppetID: "6102", Name: "admin", Platform: "myspace", PlatformName: "x"})
	if p.Platform != "other" || p.Name != "Bridged user" {
		t.Errorf("cleaned %+v", p)
	}
	p, _ = m.s.puppetFromEvent("a.example", m.sc, &PuppetWire{BridgeID: "6000", PuppetID: "6103", Name: "Cy", Platform: "discord", PlatformName: "Fake"})
	if p.Platform != "discord" || p.PlatformName != "" {
		t.Errorf("known platform %+v", p)
	}
	if _, ok := m.s.puppetFromEvent("a.example", m.sc, &PuppetWire{BridgeID: "0", PuppetID: id.Format(6104)}); ok {
		t.Error("a zero bridge id was taken")
	}
	if messages.PuppetJSON(p)["platform_name"] != "Discord" {
		t.Error("reactor json")
	}
}
