package webhooks

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func permission(err error) string {
	var pe *PermissionError
	if errors.As(err, &pe) {
		return pe.Permission
	}
	return ""
}

func TestCreatePermissionMatrix(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		user int64
		room int64
		want string // "" ok, else the missing permission or an error text
	}{
		{"owner", owner, roomA, ""},
		{"manage webhooks by override in this room", manager, roomA, ""},
		{"the same member in another room", manager, roomB, "MANAGE_WEBHOOKS"},
		{"a viewer", viewer, roomA, "MANAGE_WEBHOOKS"},
		{"not a member", stranger, roomA, "VIEW_ROOM"},
		{"a voice room's text", owner, roomVoice, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			c, err := w.svc.Create(ctx, w.user(tc.user), tc.room, CreateInput{Name: "CI"})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if !strings.HasPrefix(c.Token, TokenPrefix) || len(c.Token) < 40 {
					t.Errorf("token %q", c.Token)
				}
				if c.Webhook.TokenHash != HashToken(c.Token) || strings.Contains(c.Webhook.TokenHash, c.Token) {
					t.Error("the stored hash is not the token's")
				}
				if a := w.spaces.last(); a.action != spaces.AuditWebhookCreate || a.actor != tc.user || a.target != id.Format(c.Webhook.ID) {
					t.Errorf("audit %+v", a)
				}
				if len(w.updates) != 1 || w.updates[0] != tc.room {
					t.Errorf("WEBHOOKS_UPDATE to %v", w.updates)
				}
				return
			}
			if permission(err) != tc.want {
				t.Fatalf("err = %v, want missing %s", err, tc.want)
			}
		})
	}
}

func TestCreateRoomRules(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	if _, err := w.svc.Create(ctx, w.user(owner), roomE2EE, CreateInput{Name: "CI"}); !errors.Is(err, ErrRoomEncrypted) {
		t.Errorf("encrypted room: %v", err)
	}
	for _, room := range []int64{roomPM, threadA, 999} {
		if _, err := w.svc.Create(ctx, w.user(owner), room, CreateInput{Name: "CI"}); !errors.Is(err, ErrInvalidRoom) {
			t.Errorf("room %d: %v", room, err)
		}
	}
	// mass_mentions needs Mention Everyone: the manager lacks it, the mod holds it.
	if _, err := w.svc.Create(ctx, w.user(manager), roomA, CreateInput{Name: "CI", MassMentions: true}); permission(err) != "MENTION_EVERYONE" {
		t.Errorf("manager with mass mentions: %v", err)
	}
	c, err := w.svc.Create(ctx, w.user(mod), roomA, CreateInput{Name: "CI", MassMentions: true})
	if err != nil || !c.Webhook.MassMentions {
		t.Errorf("mod with mass mentions: %v", err)
	}
}

func TestCreateNameRules(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	for name, reason := range map[string]string{"": masquerade.ReasonEmpty, "System": masquerade.ReasonReserved, "strafe-system": masquerade.ReasonReserved,
		"SAM": masquerade.ReasonStaff, "moderators": masquerade.ReasonRole, strings.Repeat("x", 81): masquerade.ReasonLength} {
		_, err := w.svc.Create(ctx, w.user(owner), roomA, CreateInput{Name: name})
		var ne *masquerade.NameError
		if !errors.As(err, &ne) || ne.Reason != reason {
			t.Errorf("%q: %v, want %s", name, err, reason)
		}
	}
	if c := w.create(t, owner, roomA, "  Build   status "); c.Webhook.Name != "Build status" {
		t.Errorf("name stored as %q", c.Webhook.Name)
	}
}

func TestRoomLimit(t *testing.T) {
	w := newWorld(t)
	for i := 0; i < 15; i++ {
		w.create(t, owner, roomA, "CI")
	}
	_, err := w.svc.Create(context.Background(), w.user(owner), roomA, CreateInput{Name: "CI"})
	var le *LimitError
	if !errors.As(err, &le) || le.Max != 15 || le.Scope != "room" {
		t.Fatalf("16th webhook: %v", err)
	}
	// Another room still takes one.
	w.create(t, owner, roomB, "CI")
}

func TestOwningApplication(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	// The bot holds Manage Webhooks for the create, as an installed bot would.
	w.spaces.perms[botUser] = map[int64]int64{0: view | permissions.PermManageWebhooks}
	c := w.create(t, botUser, roomA, "Bot hook")
	if c.Webhook.ApplicationID == nil || *c.Webhook.ApplicationID != botUser {
		t.Fatalf("application_id = %v", c.Webhook.ApplicationID)
	}
	botCred := Credential{Bot: w.user(botUser), ClientKey: "x"}
	if _, err := w.svc.Get(ctx, w.user(botUser), c.Webhook.ID); err != nil {
		t.Errorf("the owning bot cannot read its webhook: %v", err)
	}
	// The owning bot executes with its own token, no webhook token.
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, botCred, ExecuteInput{Content: "hi"}); err != nil {
		t.Errorf("bot execute: %v", err)
	}
	other := w.create(t, owner, roomA, "Owner hook")
	if _, err := w.svc.Execute(ctx, other.Webhook.ID, botCred, ExecuteInput{Content: "hi"}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("a bot executed someone else's webhook: %v", err)
	}
	if _, err := w.svc.Get(ctx, w.user(viewer), c.Webhook.ID); permission(err) != "MANAGE_WEBHOOKS" {
		t.Errorf("a viewer read it: %v", err)
	}
	if _, err := w.svc.Get(ctx, w.user(stranger), c.Webhook.ID); !errors.Is(err, ErrUnknownWebhook) {
		t.Errorf("a stranger learns it exists: %v", err)
	}

	// Owning it is not a standing permission: a bot still in the space that lost Manage
	// Webhooks neither manages it nor executes it with its bot token...
	w.spaces.perms[botUser] = map[int64]int64{0: view}
	if _, err := w.svc.Get(ctx, w.user(botUser), c.Webhook.ID); permission(err) != "MANAGE_WEBHOOKS" {
		t.Errorf("a bot without Manage Webhooks read its webhook: %v", err)
	}
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, botCred, ExecuteInput{Content: "hi"}); permission(err) != "MANAGE_WEBHOOKS" {
		t.Errorf("a bot without Manage Webhooks executed with its bot token: %v", err)
	}
	if list, err := w.svc.ListSpace(ctx, w.user(botUser), fxSpace); err != nil || len(list) != 0 {
		t.Errorf("bot's space list = %v, %v", list, err)
	}
	// ...while the webhook's own token, which belongs to the room, still works.
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, Credential{Token: c.Token, ClientKey: "x"}, ExecuteInput{Content: "hi"}); err != nil {
		t.Errorf("the token stopped with the bot's permission: %v", err)
	}
	// With it back, it manages its webhook again.
	w.spaces.perms[botUser] = map[int64]int64{0: view | permissions.PermManageWebhooks}
	if list, err := w.svc.ListSpace(ctx, w.user(botUser), fxSpace); err != nil || len(list) != 2 {
		t.Errorf("bot's space list = %v, %v", list, err)
	}
}

// A bot no longer in the space (the hook that deletes its webhooks failed, or has not run
// yet) is a stranger to every token-less route: it learns nothing and changes nothing.
func TestOwningBotOutsideTheSpaceIsAStranger(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.spaces.perms[botUser] = map[int64]int64{0: view | permissions.PermManageWebhooks}
	c := w.create(t, botUser, roomA, "Bot hook")
	wid := c.Webhook.ID
	m, err := w.svc.Execute(ctx, wid, Credential{Bot: w.user(botUser), ClientKey: "x"}, ExecuteInput{Content: "before"})
	if err != nil {
		t.Fatal(err)
	}
	delete(w.spaces.perms, botUser) // not a member any more
	bot := w.user(botUser)
	cred := Credential{Bot: bot, ClientKey: "x"}
	name := "Renamed"
	content := "after"
	calls := map[string]func() error{
		"get": func() error { _, err := w.svc.Get(ctx, bot, wid); return err },
		"patch": func() error {
			_, err := w.svc.Patch(ctx, bot, wid, PatchInput{Name: &name})
			return err
		},
		"reset token": func() error { _, err := w.svc.ResetToken(ctx, bot, wid, ""); return err },
		"delete":      func() error { return w.svc.Delete(ctx, bot, wid, "") },
		"execute": func() error {
			_, err := w.svc.Execute(ctx, wid, cred, ExecuteInput{Content: "hi"})
			return err
		},
		"get with bot token": func() error { _, err := w.svc.GetWithToken(ctx, wid, cred); return err },
		"patch with bot token": func() error {
			_, err := w.svc.PatchWithToken(ctx, wid, cred, PatchInput{Name: &name})
			return err
		},
		"delete with bot token": func() error { return w.svc.DeleteWithToken(ctx, wid, cred, "") },
		"get message": func() error {
			_, err := w.svc.GetMessage(ctx, wid, cred, m.ID, nil)
			return err
		},
		"edit message": func() error {
			_, err := w.svc.EditMessage(ctx, wid, cred, m.ID, nil, EditInput{Content: &content})
			return err
		},
		"delete message": func() error { return w.svc.DeleteMessage(ctx, wid, cred, m.ID, nil) },
	}
	for what, call := range calls {
		if err := call(); !errors.Is(err, ErrUnknownWebhook) {
			t.Errorf("%s: %v, want unknown webhook", what, err)
		}
	}
	if list, err := w.svc.ListSpace(ctx, bot, fxSpace); err != nil || len(list) != 0 {
		t.Errorf("space list = %v, %v", list, err)
	}
	got, _ := w.repo.Get(ctx, wid)
	if got == nil || got.Name != "Bot hook" || got.TokenHash != c.Webhook.TokenHash {
		t.Fatalf("the webhook changed: %+v", got)
	}
	if len(w.msgs.edits) != 0 || len(w.msgs.deleted) != 0 || len(w.msgs.sent) != 1 {
		t.Errorf("messages touched: %d sent, %d edits, %d deletes", len(w.msgs.sent), len(w.msgs.edits), len(w.msgs.deleted))
	}
}

// A bot leaving, kicked, banned, removed or deleted (spaces' member-removed hook) takes the
// webhooks it made in that space with it; people's webhooks, and its own in other spaces, stay.
func TestBotRemovalDeletesItsWebhooks(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.spaces.perms[botUser] = map[int64]int64{0: view | permissions.PermManageWebhooks}
	a := w.create(t, botUser, roomA, "Bot A")
	b := w.create(t, botUser, roomB, "Bot B")
	elsewhere := w.create(t, botUser, roomOther, "Bot elsewhere")
	person := w.create(t, mod, roomA, "Person")
	w.updates = nil
	audits := len(w.spaces.audits)

	// A person leaving takes nothing, their own webhooks included (they belong to the room).
	w.svc.MemberRemoved(ctx, fxSpace, mod)
	if got, _ := w.repo.Get(ctx, person.Webhook.ID); got == nil {
		t.Fatal("a person's webhook went with them")
	}
	if len(w.spaces.audits) != audits || len(w.updates) != 0 {
		t.Fatalf("a person's leave logged %d entries and sent %v", len(w.spaces.audits)-audits, w.updates)
	}

	delete(w.spaces.perms, botUser)
	w.svc.MemberRemoved(ctx, fxSpace, botUser)
	for _, c := range []*Created{a, b} {
		if got, _ := w.repo.Get(ctx, c.Webhook.ID); got != nil {
			t.Errorf("%s kept after its bot left", c.Webhook.Name)
		}
		if _, err := w.svc.Execute(ctx, c.Webhook.ID, Credential{Token: c.Token, ClientKey: "x"}, ExecuteInput{Content: "hi"}); !errors.Is(err, ErrUnknownWebhook) {
			t.Errorf("%s's token still executes: %v", c.Webhook.Name, err)
		}
	}
	if got, _ := w.repo.Get(ctx, person.Webhook.ID); got == nil {
		t.Error("a person's webhook went with the bot")
	}
	if got, _ := w.repo.Get(ctx, elsewhere.Webhook.ID); got == nil {
		t.Error("the bot's webhook in another space went")
	}
	logged := w.spaces.audits[audits:]
	if len(logged) != 2 {
		t.Fatalf("audit entries %+v", logged)
	}
	targets := map[string]bool{}
	for _, e := range logged {
		if e.action != spaces.AuditWebhookDelete || e.actor != 0 || e.changes["via"].New != "creator_left" {
			t.Errorf("audit %+v", e)
		}
		targets[e.target] = true
	}
	if !targets[id.Format(a.Webhook.ID)] || !targets[id.Format(b.Webhook.ID)] {
		t.Errorf("audit targets %v", targets)
	}
	if len(w.updates) != 2 || w.updates[0] == w.updates[1] || (w.updates[0] != roomA && w.updates[0] != roomB) {
		t.Errorf("WEBHOOKS_UPDATE went to %v, want rooms %d and %d", w.updates, roomA, roomB)
	}
	if len(w.avatars.deleted) != 0 {
		t.Errorf("avatars deleted %v", w.avatars.deleted)
	}
	// Running again finds nothing.
	w.svc.MemberRemoved(ctx, fxSpace, botUser)
	if len(w.spaces.audits) != audits+2 {
		t.Error("a second removal logged again")
	}
}

func TestListsAreScopedToManagedRooms(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	a := w.create(t, owner, roomA, "A")
	w.create(t, owner, roomB, "B")
	list, err := w.svc.ListSpace(ctx, w.user(manager), fxSpace)
	if err != nil || len(list) != 1 || list[0].ID != a.Webhook.ID {
		t.Fatalf("manager's space list = %+v, %v", list, err)
	}
	if list, _ := w.svc.ListSpace(ctx, w.user(owner), fxSpace); len(list) != 2 {
		t.Errorf("owner sees %d", len(list))
	}
	if _, err := w.svc.ListRoom(ctx, w.user(manager), roomB); permission(err) != "MANAGE_WEBHOOKS" {
		t.Errorf("manager listed room B: %v", err)
	}
	// Lists and reads never carry the token.
	out := w.svc.JSONList(ctx, list, View{Creator: true})
	if _, ok := out[0]["token"]; ok {
		t.Error("a list carries a token")
	}
	if out[0]["creator"] == nil {
		t.Error("no creator for a manager")
	}
}

func TestTokens(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	wid := c.Webhook.ID
	if _, err := w.svc.GetWithToken(ctx, wid, Credential{Token: c.Token, ClientKey: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.GetWithToken(ctx, wid, Credential{Token: c.Token + "x", ClientKey: "a"}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("wrong token: %v", err)
	}
	if _, err := w.svc.GetWithToken(ctx, wid+1, Credential{Token: c.Token, ClientKey: "a"}); !errors.Is(err, ErrUnknownWebhook) {
		t.Errorf("unknown id: %v", err)
	}
	reset, err := w.svc.ResetToken(ctx, w.user(owner), wid, "leaked")
	if err != nil || reset.Token == c.Token {
		t.Fatalf("reset: %v", err)
	}
	if _, err := w.svc.Execute(ctx, wid, Credential{Token: c.Token, ClientKey: "a"}, ExecuteInput{Content: "x"}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("the old token still works: %v", err)
	}
	if _, err := w.svc.Execute(ctx, wid, Credential{Token: reset.Token, ClientKey: "a"}, ExecuteInput{Content: "x"}); err != nil {
		t.Errorf("the new token: %v", err)
	}
	if a := w.spaces.last(); a.action != spaces.AuditWebhookTokenReset || a.reason != "leaked" || a.changes["name"].New == nil {
		t.Errorf("audit %+v", a)
	}
	// The token view has no creator and no token.
	got := w.svc.JSON(ctx, c.Webhook, View{})
	if _, ok := got["creator"]; ok {
		t.Error("token view names the creator")
	}
	if _, ok := got["token"]; ok {
		t.Error("token view carries the token")
	}
	created := w.svc.JSON(ctx, c.Webhook, View{Creator: true, Token: c.Token})
	if created["url"] != "/webhooks/"+id.Format(wid)+"/"+c.Token {
		t.Errorf("url = %v", created["url"])
	}
}

func TestFailedTokensAreLimitedPerAddress(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	for i := 0; i < 30; i++ {
		if _, err := w.svc.GetWithToken(ctx, c.Webhook.ID, Credential{Token: "swh_wrong", ClientKey: "scanner"}); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	var re *RateLimitError
	if _, err := w.svc.GetWithToken(ctx, c.Webhook.ID, Credential{Token: c.Token, ClientKey: "scanner"}); !errors.As(err, &re) || re.Scope != "token" {
		t.Fatalf("31st from the scanner: %v", err)
	}
	if _, err := w.svc.GetWithToken(ctx, c.Webhook.ID, Credential{Token: c.Token, ClientKey: "someone else"}); err != nil {
		t.Errorf("another address is blocked too: %v", err)
	}
}

func TestExecute(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	cred := Credential{Token: c.Token, ClientKey: "ci"}
	m, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "build passed", Flags: FlagSuppressNotifications})
	if err != nil {
		t.Fatal(err)
	}
	sent := w.msgs.sent[0]
	if sent.RoomID != roomA || sent.Masquerade.Name != "CI" || sent.Masquerade.WebhookName != "CI" || !sent.Silent || sent.MassMentions {
		t.Errorf("sent %+v", sent)
	}
	if !m.IsWebhookMessage() {
		t.Error("not a webhook message")
	}
	if row, _ := w.repo.Get(ctx, c.Webhook.ID); row.LastUsedAt == nil {
		t.Error("last_used_at not set")
	}

	// Overrides.
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "x", Username: "Deploys", AvatarURL: "https://img.example/a.png"}); err != nil {
		t.Fatal(err)
	}
	if s := w.msgs.sent[1]; s.Masquerade.Name != "Deploys" || s.Masquerade.Avatar != "https://img.example/a.png" || s.Masquerade.WebhookName != "CI" {
		t.Errorf("override %+v", s.Masquerade)
	}
	refusals := []struct {
		name string
		in   ExecuteInput
		ok   func(error) bool
	}{
		{"staff name", ExecuteInput{Content: "x", Username: "sam"}, func(err error) bool { var ne *masquerade.NameError; return errors.As(err, &ne) && ne.Reason == "staff" }},
		{"http avatar", ExecuteInput{Content: "x", AvatarURL: "http://img.example/a.png"}, func(err error) bool { return errors.Is(err, ErrInvalidAvatar) }},
		{"attachment avatar", ExecuteInput{Content: "x", AvatarURL: "attachment://a.png"}, func(err error) bool { return errors.Is(err, ErrInvalidAvatar) }},
		{"unknown flag", ExecuteInput{Content: "x", Flags: 1 << 15}, func(err error) bool { var ue *UnsupportedFieldError; return errors.As(err, &ue) && ue.Field == "flags" }},
		{"empty", ExecuteInput{}, func(err error) bool { return errors.Is(err, messages.ErrEmptyMessage) }},
		{"another room's thread", ExecuteInput{Content: "x", ThreadID: ptr(int64(threadB))}, func(err error) bool { return errors.Is(err, ErrThreadNotInRoom) }},
		{"not a thread", ExecuteInput{Content: "x", ThreadID: ptr(int64(roomB))}, func(err error) bool { return errors.Is(err, ErrThreadNotInRoom) }},
	}
	w.svc.lim.rdb = nil // every execute counts, refused ones too: these would spend the budget
	for _, r := range refusals {
		if _, err := w.svc.Execute(ctx, c.Webhook.ID, cred, r.in); !r.ok(err) {
			t.Errorf("%s: %v", r.name, err)
		}
	}
	// A thread of its room.
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "in a thread", ThreadID: ptr(int64(threadA))}); err != nil {
		t.Fatal(err)
	}
	if s := w.msgs.sent[len(w.msgs.sent)-1]; s.RoomID != threadA {
		t.Errorf("sent to %d", s.RoomID)
	}
	// Files are uploaded for the webhook and handed over by id.
	files := []File{{Filename: "report.txt", Size: 5, Open: func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("hello")), nil }}}
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Files: files}); err != nil {
		t.Fatal(err)
	}
	if s := w.msgs.sent[len(w.msgs.sent)-1]; len(s.Attachments) != 1 || w.msgs.uploads[0] != "report.txt:hello" {
		t.Errorf("files: %+v %v", s.Attachments, w.msgs.uploads)
	}
}

func TestExecuteInAnEncryptedRoom(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	w.rooms[roomA].E2EEEnabled = ptr(true)
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, Credential{Token: c.Token}, ExecuteInput{Content: "x"}); !errors.Is(err, messages.ErrWebhookEncrypted) {
		t.Fatalf("err = %v", err)
	}
	if got := w.svc.JSON(ctx, c.Webhook, View{}); got["disabled_reason"] != "encrypted" {
		t.Errorf("disabled_reason = %v", got["disabled_reason"])
	}
	w.svc.RoomEncryptionChanged(ctx, fxSpace, roomA, true)
	if w.updates[len(w.updates)-1] != roomA {
		t.Error("no WEBHOOKS_UPDATE on the encryption change")
	}
	// Off again: the webhook works again on its own.
	w.rooms[roomA].E2EEEnabled = ptr(false)
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, Credential{Token: c.Token}, ExecuteInput{Content: "x"}); err != nil {
		t.Fatalf("after turning encryption off: %v", err)
	}
	if got := w.svc.JSON(ctx, c.Webhook, View{}); got["disabled_reason"] != nil {
		t.Errorf("disabled_reason = %v", got["disabled_reason"])
	}
}

func TestExecuteRateLimits(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	cred := Credential{Token: c.Token}
	for i := 0; i < 5; i++ {
		if _, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "x"}); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	var re *RateLimitError
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "x"}); !errors.As(err, &re) || re.Scope != "webhook" || re.Limit != 5 || re.RetryAfter <= 0 {
		t.Fatalf("6th send: %v", err)
	}
	// The room's budget is shared by its webhooks: 30 per window.
	w2 := newWorld(t)
	hooks := make([]*Created, 7)
	for i := range hooks {
		hooks[i] = w2.create(t, owner, roomA, "CI")
	}
	sent := 0
	var last error
	for _, h := range hooks {
		for j := 0; j < 5; j++ {
			if _, err := w2.svc.Execute(ctx, h.Webhook.ID, Credential{Token: h.Token}, ExecuteInput{Content: "x"}); err != nil {
				last = err
				continue
			}
			sent++
		}
	}
	if sent != 30 || !errors.As(last, &re) || re.Scope != "room" {
		t.Fatalf("room budget: %d sent, last %v", sent, last)
	}
}

func TestPatchAndMove(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, mod, roomA, "CI")
	name := "Builds"
	wh, err := w.svc.Patch(ctx, w.user(mod), c.Webhook.ID, PatchInput{Name: &name, Avatar: []byte("\x89PNG\r\n\x1a\n0000"), Reason: "rename"})
	if err != nil {
		t.Fatal(err)
	}
	if wh.Name != "Builds" || !strings.HasPrefix(wh.Avatar, "https://cdn.test/v1/webhooks/") {
		t.Fatalf("patched %+v", wh)
	}
	if a := w.spaces.last(); a.action != spaces.AuditWebhookUpdate || a.changes["name"].New != "Builds" || a.reason != "rename" {
		t.Errorf("audit %+v", a)
	}
	// Move within the space: Manage Webhooks needed in the target too.
	other := int64(roomOther)
	if _, err := w.svc.Patch(ctx, w.user(mod), c.Webhook.ID, PatchInput{RoomID: &other}); !errors.Is(err, ErrInvalidRoom) {
		t.Errorf("move to another space: %v", err)
	}
	enc := int64(roomE2EE)
	if _, err := w.svc.Patch(ctx, w.user(mod), c.Webhook.ID, PatchInput{RoomID: &enc}); !errors.Is(err, ErrRoomEncrypted) {
		t.Errorf("move to an encrypted room: %v", err)
	}
	b := int64(roomB)
	m := w.create(t, manager, roomA, "Mine")
	if _, err := w.svc.Patch(ctx, w.user(manager), m.Webhook.ID, PatchInput{RoomID: &b}); permission(err) != "MANAGE_WEBHOOKS" {
		t.Errorf("manager moved into a room they do not manage: %v", err)
	}
	moved, err := w.svc.Patch(ctx, w.user(mod), c.Webhook.ID, PatchInput{RoomID: &b})
	if err != nil || moved.RoomID != roomB {
		t.Fatalf("move: %v", err)
	}
	if row, _ := w.repo.Get(ctx, c.Webhook.ID); row.RoomID != roomB {
		t.Error("not moved in storage")
	}
	// Mass mentions on: Mention Everyone. Clearing the avatar deletes the file.
	on := true
	if _, err := w.svc.Patch(ctx, w.user(manager), m.Webhook.ID, PatchInput{MassMentions: &on}); permission(err) != "MENTION_EVERYONE" {
		t.Errorf("manager turned mass mentions on: %v", err)
	}
	if _, err := w.svc.Patch(ctx, w.user(mod), c.Webhook.ID, PatchInput{ClearAvatar: true}); err != nil {
		t.Fatal(err)
	}
	if len(w.avatars.deleted) != 1 {
		t.Errorf("avatar files deleted: %v", w.avatars.deleted)
	}
}

func TestTokenRoutesCannotMoveOrDelete(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	name := "Renamed"
	wh, err := w.svc.PatchWithToken(ctx, c.Webhook.ID, Credential{Token: c.Token}, PatchInput{Name: &name})
	if err != nil || wh.Name != "Renamed" {
		t.Fatalf("token patch: %v", err)
	}
	if a := w.spaces.last(); a.actor != 0 || a.changes["via"].New != "token" {
		t.Errorf("token patch audit %+v", a)
	}
	if err := w.svc.DeleteWithToken(ctx, c.Webhook.ID, Credential{Token: c.Token}, ""); err != nil {
		t.Fatal(err)
	}
	if a := w.spaces.last(); a.action != spaces.AuditWebhookDelete || a.actor != 0 || a.changes["via"].New != "token" {
		t.Errorf("token delete audit %+v", a)
	}
	if row, _ := w.repo.Get(ctx, c.Webhook.ID); row != nil {
		t.Error("not deleted")
	}
}

func TestWebhookMessagesThroughTheToken(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	d := w.create(t, owner, roomA, "Other")
	cred := Credential{Token: c.Token}
	m, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.GetMessage(ctx, d.Webhook.ID, Credential{Token: d.Token}, m.ID, nil); !errors.Is(err, messages.ErrMessageNotFound) {
		t.Errorf("another webhook read it: %v", err)
	}
	text := "v2"
	got, err := w.svc.EditMessage(ctx, c.Webhook.ID, cred, m.ID, nil, EditInput{Content: &text})
	if err != nil || got.Plaintext != "v2" {
		t.Fatalf("edit: %v", err)
	}
	if e := w.msgs.edits[0]; e.WebhookID != c.Webhook.ID || e.RoomID != roomA || e.MassMentions {
		t.Errorf("edit %+v", e)
	}
	if err := w.svc.DeleteMessage(ctx, d.Webhook.ID, Credential{Token: d.Token}, m.ID, nil); !errors.Is(err, messages.ErrMessageNotFound) {
		t.Errorf("another webhook deleted it: %v", err)
	}
	if err := w.svc.DeleteMessage(ctx, c.Webhook.ID, cred, m.ID, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRoomRemovedTakesItsWebhooks(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	name := "x"
	c := w.create(t, owner, roomA, "CI")
	if _, err := w.svc.Patch(ctx, w.user(owner), c.Webhook.ID, PatchInput{Name: &name, Avatar: []byte("GIF89a....")}); err != nil {
		t.Fatal(err)
	}
	keep := w.create(t, owner, roomB, "CI")
	w.svc.RoomRemoved(ctx, fxSpace, roomA)
	if row, _ := w.repo.Get(ctx, c.Webhook.ID); row != nil {
		t.Error("a deleted room's webhook survived")
	}
	if row, _ := w.repo.Get(ctx, keep.Webhook.ID); row == nil {
		t.Error("another room's webhook went too")
	}
	if len(w.avatars.deleted) != 1 {
		t.Errorf("avatar not removed: %v", w.avatars.deleted)
	}
}

func TestDataURI(t *testing.T) {
	if b, err := DecodeDataURI("data:image/png;base64,iVBORw0KGgo="); err != nil || len(b) != 8 {
		t.Errorf("png data uri: %v %d", err, len(b))
	}
	for _, bad := range []string{"https://x/a.png", "data:text/plain;base64,aGk=", "data:image/png,raw", "data:image/png;base64,***"} {
		if _, err := DecodeDataURI(bad); !errors.Is(err, ErrInvalidAvatar) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	// Not an image once decoded.
	w := newWorld(t)
	if _, err := w.svc.storeAvatar(context.Background(), 1, []byte("hello world")); !errors.Is(err, ErrInvalidAvatar) {
		t.Errorf("text as avatar: %v", err)
	}
}

func TestTokenFormat(t *testing.T) {
	a, ha, err := NewToken(TokenPrefix)
	if err != nil {
		t.Fatal(err)
	}
	b, _, _ := NewToken(TokenPrefix)
	if a == b || !strings.HasPrefix(a, "swh_") || len(a) != len("swh_")+43 {
		t.Errorf("tokens %q %q", a, b)
	}
	if !TokenMatches(a, ha) || TokenMatches(b, ha) || TokenMatches("", ha) || TokenMatches(a, "") {
		t.Error("TokenMatches")
	}
}

// A thread keeps the encryption setting its room had when it was made (threads copy
// E2EEEnabled), so a room that turns encryption on still has plaintext threads. Its webhooks
// are disabled with it: an execute into one of those threads (thread_id) is refused too, and
// so is editing a message there.
func TestExecuteIntoAThreadOfAnEncryptedRoom(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, owner, roomA, "CI")
	cred := Credential{Token: c.Token}
	m, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "before", ThreadID: ptr(int64(threadA))})
	if err != nil {
		t.Fatal(err)
	}
	w.rooms[roomA].E2EEEnabled = ptr(true) // the thread itself stays plaintext
	w.svc.RoomEncryptionChanged(ctx, fxSpace, roomA, true)
	if _, err := w.svc.Execute(ctx, c.Webhook.ID, cred, ExecuteInput{Content: "after", ThreadID: ptr(int64(threadA))}); !errors.Is(err, messages.ErrWebhookEncrypted) {
		t.Errorf("execute into the thread: err = %v, want room_encrypted", err)
	}
	content := "edited"
	if _, err := w.svc.EditMessage(ctx, c.Webhook.ID, cred, m.ID, ptr(int64(threadA)), EditInput{Content: &content}); !errors.Is(err, messages.ErrWebhookEncrypted) {
		t.Errorf("edit in the thread: err = %v, want room_encrypted", err)
	}
}

// A write only touches what it changed. A PATCH (here through a leaked token, which anyone
// holding it may repeat as fast as they like) that loaded the webhook before a manager reset
// its token must not write the old token hash back, nor turn mass mentions back on.
func TestAPatchRacingATokenResetKeepsTheReset(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	c := w.create(t, mod, roomA, "CI")
	if _, err := w.svc.Patch(ctx, w.user(mod), c.Webhook.ID, PatchInput{MassMentions: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	var reset *Created
	w.repo.beforeUpdate = func() {
		var err error
		if reset, err = w.svc.ResetToken(ctx, w.user(mod), c.Webhook.ID, "leaked"); err != nil {
			t.Error(err)
		}
		if _, err := w.svc.Patch(ctx, w.user(mod), c.Webhook.ID, PatchInput{MassMentions: ptr(false)}); err != nil {
			t.Error(err)
		}
	}
	name := "Renamed"
	if _, err := w.svc.PatchWithToken(ctx, c.Webhook.ID, Credential{Token: c.Token, ClientKey: "x"}, PatchInput{Name: &name}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.GetWithToken(ctx, c.Webhook.ID, Credential{Token: c.Token, ClientKey: "x"}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("the reset token works again: %v", err)
	}
	if _, err := w.svc.GetWithToken(ctx, c.Webhook.ID, Credential{Token: reset.Token, ClientKey: "x"}); err != nil {
		t.Errorf("the new token stopped working: %v", err)
	}
	row, _ := w.repo.Get(ctx, c.Webhook.ID)
	if row.MassMentions || row.Name != "Renamed" {
		t.Errorf("row after the race: mass_mentions=%v name=%q", row.MassMentions, row.Name)
	}
}
