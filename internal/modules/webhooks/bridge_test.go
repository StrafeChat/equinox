package webhooks

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func ptrBool(v bool) *bool { return &v }

func TestCreateBridgePermissions(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	in := CreateBridgeInput{Platform: "discord", Name: "Discord"}
	// A person makes no bot bridge (token bridges come later).
	if _, err := w.svc.CreateBridge(ctx, w.user(owner), roomA, in); !errors.Is(err, ErrDriverUnsupported) {
		t.Errorf("person: %v", err)
	}
	// A bot needs Manage Webhooks and Masquerade (D-3).
	w.bsp.setPerm(botUser, 0, view|permissions.PermManageWebhooks)
	var pe *PermissionError
	if _, err := w.svc.CreateBridge(ctx, w.user(botUser), roomA, in); !errors.As(err, &pe) || pe.Permission != "MASQUERADE" {
		t.Errorf("no masquerade: %v", err)
	}
	w.bsp.setPerm(botUser, 0, view|permissions.PermMasquerade)
	if _, err := w.svc.CreateBridge(ctx, w.user(botUser), roomA, in); !errors.As(err, &pe) || pe.Permission != "MANAGE_WEBHOOKS" {
		t.Errorf("no manage webhooks: %v", err)
	}
	// Rooms: text only, never encrypted.
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomE2EE, in); !errors.Is(err, ErrRoomEncrypted) {
		t.Errorf("encrypted: %v", err)
	}
	for _, rid := range []int64{roomVoice, threadA} {
		if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), rid, in); !errors.Is(err, ErrBridgeRoomOnly) {
			t.Errorf("room %d: %v", rid, err)
		}
	}
	// Platform and names.
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "myspace", Name: "x"}); !errors.Is(err, ErrInvalidPlatform) {
		t.Errorf("platform: %v", err)
	}
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "other", Name: "x"}); !errors.Is(err, ErrInvalidPlatform) {
		t.Errorf("other without a name: %v", err)
	}
	var ne *masquerade.NameError
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "discord", Name: "Moderators"}); !errors.As(err, &ne) || ne.Reason != masquerade.ReasonRole {
		t.Errorf("role name: %v", err)
	}
	// Colours need Manage Roles, which the bot lacks.
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "discord", Name: "D", Settings: &SettingsPatch{AllowColour: ptrBool(true)}}); !errors.As(err, &pe) || pe.Permission != "MANAGE_ROLES" {
		t.Errorf("colour: %v", err)
	}

	b := w.bridge(t, nil)
	if b.Type != TypeBridge || b.Driver != DriverBot || b.DriverID() != driverBot || b.State != StateActive || !b.BridgeSettings().ReplyPings {
		t.Fatalf("bridge %+v", b)
	}
	if a := w.spaces.last(); a.action != spaces.AuditBridgeCreate || a.actor != driverBot || a.changes["platform"].New != "discord" {
		t.Errorf("audit %+v", a)
	}
	if len(w.bm.notices) != 1 || w.bm.notices[0].typ != "bridge_created" || w.bm.notices[0].payload["remote_name"] != "Example #general" ||
		w.bm.notices[0].payload["driver_name"] != "Strife" || w.bm.notices[0].payload["actor_id"] != id.Format(driverBot) ||
		w.bm.notices[0].payload["driver_id"] != id.Format(driverBot) || w.bm.notices[0].payload["bridge_name"] == "" || w.bm.notices[0].payload["platform"] != "discord" {
		t.Errorf("notice %+v", w.bm.notices)
	}
	if ev := w.roomEvents(roomA, "BRIDGE_CREATE"); len(ev) != 1 || ev[0].Data["platform"] != "discord" || ev[0].Data["settings"] != nil {
		t.Errorf("room event %+v", ev)
	}
	if ev := w.userEvents(driverBot, "BRIDGE_CREATE"); len(ev) != 1 || ev[0].Data["settings"] == nil {
		t.Errorf("driver event %+v", ev)
	}
	// What everyone sees, what the driver sees.
	summary := w.svc.BridgeSummary(ctx, b)
	if summary["driver_id"] != id.Format(driverBot) || summary["driver_name"] != "Strife" || summary["remote"].(map[string]interface{})["name"] != "Example #general" {
		t.Errorf("summary %v", summary)
	}
	if list, err := w.svc.ListRoomBridges(ctx, w.user(viewer), roomA); err != nil || len(list) != 1 {
		t.Errorf("viewer list: %v %v", list, err)
	}
	if _, err := w.svc.ListRoomBridges(ctx, w.user(stranger), roomA); err == nil {
		t.Error("a stranger listed the room's bridges")
	}
	if _, err := w.svc.GetBridge(ctx, w.user(viewer), b.ID); err == nil {
		t.Error("a viewer read the full bridge")
	}
	if got, err := w.svc.GetBridge(ctx, w.user(manager), b.ID); err != nil || got.ID != b.ID {
		t.Errorf("manager get: %v", err)
	}
	// READY and room objects.
	if got := w.svc.DriverBridges(ctx, driverBot); len(got) != 1 {
		t.Errorf("driver bridges %v", got)
	}
	if got := w.svc.RoomBridges(ctx, fxSpace); len(got[roomA]) != 1 {
		t.Errorf("room bridges %v", got)
	}
}

func TestCreateBridgePrivateRoomAndLimits(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	w.bsp.closed[roomA] = 4
	var pr *PrivateRoomError
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "irc", Name: "IRC"}); !errors.As(err, &pr) || pr.Audience != 4 {
		t.Fatalf("private: %v", err)
	}
	b, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "irc", Name: "IRC", AcknowledgePrivate: true})
	if err != nil || !b.BridgeSettings().PrivateAck {
		t.Fatalf("acknowledged: %v %+v", err, b)
	}
	for i := 0; i < 2; i++ {
		if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "irc", Name: "IRC", AcknowledgePrivate: true}); err != nil {
			t.Fatal(err)
		}
	}
	var bl *BridgeLimitError
	if _, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomA, CreateBridgeInput{Platform: "irc", Name: "IRC", AcknowledgePrivate: true}); !errors.As(err, &bl) || bl.Max != 3 || bl.Scope != "room" {
		t.Errorf("limit: %v", err)
	}
}

func TestSendAsPuppets(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	w.bsp.named[masquerade.Skeleton("Alice")] = viewer

	first := w.send(t, b, "81", "Alice", "1300", "hello")
	if first.Duplicate || first.PuppetID == 0 {
		t.Fatalf("first %+v", first)
	}
	m := first.Message
	if m.SenderID != driverBot || m.WebhookID == nil || *m.WebhookID != b.ID || !m.IsBridgeMessage() {
		t.Fatalf("message %+v", m)
	}
	q := m.Masquerade()
	if q.Name != "Alice" || q.Platform != "discord" || q.WebhookName != "Discord #general" || q.Puppet != id.Format(first.PuppetID) || q.Lookalike == nil || q.Lookalike.ID != id.Format(viewer) {
		t.Errorf("masquerade %+v", q)
	}
	// The same person keeps their puppet; a renamed one keeps it too.
	again := w.send(t, b, "81", "Alice B", "1301", "again")
	if again.PuppetID != first.PuppetID || again.Message.Masquerade().Name != "Alice B" || again.Message.Masquerade().Lookalike != nil {
		t.Errorf("again %+v %+v", again, again.Message.Masquerade())
	}
	// A retry of the same external message answers with the message already posted.
	dup := w.send(t, b, "81", "Alice B", "1300", "hello")
	if !dup.Duplicate || dup.Message.ID != m.ID || len(w.bm.sends) != 2 {
		t.Errorf("dup %+v (%d sends)", dup, len(w.bm.sends))
	}
	// Name rules: reserved, staff, length.
	var ne *masquerade.NameError
	for name, reason := range map[string]string{"Strafe": masquerade.ReasonReserved, "Sam": masquerade.ReasonStaff, "ThisNameIsWayTooLongForAPuppetToHave": masquerade.ReasonLength} {
		_, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "99", Name: name}, ExternalMessageID: "n-" + name, Content: "x"})
		if !errors.As(err, &ne) || ne.Reason != reason {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Ids are required and bounded.
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81", Name: "A"}, Content: "x"}); !errors.Is(err, ErrInvalidExternalID) {
		t.Errorf("no external message id: %v", err)
	}
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "has space", Name: "A"}, ExternalMessageID: "x", Content: "x"}); !errors.Is(err, ErrInvalidExternalUser) {
		t.Errorf("bad external user id: %v", err)
	}
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81"}, ExternalMessageID: "p", Part: 10, Content: "x"}); !errors.Is(err, ErrInvalidPart) {
		t.Errorf("part: %v", err)
	}
	// Only the driving bot drives.
	if _, err := w.svc.Send(ctx, w.user(otherDriver), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81"}, ExternalMessageID: "o", Content: "x"}); !errors.Is(err, ErrNotDriver) {
		t.Errorf("another bot: %v", err)
	}
	// Colour only when the bridge allows it.
	colour := 0xFF0000
	res, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81", Colour: &colour}, ExternalMessageID: "c1", Content: "x"})
	if err != nil || res.Message.Masquerade().Colour != nil {
		t.Errorf("colour without allow_colour: %v %+v", err, res)
	}
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{Settings: &SettingsPatch{AllowColour: ptrBool(true)}}); err == nil {
		t.Error("colours enabled without Manage Roles")
	}
	if _, err := w.svc.PatchBridge(ctx, w.user(roleManager), b.ID, PatchBridgeInput{Settings: &SettingsPatch{AllowColour: ptrBool(true)}}); err != nil {
		t.Fatal(err)
	}
	res, err = w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81", Colour: &colour}, ExternalMessageID: "c2", Content: "x"})
	if err != nil || res.Message.Masquerade().Colour == nil || *res.Message.Masquerade().Colour != colour {
		t.Errorf("colour: %v %+v", err, res)
	}
	// Avatars: https, or a file of this request.
	bad := "http://insecure.test/a.png"
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81", AvatarURL: &bad}, ExternalMessageID: "a1", Content: "x"}); !errors.Is(err, ErrInvalidAvatar) {
		t.Errorf("http avatar: %v", err)
	}
	// Puppets are written with the idle TTL.
	if len(w.store.ttls) == 0 {
		t.Error("no TTL recorded")
	}
}

func TestPuppetRules(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	send := func(in BridgeSendInput) error {
		if in.ExternalUser.ID == "" {
			in.ExternalUser = ExternalUser{ID: "81", Name: "Alice"}
		}
		if in.ExternalMessageID == "" {
			in.ExternalMessageID = id.Format(id.Next())
		}
		_, err := w.svc.Send(ctx, w.user(driverBot), b.ID, in)
		return err
	}
	// A member with no role is what a puppet may be.
	w.bsp.everyone[roomA] = permissions.PermViewRoom
	if err := send(BridgeSendInput{Content: "x"}); !errors.Is(err, ErrPuppetCannotSend) {
		t.Errorf("no send: %v", err)
	}
	w.bsp.everyone[roomA] = permissions.PermViewRoom | permissions.PermSendMessages
	var pe *PermissionError
	if err := send(BridgeSendInput{Embeds: []messages.Embed{{Title: "t"}}}); !errors.As(err, &pe) || pe.Permission != "EMBED_LINKS" {
		t.Errorf("embeds: %v", err)
	}
	if err := send(BridgeSendInput{Files: []File{{Filename: "a.txt"}}}); !errors.As(err, &pe) || pe.Permission != "ATTACH_FILES" {
		t.Errorf("files: %v", err)
	}
	delete(w.bsp.everyone, roomA)
	// A moderator's block refuses the person, whatever their puppet.
	first, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81", Name: "Alice"}, ExternalMessageID: "m1", Content: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.svc.BlockPuppet(ctx, w.user(viewer), b.ID, first.PuppetID, ""); err == nil {
		t.Error("a viewer blocked someone")
	}
	if err := w.svc.BlockPuppet(ctx, w.user(modMessages), b.ID, first.PuppetID, "spam"); err != nil {
		t.Fatal(err)
	}
	if a := w.spaces.last(); a.action != spaces.AuditBridgePuppetBlock || a.target != id.Format(first.PuppetID) {
		t.Errorf("audit %+v", a)
	}
	if ev := w.userEvents(driverBot, "BRIDGE_PUPPET_BLOCK"); len(ev) != 1 || ev[0].Data["external_user_id"] != "81" {
		t.Errorf("block event %+v", ev)
	}
	if err := send(BridgeSendInput{Content: "x"}); !errors.Is(err, ErrPuppetBlocked) {
		t.Errorf("blocked send: %v", err)
	}
	if _, err := w.svc.Edit(ctx, w.user(driverBot), b.ID, MessageRef{External: "m1"}, BridgeEditInput{Content: ptr("y")}); !errors.Is(err, ErrPuppetBlocked) {
		t.Errorf("blocked edit: %v", err)
	}
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "m1"}, ReactInput{Emoji: "👍", ExternalUserID: "81"}); !errors.Is(err, ErrPuppetBlocked) {
		t.Errorf("blocked reaction: %v", err)
	}
	list, err := w.svc.ListBlocks(ctx, w.user(modMessages), b.ID, 0)
	if err != nil || len(list) != 1 || list[0]["puppet_id"] != id.Format(first.PuppetID) || list[0]["external_user_id"] != nil {
		t.Errorf("blocks %v %v", list, err)
	}
	// Forgetting the puppet keeps the block.
	if err := w.svc.ForgetPuppet(ctx, w.user(driverBot), b.ID, "81"); err != nil {
		t.Fatal(err)
	}
	if err := send(BridgeSendInput{Content: "x"}); !errors.Is(err, ErrPuppetBlocked) {
		t.Errorf("block lost with the puppet: %v", err)
	}
	if err := w.svc.UnblockPuppet(ctx, w.user(modMessages), b.ID, first.PuppetID, ""); err != nil {
		t.Fatal(err)
	}
	if err := send(BridgeSendInput{Content: "x"}); err != nil {
		t.Errorf("after unblock: %v", err)
	}
	if ev := w.userEvents(driverBot, "BRIDGE_PUPPET_UNBLOCK"); len(ev) != 1 {
		t.Errorf("unblock event %+v", ev)
	}
}

func TestDriverLosesAndRegainsPermission(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	w.bsp.setPerm(driverBot, 0, driving&^permissions.PermMasquerade)
	var pe *PermissionError
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "1", Name: "A"}, ExternalMessageID: "x", Content: "x"}); !errors.As(err, &pe) || pe.Permission != "MASQUERADE" {
		t.Fatalf("lost: %v", err)
	}
	got, _ := w.repo.Get(ctx, b.ID)
	if got.State != StatePaused || got.StateReason != ReasonDriverLost {
		t.Fatalf("state %s/%s", got.State, got.StateReason)
	}
	if ev := w.roomEvents(roomA, "BRIDGE_UPDATE"); len(ev) != 1 || ev[0].Data["state_reason"] != ReasonDriverLost {
		t.Errorf("update %+v", ev)
	}
	w.bsp.setPerm(driverBot, 0, driving)
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "1", Name: "A"}, ExternalMessageID: "x", Content: "x"}); err != nil {
		t.Fatalf("regained: %v", err)
	}
	if got, _ := w.repo.Get(ctx, b.ID); got.State != StateActive {
		t.Errorf("not resumed: %s", got.State)
	}
}

func TestPauseResumeAndPrivacy(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	paused := StatePaused
	active := StateActive
	// The driver pauses its own bridge and may lift its own pause.
	if got, err := w.svc.PatchBridge(ctx, w.user(driverBot), b.ID, PatchBridgeInput{State: &paused}); err != nil || got.StateReason != ReasonPausedByDriver {
		t.Fatalf("driver pause: %v %+v", err, got)
	}
	var ie *InactiveError
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "1", Name: "A"}, ExternalMessageID: "x", Content: "x"}); !errors.As(err, &ie) || ie.State != StatePaused {
		t.Errorf("paused send: %v", err)
	}
	if _, err := w.svc.PatchBridge(ctx, w.user(driverBot), b.ID, PatchBridgeInput{State: &active}); err != nil {
		t.Fatalf("driver resume: %v", err)
	}
	// A manager's pause holds; a viewer changes nothing.
	if _, err := w.svc.PatchBridge(ctx, w.user(viewer), b.ID, PatchBridgeInput{State: &paused}); err == nil {
		t.Error("a viewer paused it")
	}
	if got, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{State: &paused, Reason: "noisy"}); err != nil || got.StateReason != ReasonPausedByManager {
		t.Fatalf("manager pause: %v", err)
	}
	// The entry names the bridge even when its name didn't change (the log outlives it).
	if a := w.spaces.last(); a.action != spaces.AuditBridgeUpdate || a.reason != "noisy" || a.changes["name"].New != b.Name {
		t.Errorf("audit %+v", a)
	}
	// The room narrows: a resume needs the audience acknowledged.
	w.bsp.closed[roomA] = 3
	var pr *PrivateRoomError
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{State: &active}); !errors.As(err, &pr) || pr.Audience != 3 {
		t.Errorf("resume without ack: %v", err)
	}
	if got, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{State: &active, AcknowledgePrivate: true}); err != nil || got.State != StateActive || !got.BridgeSettings().PrivateAck {
		t.Errorf("resume with ack: %v %+v", err, got)
	}
	// A room that becomes private pauses a bridge nobody acknowledged it for.
	b2, err := w.svc.CreateBridge(ctx, w.user(driverBot), roomB, CreateBridgeInput{Platform: "matrix", Name: "Matrix"})
	if err != nil {
		t.Fatal(err)
	}
	w.bsp.closed[roomB] = 2
	w.svc.RoomAccessNarrowed(ctx, fxSpace, roomB)
	if got, _ := w.repo.Get(ctx, b2.ID); got.State != StatePaused || got.StateReason != ReasonBecamePrivate {
		t.Errorf("became private: %+v", got)
	}
	w.svc.RoomAccessNarrowed(ctx, fxSpace, roomA)
	if got, _ := w.repo.Get(ctx, b.ID); got.State != StateActive {
		t.Errorf("an acknowledged bridge paused: %+v", got)
	}
	// Settings are the managers'; no room move, ever.
	if _, err := w.svc.PatchBridge(ctx, w.user(stranger), b.ID, PatchBridgeInput{Settings: &SettingsPatch{RelayBots: ptrBool(true)}}); err == nil {
		t.Error("a stranger changed settings")
	}
	if got, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{Settings: &SettingsPatch{RelayBots: ptrBool(true), ReplyPings: ptrBool(false)}}); err != nil || !got.BridgeSettings().RelayBots || got.BridgeSettings().ReplyPings {
		t.Errorf("settings: %v %+v", err, got.BridgeSettings())
	}
}

func TestEncryptionDisablesBridges(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	w.svc.RoomEncryptionChanged(ctx, fxSpace, roomA, true)
	if got, _ := w.repo.Get(ctx, b.ID); got.State != StateDisabled || got.StateReason != ReasonEncrypted {
		t.Fatalf("on: %+v", got)
	}
	w.rooms[roomA].E2EEEnabled = ptr(true)
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "1", Name: "A"}, ExternalMessageID: "x", Content: "x"}); !errors.Is(err, messages.ErrWebhookEncrypted) {
		t.Errorf("send while encrypted: %v", err)
	}
	active := StateActive
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{State: &active}); !errors.Is(err, ErrRoomEncrypted) {
		t.Errorf("resume while encrypted: %v", err)
	}
	w.rooms[roomA].E2EEEnabled = nil
	w.svc.RoomEncryptionChanged(ctx, fxSpace, roomA, false)
	if got, _ := w.repo.Get(ctx, b.ID); got.State != StatePaused {
		t.Fatalf("off: %+v (a person resumes it)", got)
	}
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{State: &active}); err != nil {
		t.Errorf("resume: %v", err)
	}
}

func TestRepliesAndPings(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	parent := w.send(t, b, "81", "Alice", "100", "first")
	person := w.say(viewer, roomA, "a person")

	res, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "82", Name: "Bob"}, ExternalMessageID: "101", Content: "re",
		ReplyTo: &ReplyRef{ExternalMessageID: "100"}})
	if err != nil || res.ReplyDropped || res.Message.ReplyToID == nil || *res.Message.ReplyToID != parent.Message.ID {
		t.Fatalf("reply by external id: %v %+v", err, res)
	}
	res, err = w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "82"}, ExternalMessageID: "102", Content: "re",
		ReplyTo: &ReplyRef{MessageID: id.Format(person.ID)}})
	if err != nil || res.Message.ReplyToID == nil || *res.Message.ReplyToID != person.ID {
		t.Fatalf("reply by message id: %v", err)
	}
	last := w.bm.sends[len(w.bm.sends)-1]
	if !last.ReplyPing {
		t.Error("reply pings are on by default")
	}
	res, err = w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "82"}, ExternalMessageID: "103", Content: "re",
		ReplyTo: &ReplyRef{ExternalMessageID: "nope"}})
	if err != nil || !res.ReplyDropped || res.Message.ReplyToID != nil {
		t.Errorf("unknown reply: %v %+v", err, res)
	}
	_, _ = w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "82"}, ExternalMessageID: "104", Content: "re",
		ReplyTo: &ReplyRef{MessageID: id.Format(person.ID)}, RepliedUser: ptrBool(false)})
	if w.bm.sends[len(w.bm.sends)-1].ReplyPing {
		t.Error("replied_user false still pinged")
	}
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{Settings: &SettingsPatch{ReplyPings: ptrBool(false)}}); err != nil {
		t.Fatal(err)
	}
	_, _ = w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "82"}, ExternalMessageID: "105", Content: "re",
		ReplyTo: &ReplyRef{MessageID: id.Format(person.ID)}})
	if w.bm.sends[len(w.bm.sends)-1].ReplyPing {
		t.Error("reply_pings off still pinged")
	}
}

func TestEditDeleteReactByExternalID(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	other, err := w.svc.CreateBridge(ctx, w.user(otherDriver), roomA, CreateBridgeInput{Platform: "matrix", Name: "Matrix"})
	if err != nil {
		t.Fatal(err)
	}
	p0 := w.send(t, b, "81", "Alice", "200", "part zero")
	p1, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81"}, ExternalMessageID: "200", Part: 1, Content: "part one"})
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := w.svc.Send(ctx, w.user(otherDriver), other.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "@x:m.org", Name: "X"}, ExternalMessageID: "$e", Content: "matrix"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.svc.Edit(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}, BridgeEditInput{Content: ptr("edited")})
	if err != nil || got.ID != p0.Message.ID || got.Plaintext != "edited" {
		t.Fatalf("edit part 0: %v %+v", err, got)
	}
	one := 1
	if got, err := w.svc.Edit(ctx, w.user(driverBot), b.ID, MessageRef{External: "200", Part: &one}, BridgeEditInput{Content: ptr("e1")}); err != nil || got.ID != p1.Message.ID {
		t.Errorf("edit part 1: %v", err)
	}
	if _, err := w.svc.Edit(ctx, w.user(driverBot), b.ID, MessageRef{MessageID: theirs.Message.ID}, BridgeEditInput{Content: ptr("x")}); !errors.Is(err, messages.ErrNotBridgeMessage) {
		t.Errorf("edited another bridge's: %v", err)
	}
	if _, err := w.svc.Edit(ctx, w.user(driverBot), b.ID, MessageRef{External: "$e"}, BridgeEditInput{Content: ptr("x")}); !errors.Is(err, ErrUnknownExternal) {
		t.Errorf("another bridge's external id: %v", err)
	}
	// Reactions: by an existing puppet, by a new one introduced in the body, refused for an
	// unknown one, for another space's emoji, and without @everyone's Add Reactions.
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "$e"}, ReactInput{Emoji: "👍", ExternalUserID: "81"}); !errors.Is(err, ErrUnknownExternal) {
		t.Errorf("react to another bridge's external id: %v", err)
	}
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{MessageID: theirs.Message.ID}, ReactInput{Emoji: "👍", ExternalUserID: "81"}); err != nil {
		t.Fatalf("react by message id: %v", err)
	}
	if r := w.bm.reacts[len(w.bm.reacts)-1]; r.puppet.PuppetID != p0.PuppetID || r.puppet.BridgeID != b.ID || r.puppet.Name != "Alice" || r.msg != theirs.Message.ID {
		t.Errorf("reaction %+v", r)
	}
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}, ReactInput{Emoji: "👍", ExternalUserID: "777"}); !errors.Is(err, ErrUnknownPuppet) {
		t.Errorf("unknown puppet: %v", err)
	}
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}, ReactInput{Emoji: "👍", ExternalUserID: "777", ExternalUser: &ExternalUser{Name: "Newbie"}}); err != nil {
		t.Errorf("new puppet reacting: %v", err)
	}
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}, ReactInput{Emoji: "custom:901", ExternalUserID: "81"}); !errors.Is(err, ErrExternalEmoji) {
		t.Errorf("external emoji: %v", err)
	}
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}, ReactInput{Emoji: "custom:900", ExternalUserID: "81"}); err != nil {
		t.Errorf("own emoji: %v", err)
	}
	w.bsp.everyone[roomA] = permissions.PermViewRoom | permissions.PermSendMessages
	var pe *PermissionError
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}, ReactInput{Emoji: "🎉", ExternalUserID: "81"}); !errors.As(err, &pe) || pe.Permission != "ADD_REACTIONS" {
		t.Errorf("no add reactions: %v", err)
	}
	if _, err := w.svc.React(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}, ReactInput{Emoji: "👍", ExternalUserID: "81", Remove: true}); err != nil {
		t.Errorf("withdrawing needs no Add Reactions: %v", err)
	}
	delete(w.bsp.everyone, roomA)
	// Deleting by external id takes every part.
	if err := w.svc.DeleteBridged(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}); err != nil {
		t.Fatal(err)
	}
	if len(w.bm.deleted) != 2 {
		t.Errorf("deleted %v", w.bm.deleted)
	}
	if err := w.svc.DeleteBridged(ctx, w.user(driverBot), b.ID, MessageRef{External: "200"}); !errors.Is(err, messages.ErrMessageNotFound) {
		t.Errorf("second delete: %v", err)
	}
	// A retry of a deleted message is a duplicate, not a repost.
	res, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "81"}, ExternalMessageID: "200", Content: "again"})
	if err != nil || !res.Duplicate || !res.Deleted {
		t.Errorf("resend of a deleted message: %v %+v", err, res)
	}
}

func TestLinkCopyAndLookups(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	m := w.say(viewer, roomA, "copied out")
	if err := w.svc.LinkCopy(ctx, w.user(driverBot), b.ID, m.ID, "d-1", 0); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.LinkCopy(ctx, w.user(driverBot), b.ID, m.ID, "d-1", 0); err != nil {
		t.Errorf("said twice: %v", err)
	}
	m2 := w.say(viewer, roomA, "another")
	if err := w.svc.LinkCopy(ctx, w.user(driverBot), b.ID, m2.ID, "d-1", 0); !errors.Is(err, ErrExternalConflict) {
		t.Errorf("conflict: %v", err)
	}
	// A send can't take an id a copy holds.
	if _, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "1", Name: "A"}, ExternalMessageID: "d-1", Content: "x"}); !errors.Is(err, ErrExternalConflict) {
		t.Errorf("send over a copy: %v", err)
	}
	entries, err := w.svc.ExternalLookup(ctx, w.user(driverBot), b.ID, "d-1")
	if err != nil || len(entries) != 1 || entries[0].MessageID != m.ID || entries[0].Direction != DirectionOutbound {
		t.Errorf("lookup %v %+v", err, entries)
	}
	back, err := w.svc.MessageLookup(ctx, w.user(driverBot), b.ID, m.ID)
	if err != nil || len(back) != 1 || back[0].ExternalMessageID != "d-1" || back[0].Direction != DirectionOutbound {
		t.Errorf("reverse %v %+v", err, back)
	}
	if _, err := w.svc.ExternalLookup(ctx, w.user(driverBot), b.ID, "never"); !errors.Is(err, ErrUnknownExternal) {
		t.Errorf("unknown: %v", err)
	}
	// A reply on the platform to the copy resolves to the original.
	res, err := w.svc.Send(ctx, w.user(driverBot), b.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "1", Name: "A"}, ExternalMessageID: "d-2", Content: "re", ReplyTo: &ReplyRef{ExternalMessageID: "d-1"}})
	if err != nil || res.Message.ReplyToID == nil || *res.Message.ReplyToID != m.ID {
		t.Errorf("reply to a copy: %v", err)
	}
}

func TestFeedFilters(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	other, err := w.svc.CreateBridge(ctx, w.user(otherDriver), roomA, CreateBridgeInput{Platform: "matrix", Name: "Matrix"})
	if err != nil {
		t.Fatal(err)
	}
	count := func() int { return len(w.userEvents(driverBot, "BRIDGE_MESSAGE_CREATE")) }
	base := count()
	w.say(viewer, roomA, "a person")
	if count() != base+1 {
		t.Fatalf("a person's message missing (%d)", count()-base)
	}
	ev := w.userEvents(driverBot, "BRIDGE_MESSAGE_CREATE")
	if last := ev[len(ev)-1]; last.Data["bridge_id"] != id.Format(b.ID) || last.Data["message"].(map[string]any)["plaintext"] != "a person" {
		t.Errorf("payload %v", last.Data)
	}
	// Excluded: the driver itself, other bots (relay_bots off), remote members, system
	// messages, threads, the bridge's own messages, other bridges' (relay_other_bridges off).
	w.say(driverBot, roomA, "the driver")
	w.say(botUser, roomA, "a bot")
	w.say(remoteUser, roomA, "far away")
	w.bm.put(&messages.Message{ID: id.Next(), RoomID: roomA, SystemType: "member_join"})
	w.svc.MessageCreated(ctx, w.rooms[roomA], &messages.Message{ID: id.Next(), RoomID: roomA, SystemType: "member_join"})
	w.say(viewer, threadA, "in a thread")
	w.send(t, b, "81", "Alice", "1", "own puppet")
	if _, err := w.svc.Send(ctx, w.user(otherDriver), other.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "@a:m", Name: "M"}, ExternalMessageID: "$1", Content: "matrix"}); err != nil {
		t.Fatal(err)
	}
	if got := count() - base - 1; got != 0 {
		t.Errorf("%d excluded messages reached the feed", got)
	}
	// The other bridge got the first bridge's puppet message? No: relay_other_bridges is off.
	if got := len(w.userEvents(otherDriver, "BRIDGE_MESSAGE_CREATE")); got != 1 {
		t.Errorf("other bridge got %d (want only the person's)", got)
	}
	// With relay_bots and relay_other_bridges.
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{Settings: &SettingsPatch{RelayBots: ptrBool(true), RelayOtherBridges: ptrBool(true)}}); err != nil {
		t.Fatal(err)
	}
	before := count()
	w.say(botUser, roomA, "a bot")
	if _, err := w.svc.Send(ctx, w.user(otherDriver), other.ID, BridgeSendInput{ExternalUser: ExternalUser{ID: "@a:m"}, ExternalMessageID: "$2", Content: "matrix"}); err != nil {
		t.Fatal(err)
	}
	w.say(driverBot, roomA, "the driver, still")
	if got := count() - before; got != 2 {
		t.Errorf("relay settings: %d, want 2", got)
	}
	// Messages from before the bridge never reach it.
	old := &messages.Message{ID: b.ID - 1, RoomID: roomA, SenderID: viewer, Plaintext: "old"}
	before = count()
	w.svc.MessageCreated(ctx, w.rooms[roomA], old)
	if count() != before {
		t.Error("a message older than the bridge reached it")
	}
	// A paused bridge hears nothing.
	paused := StatePaused
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{State: &paused}); err != nil {
		t.Fatal(err)
	}
	before = count()
	w.say(viewer, roomA, "while paused")
	if count() != before {
		t.Error("a paused bridge got a message")
	}
}

func TestFeedConsent(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	count := func() int { return len(w.userEvents(driverBot, "BRIDGE_MESSAGE_CREATE")) }

	// Opt-out mode: in until they say no, for the space or for their account.
	m := w.say(viewer, roomA, "before")
	if err := w.svc.LinkCopy(ctx, w.user(driverBot), b.ID, m.ID, "copy-1", 0); err != nil {
		t.Fatal(err)
	}
	view, err := w.svc.SetMySpaceConsent(ctx, w.user(viewer), fxSpace, ConsentDeny)
	if err != nil || view.State != ConsentDeny || view.Effective != ConsentDeny || view.Mode != ModeOptOut {
		t.Fatalf("deny: %v %+v", err, view)
	}
	// The bridge learns which copies to delete, and nothing else about who opted out.
	opt := w.userEvents(driverBot, "BRIDGE_OPTOUT")
	if len(opt) != 1 || opt[0].Data["user_id"] != id.Format(viewer) {
		t.Fatalf("optout %+v", opt)
	}
	if ext := opt[0].Data["external"].([]any); len(ext) != 1 || ext[0].(map[string]any)["external_message_id"] != "copy-1" {
		t.Errorf("optout copies %v", ext)
	}
	before := count()
	w.say(viewer, roomA, "after")
	if count() != before {
		t.Error("an opted-out person's message reached the feed")
	}
	// Their message's deletion still goes out, so the copy can be removed.
	w.svc.MessageDeleted(ctx, w.rooms[roomA], m, viewer)
	if del := w.userEvents(driverBot, "BRIDGE_MESSAGE_DELETE"); len(del) != 1 || del[0].Data["by_moderator"] != false {
		t.Errorf("delete %+v", del)
	}
	// Back to inherit; then the account default says no.
	if _, err := w.svc.SetMySpaceConsent(ctx, w.user(viewer), fxSpace, ConsentInherit); err != nil {
		t.Fatal(err)
	}
	before = count()
	w.say(viewer, roomA, "inherit")
	if count() != before+1 {
		t.Error("inherit in an opt-out space is copied")
	}
	if err := w.svc.SetAccountConsent(ctx, w.user(viewer), ConsentDeny); err != nil {
		t.Fatal(err)
	}
	if v, _ := w.svc.AccountConsent(ctx, w.user(viewer)); v == nil || *v != ConsentDeny {
		t.Errorf("account default %v", v)
	}
	before = count()
	w.say(viewer, roomA, "account deny")
	if count() != before {
		t.Error("account deny ignored")
	}
	// A space allow beats the account default.
	if _, err := w.svc.SetMySpaceConsent(ctx, w.user(viewer), fxSpace, ConsentAllow); err != nil {
		t.Fatal(err)
	}
	before = count()
	w.say(viewer, roomA, "space allow")
	if count() != before+1 {
		t.Error("space allow ignored")
	}
	// Opt-in mode: only those who said yes. Manage Space switches it.
	if _, err := w.svc.SetSpaceMode(ctx, w.user(manager), fxSpace, ModeOptIn, ""); err == nil {
		t.Error("switched without Manage Space")
	}
	if mode, err := w.svc.SetSpaceMode(ctx, w.user(owner), fxSpace, ModeOptIn, "privacy"); err != nil || mode != ModeOptIn {
		t.Fatalf("mode: %v %v", mode, err)
	}
	if a := w.spaces.last(); a.action != spaces.AuditBridgeConsentUpdate || a.changes["mode"].New != ModeOptIn {
		t.Errorf("audit %+v", a)
	}
	before = count()
	w.say(viewer, roomA, "allowed in opt-in")
	w.say(owner, roomA, "never asked")
	if count() != before+1 {
		t.Errorf("opt-in: %d", count()-before)
	}
	if got, err := w.svc.MySpaceConsent(ctx, w.user(owner), fxSpace); err != nil || got.Effective != ConsentDeny || got.Mode != ModeOptIn || got.State != ConsentInherit {
		t.Errorf("owner view %+v %v", got, err)
	}
	if _, err := w.svc.MySpaceConsent(ctx, w.user(stranger), fxSpace); err == nil {
		t.Error("a stranger read a space's consent")
	}
	if _, err := w.svc.SetMySpaceConsent(ctx, w.user(viewer), fxSpace, "maybe"); !errors.Is(err, ErrInvalidConsent) {
		t.Errorf("bad state: %v", err)
	}
	// Leaving the space forgets the choice.
	w.svc.MemberRemoved(ctx, fxSpace, viewer)
	if _, ok := w.store.consent[fxSpace][viewer]; ok {
		t.Error("consent kept after leaving")
	}
}

func TestSwitchToOptInSendsOptOuts(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	a := w.say(viewer, roomA, "copied")
	c := w.say(owner, roomA, "copied too")
	if err := w.svc.LinkCopy(ctx, w.user(driverBot), b.ID, a.ID, "x-a", 0); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.LinkCopy(ctx, w.user(driverBot), b.ID, c.ID, "x-c", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.SetMySpaceConsent(ctx, w.user(owner), fxSpace, ConsentAllow); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.SetSpaceMode(ctx, w.user(owner), fxSpace, ModeOptIn, ""); err != nil {
		t.Fatal(err)
	}
	opt := w.userEvents(driverBot, "BRIDGE_OPTOUT")
	if len(opt) != 1 || opt[0].Data["user_id"] != id.Format(viewer) {
		t.Errorf("optouts %+v (only the one who never opted in)", opt)
	}
}

func TestFeedEditsDeletesReactions(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	m := w.say(viewer, roomA, "hello")
	if err := w.svc.LinkCopy(ctx, w.user(driverBot), b.ID, m.ID, "c-1", 0); err != nil {
		t.Fatal(err)
	}
	m.Plaintext = "hello!"
	w.svc.MessageUpdated(ctx, w.rooms[roomA], m)
	up := w.userEvents(driverBot, "BRIDGE_MESSAGE_UPDATE")
	if len(up) != 1 || up[0].Data["external"].([]any)[0].(map[string]any)["external_message_id"] != "c-1" {
		t.Fatalf("update %+v", up)
	}
	// A reply to the copied message names the copy.
	reply := w.bm.put(&messages.Message{ID: id.Next(), RoomID: roomA, SenderID: owner, Plaintext: "re", ReplyToID: &m.ID})
	w.svc.MessageCreated(ctx, w.rooms[roomA], reply)
	created := w.userEvents(driverBot, "BRIDGE_MESSAGE_CREATE")
	last := created[len(created)-1].Data
	if re, _ := last["reply_external"].(map[string]any); re == nil || re["external_message_id"] != "c-1" {
		t.Errorf("reply_external %v", last)
	}
	if last["message"].(map[string]any)["referenced_message"] == nil {
		t.Error("referenced message dropped for a copied author")
	}
	// The parent's author opted out: the reply goes without it.
	if _, err := w.svc.SetMySpaceConsent(ctx, w.user(viewer), fxSpace, ConsentDeny); err != nil {
		t.Fatal(err)
	}
	reply2 := w.bm.put(&messages.Message{ID: id.Next(), RoomID: roomA, SenderID: owner, Plaintext: "re2", ReplyToID: &m.ID})
	w.svc.MessageCreated(ctx, w.rooms[roomA], reply2)
	created = w.userEvents(driverBot, "BRIDGE_MESSAGE_CREATE")
	if created[len(created)-1].Data["message"].(map[string]any)["referenced_message"] != nil {
		t.Error("an opted-out author's message rode along as referenced_message")
	}
	// Reactions: a person's reach the feed, the bridge's own puppets' never do.
	w.svc.ReactionChanged(ctx, w.rooms[roomA], reply.ID, owner, "👍", nil, true)
	w.svc.ReactionChanged(ctx, w.rooms[roomA], reply.ID, 4242, "👍", &messages.PuppetRef{BridgeID: b.ID, PuppetID: 4242}, true)
	w.svc.ReactionChanged(ctx, w.rooms[roomA], reply.ID, viewer, "👍", nil, false)
	adds := w.userEvents(driverBot, "BRIDGE_REACTION_ADD")
	if len(adds) != 1 || adds[0].Data["user"].(map[string]any)["id"] != id.Format(owner) {
		t.Errorf("reaction adds %+v", adds)
	}
	if rm := w.userEvents(driverBot, "BRIDGE_REACTION_REMOVE"); len(rm) != 0 {
		t.Errorf("an opted-out person's reaction went out: %+v", rm)
	}
	// A moderator deleting the bridge's own message: the driver hears, by_moderator.
	own := w.send(t, b, "81", "Alice", "p-1", "posted")
	w.svc.MessageDeleted(ctx, w.rooms[roomA], own.Message, modMessages)
	del := w.userEvents(driverBot, "BRIDGE_MESSAGE_DELETE")
	if len(del) != 1 || del[0].Data["by_moderator"] != true || del[0].Data["external"].([]any)[0].(map[string]any)["external_message_id"] != "p-1" {
		t.Errorf("moderator delete %+v", del)
	}
	// The driver deleting its own: nothing.
	w.svc.MessageDeleted(ctx, w.rooms[roomA], own.Message, driverBot)
	if got := len(w.userEvents(driverBot, "BRIDGE_MESSAGE_DELETE")); got != 1 {
		t.Errorf("the driver was told of its own delete (%d)", got)
	}
}

func TestBacklog(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	w.bm.put(&messages.Message{ID: id.Next(), RoomID: roomA, SenderID: viewer, Plaintext: "before the bridge"})
	b := w.bridge(t, nil)
	first := w.say(viewer, roomA, "one")
	w.say(botUser, roomA, "a bot")
	w.say(viewer, roomA, "two")
	list, _, err := w.svc.Backlog(ctx, w.user(driverBot), b.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0]["message"].(map[string]interface{})["plaintext"] != "one" || list[1]["message"].(map[string]interface{})["plaintext"] != "two" {
		t.Fatalf("backlog %v", list)
	}
	list, _, _ = w.svc.Backlog(ctx, w.user(driverBot), b.ID, first.ID, 100)
	if len(list) != 1 {
		t.Errorf("after: %v", list)
	}
	if _, _, err := w.svc.Backlog(ctx, w.user(viewer), b.ID, 0, 10); !errors.Is(err, ErrNotDriver) {
		t.Errorf("a viewer read the backlog: %v", err)
	}
}

func TestDeleteBridgeAndDriverLeaving(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	res := w.send(t, b, "81", "Alice", "1", "x")
	if err := w.svc.DeleteBridge(ctx, w.user(viewer), b.ID, ""); err == nil {
		t.Error("a viewer deleted it")
	}
	if err := w.svc.DeleteBridge(ctx, w.user(manager), b.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if got, _ := w.repo.Get(ctx, b.ID); got != nil {
		t.Error("row kept")
	}
	if p, _ := w.store.GetPuppetByID(ctx, res.PuppetID); p != nil {
		t.Error("puppet kept")
	}
	if e, _ := w.store.LookupExternal(ctx, b.ID, "1"); len(e) != 0 {
		t.Error("map kept")
	}
	if n := w.bm.notices[len(w.bm.notices)-1]; n.typ != "bridge_deleted" || n.payload["actor_id"] != id.Format(manager) {
		t.Errorf("notice %+v", n)
	}
	if len(w.roomEvents(roomA, "BRIDGE_DELETE")) != 1 || len(w.userEvents(driverBot, "BRIDGE_DELETE")) != 1 {
		t.Error("delete events")
	}
	if a := w.spaces.last(); a.action != spaces.AuditBridgeDelete || a.actor != manager {
		t.Errorf("audit %+v", a)
	}
	// The driving bot leaving the space takes its bridges with it.
	b2 := w.bridge(t, nil)
	w.svc.MemberRemoved(ctx, fxSpace, driverBot)
	if got, _ := w.repo.Get(ctx, b2.ID); got != nil {
		t.Error("bridge kept after its bot left")
	}
	if a := w.spaces.last(); a.action != spaces.AuditBridgeDelete || a.changes["via"].New != "driver_left" {
		t.Errorf("audit %+v", a)
	}
	// A room going takes its bridges.
	b3, err := w.svc.CreateBridge(ctx, w.user(otherDriver), roomB, CreateBridgeInput{Platform: "slack", Name: "Slack"})
	if err != nil {
		t.Fatal(err)
	}
	w.svc.RoomRemoved(ctx, fxSpace, roomB)
	if got, _ := w.repo.Get(ctx, b3.ID); got != nil {
		t.Error("bridge kept after its room went")
	}
}

func TestBridgesStayOutOfWebhookLists(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	w.bridge(t, nil)
	w.create(t, owner, roomA, "CI")
	list, err := w.svc.ListRoom(ctx, w.user(owner), roomA)
	if err != nil || len(list) != 1 || list[0].Type != TypeIncoming {
		t.Errorf("webhook list %+v %v", list, err)
	}
	// The puppet directory names bridged reactors.
	b := w.bridge(t, nil)
	res := w.send(t, b, "81", "Alice", "x1", "x")
	got := w.svc.Puppets(ctx, []int64{res.PuppetID, 12345})
	if p, ok := got[res.PuppetID]; !ok || p.Name != "Alice" || p.Platform != "discord" || len(got) != 1 {
		t.Errorf("puppets %+v", got)
	}
}

func TestSendRefusedInRoomsThatChanged(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	// A message in a thread is never a bridge's (bridges post in their room only).
	if w.rooms[threadA].Type != rooms.TypeThread {
		t.Fatal("fixture")
	}
	w.svc.MessageCreated(ctx, w.rooms[threadA], &messages.Message{ID: id.Next(), RoomID: threadA, SenderID: viewer})
	if len(w.userEvents(driverBot, "BRIDGE_MESSAGE_CREATE")) != 0 {
		t.Error("a thread message reached the feed")
	}
	_ = b
}

// A driver's rename that loaded the bridge before a manager paused it writes the name only:
// the manager's pause holds.
func TestADriverRenameRacingAManagersPauseKeepsThePause(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	paused := StatePaused
	w.repo.beforeUpdate = func() {
		if _, err := w.svc.PatchBridge(ctx, w.user(owner), b.ID, PatchBridgeInput{State: &paused}); err != nil {
			t.Error(err)
		}
	}
	name := "Discord #lobby"
	if _, err := w.svc.PatchBridge(ctx, w.user(driverBot), b.ID, PatchBridgeInput{Name: &name}); err != nil {
		t.Fatal(err)
	}
	row, _ := w.repo.Get(ctx, b.ID)
	if row.State != StatePaused || row.StateReason != ReasonPausedByManager || row.Name != name {
		t.Errorf("after the race: state=%s reason=%s name=%q", row.State, row.StateReason, row.Name)
	}
}

// Manage Roles is a space permission: a room's effective permissions resolve the owner and
// Administrators to every ROOM bit (AllRoom), which does not include it. Turning name colours
// on is checked against the space, so the owner (or an Administrator) may do it.
func TestOwnerMayAllowColours(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	got, err := w.svc.PatchBridge(ctx, w.user(owner), b.ID, PatchBridgeInput{Settings: &SettingsPatch{AllowColour: ptrBool(true)}})
	if err != nil || !got.BridgeSettings().AllowColour {
		t.Fatalf("owner allow_colour: %v", err)
	}
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{Settings: &SettingsPatch{AllowColour: ptrBool(false)}}); err != nil {
		t.Errorf("turning colours off needs only Manage Webhooks: %v", err)
	}
	if _, err := w.svc.PatchBridge(ctx, w.user(manager), b.ID, PatchBridgeInput{Settings: &SettingsPatch{AllowColour: ptrBool(true)}}); err == nil {
		t.Error("a manager without Manage Roles turned colours on")
	}
}

// The consent caches are rebuilt from the tables on a miss. A choice written while another
// request is rebuilding (it read the tables before the write, and writes the cache after the
// write dropped it) must not be hidden behind that stale copy: someone who just opted out
// must not go on being copied for the cache's hour.
func TestAnOptOutDuringACacheRebuildHolds(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	w.bridge(t, nil)
	// Space choice: viewer says no while the space's cache is being rebuilt.
	w.store.afterConsentRead = func() {
		// What SetMySpaceConsent writes: the table, then the cache dropped.
		_ = w.store.SetSpaceConsent(ctx, fxSpace, viewer, ConsentDeny)
		w.svc.forgetSpaceConsent(ctx, fxSpace)
	}
	if !w.svc.copied(ctx, fxSpace, viewer) {
		t.Fatal("the rebuild that raced the write saw the write already")
	}
	if w.svc.copied(ctx, fxSpace, viewer) {
		t.Error("an opted-out member is still copied: the stale rebuild won")
	}
	// Account default: the same, for the per-user cache.
	w.svc.forgetSpaceConsent(ctx, fxSpace)
	w.store.afterConsentRead = nil
	if !w.svc.copied(ctx, fxSpace, mod) {
		t.Fatal("mod should start copied")
	}
	w.svc.forgetUserConsent(ctx, mod)
	w.svc.forgetSpaceConsent(ctx, fxSpace)
	_, _ = w.svc.spaceChoice(ctx, fxSpace, mod) // space cache warm, so the next read is the account default's
	w.store.afterConsentRead = func() {
		_ = w.store.SetUserDefault(ctx, mod, ConsentDeny)
		w.svc.forgetUserConsent(ctx, mod)
	}
	_ = w.svc.copied(ctx, fxSpace, mod)
	if w.svc.copied(ctx, fxSpace, mod) {
		t.Error("an account-wide opt-out is hidden behind a stale cached default")
	}
}

// The room's bridge list is cached for the feed. A pause written while another request is
// rebuilding that cache from the table must not be hidden by the rebuild: a paused bridge's
// feed stops at once, not when the stale copy expires.
func TestAPauseDuringABridgeCacheRebuildHolds(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	w.svc.forgetBridgeCaches(ctx, fxSpace, roomA)
	paused := StatePaused
	w.repo.afterList = func() {
		if _, err := w.svc.PatchBridge(ctx, w.user(owner), b.ID, PatchBridgeInput{State: &paused}); err != nil {
			t.Error(err)
		}
	}
	if list := w.svc.feedRoom(ctx, w.rooms[roomA], false); len(list) != 1 {
		t.Fatalf("the rebuild that raced the pause: %d bridges", len(list))
	}
	if list := w.svc.feedRoom(ctx, w.rooms[roomA], false); len(list) != 0 {
		t.Errorf("a paused bridge is still fed: the stale rebuild won (%d)", len(list))
	}
}

// A driving bot removed from the space takes its bridges and its webhooks there with it, each
// logged and announced; until then (or if that failed) it manages its bridge only while it is
// still a member who can view the room.
func TestDriverRemovalTakesBridgesAndWebhooks(t *testing.T) {
	ctx := context.Background()
	w := newBridgeWorld(t)
	b := w.bridge(t, nil)
	hook, err := w.svc.Create(ctx, w.user(driverBot), roomA, CreateInput{Name: "Strife hook"})
	if err != nil {
		t.Fatal(err)
	}
	people := w.create(t, owner, roomA, "CI")
	driver := w.user(driverBot)

	// Still a member without Manage Webhooks: the driver keeps what the spec gives it.
	w.bsp.setPerm(driverBot, 0, permissions.PermViewRoom|permissions.PermSendMessages|permissions.PermMasquerade)
	if _, err := w.svc.GetBridge(ctx, driver, b.ID); err != nil {
		t.Errorf("a driver in the space cannot read its bridge: %v", err)
	}
	// Not a member: nothing, as for any stranger.
	w.bsp.mu.Lock()
	delete(w.bsp.perms, driverBot)
	w.bsp.mu.Unlock()
	name := "Renamed"
	if _, err := w.svc.GetBridge(ctx, driver, b.ID); !errors.Is(err, ErrUnknownBridge) {
		t.Errorf("get: %v", err)
	}
	if _, err := w.svc.PatchBridge(ctx, driver, b.ID, PatchBridgeInput{Name: &name}); !errors.Is(err, ErrUnknownBridge) {
		t.Errorf("patch: %v", err)
	}
	if err := w.svc.DeleteBridge(ctx, driver, b.ID, ""); !errors.Is(err, ErrUnknownBridge) {
		t.Errorf("delete: %v", err)
	}
	if got, _ := w.repo.Get(ctx, b.ID); got == nil || got.Name != b.Name {
		t.Fatalf("bridge changed: %+v", got)
	}

	audits := len(w.spaces.audits)
	w.updates = nil
	w.svc.MemberRemoved(ctx, fxSpace, driverBot)
	if got, _ := w.repo.Get(ctx, b.ID); got != nil {
		t.Error("bridge kept")
	}
	if got, _ := w.repo.Get(ctx, hook.Webhook.ID); got != nil {
		t.Error("the bot's webhook kept")
	}
	if got, _ := w.repo.Get(ctx, people.Webhook.ID); got == nil {
		t.Error("a person's webhook went with the bot")
	}
	actions := map[string]string{}
	for _, e := range w.spaces.audits[audits:] {
		if e.actor != 0 {
			t.Errorf("audit actor %d", e.actor)
		}
		via, _ := e.changes["via"].New.(string)
		actions[e.action] = via
	}
	if actions[spaces.AuditWebhookDelete] != "creator_left" || actions[spaces.AuditBridgeDelete] != "driver_left" || len(actions) != 2 {
		t.Errorf("audit %v", actions)
	}
	if len(w.updates) != 1 || w.updates[0] != roomA {
		t.Errorf("WEBHOOKS_UPDATE to %v", w.updates)
	}
	if len(w.roomEvents(roomA, "BRIDGE_DELETE")) != 1 || len(w.userEvents(driverBot, "BRIDGE_DELETE")) != 1 {
		t.Error("BRIDGE_DELETE not sent to the room and the driver")
	}
	if n := w.bm.notices[len(w.bm.notices)-1]; n.typ != "bridge_deleted" {
		t.Errorf("notice %+v", n)
	}
}
