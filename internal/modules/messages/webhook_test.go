package messages

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// whRepo is the message store a webhook's messages go through.
type whRepo struct {
	Repository
	stored  map[int64]*Message
	uploads map[int64]*AttachmentRow
	deleted []int64
}

func (r *whRepo) Create(_ context.Context, m *Message) error {
	cp := *m
	r.stored[m.ID] = &cp
	return nil
}

func (r *whRepo) GetByID(_ context.Context, _, msgID int64) (*Message, error) {
	if m := r.stored[msgID]; m != nil {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}

func (r *whRepo) UpdateWebhookMessage(_ context.Context, m *Message) error {
	cp := *m
	r.stored[m.ID] = &cp
	return nil
}

func (r *whRepo) SoftDelete(_ context.Context, _, msgID int64) (bool, error) {
	if slices.Contains(r.deleted, msgID) {
		return false, nil
	}
	r.deleted = append(r.deleted, msgID)
	return true, nil
}

func (r *whRepo) GetAttachment(_ context.Context, _, aid int64) (*AttachmentRow, error) {
	return r.uploads[aid], nil
}

func (r *whRepo) SetAttachmentMessage(_ context.Context, _, aid, msgID int64) error {
	if row := r.uploads[aid]; row != nil {
		row.MessageID = &msgID
	}
	return nil
}

func (r *whRepo) DeleteAttachment(_ context.Context, _, aid int64) error {
	delete(r.uploads, aid)
	return nil
}

const (
	hookID   = int64(5000)
	hookRole = int64(60)
)

type whWorld struct {
	svc   *Service
	repo  *whRepo
	rooms *fakeRooms
	auth  *fakeAuth
}

func newWhWorld(room *rooms.Room) *whWorld {
	space := int64(mirrorSpace)
	if room == nil {
		room = &rooms.Room{ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space}
	}
	w := &whWorld{
		repo:  &whRepo{stored: map[int64]*Message{}, uploads: map[int64]*AttachmentRow{}},
		rooms: &fakeRooms{room: room, totals: map[int64]int{}, baselines: map[int64]int64{}, readTo: map[int64]int64{}},
		auth:  &fakeAuth{perms: map[int64]int64{alice: permissions.DefaultEveryone}, ownInvites: map[string]bool{}},
	}
	// No user rows at all: a webhook's id has none, and must never render as Deleted User.
	w.svc = &Service{repo: w.repo, rooms: w.rooms, spaceAuth: w.auth, userRepo: deletionUsers{rows: map[int64]*auth.User{}}, cfg: &config.Config{}}
	return w
}

func (w *whWorld) send(t *testing.T, in WebhookSend) *Message {
	t.Helper()
	in.WebhookID = hookID
	if in.RoomID == 0 {
		in.RoomID = mirrorRoom
	}
	m, err := w.svc.CreateFromWebhook(context.Background(), &in)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAllowedMentionsFilter(t *testing.T) {
	users, roles := []int64{alice, bob}, []int64{hookRole}
	am := func(raw string) *AllowedMentions {
		a, err := ParseAllowedMentions(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		return a
	}
	cases := []struct {
		name           string
		am             *AllowedMentions
		mass           bool
		users, roles   int
		everyoneNotify bool
	}{
		{"absent: every kind, no mass", nil, false, 2, 0, false},
		{"absent with mass_mentions", nil, true, 2, 1, true},
		{"{} pings nobody", am(`{}`), true, 0, 0, false},
		{"parse users only", am(`{"parse":["users"]}`), true, 2, 0, false},
		{"one user whitelisted", am(`{"users":["2"]}`), true, 1, 0, false},
		{"everyone needs mass", am(`{"parse":["everyone","roles"]}`), false, 0, 0, false},
		{"everyone with mass", am(`{"parse":["everyone","roles"]}`), true, 0, 1, true},
		{"role whitelisted", am(`{"roles":["60"]}`), true, 0, 1, false},
	}
	for _, tc := range cases {
		u, r, e := tc.am.Filter(users, roles, true, tc.mass)
		if len(u) != tc.users || len(r) != tc.roles || e != tc.everyoneNotify {
			t.Errorf("%s: users %v roles %v everyone %v", tc.name, u, r, e)
		}
	}
	for _, bad := range []string{`{"parse":["users"],"users":["1"]}`, `{"parse":["roles"],"roles":["1"]}`, `{"parse":["channels"]}`, `{"users":["x"]}`, `[]`} {
		if _, err := ParseAllowedMentions(json.RawMessage(bad)); !errors.Is(err, ErrInvalidAllowedMentions) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if a, err := ParseAllowedMentions(nil); a != nil || err != nil {
		t.Errorf("absent: %v %v", a, err)
	}
}

func TestCreateFromWebhook(t *testing.T) {
	w := newWhWorld(nil)
	m := w.send(t, WebhookSend{Content: "build <@2> passed @everyone", Masquerade: Masquerade{Name: "CI", Avatar: "https://img.example/ci.png", WebhookName: "CI"}})
	stored := w.repo.stored[m.ID]
	if stored == nil || !stored.IsWebhookMessage() || stored.SenderID != hookID || *stored.WebhookID != hookID {
		t.Fatalf("stored %+v", stored)
	}
	if q := stored.Masquerade(); q == nil || q.Kind != MasqueradeWebhook || q.Name != "CI" {
		t.Fatalf("masquerade %+v", q)
	}
	// @everyone without mass_mentions stays text; the user mention notifies.
	if stored.MentionEveryone || !slices.Equal(stored.Mentions, []int64{alice}) {
		t.Errorf("mentions %v everyone %v", stored.Mentions, stored.MentionEveryone)
	}
	if !slices.Equal(w.rooms.incremented, []int64{alice}) {
		t.Errorf("badges for %v", w.rooms.incremented)
	}
	if len(w.rooms.readTo) != 0 {
		t.Errorf("a read cursor moved: %v", w.rooms.readTo)
	}

	// With mass mentions, @everyone reaches the room's members (never the webhook).
	w2 := newWhWorld(nil)
	w2.send(t, WebhookSend{Content: "@everyone deploy", MassMentions: true, Masquerade: Masquerade{Name: "CI"}})
	if got := w2.rooms.incremented; len(got) != 3 {
		t.Errorf("@everyone badges: %v", got)
	}
	// Silent: mentions stored, nobody's badge moves.
	w3 := newWhWorld(nil)
	m3 := w3.send(t, WebhookSend{Content: "<@2>", Silent: true, Masquerade: Masquerade{Name: "CI"}})
	if len(w3.rooms.incremented) != 0 || len(w3.repo.stored[m3.ID].Mentions) != 1 {
		t.Errorf("silent: badges %v, mentions %v", w3.rooms.incremented, w3.repo.stored[m3.ID].Mentions)
	}
	// Role mentions: only with mass mentions, and then unmentionable roles too.
	w4 := newWhWorld(nil)
	w4.send(t, WebhookSend{Content: "<@&50>", MassMentions: true, Masquerade: Masquerade{Name: "CI"}})
	if len(w4.auth.wideRoles) != 1 || !w4.auth.wideRoles[0] {
		t.Errorf("role expansion %v", w4.auth.wideRoles)
	}
	w5 := newWhWorld(nil)
	m5 := w5.send(t, WebhookSend{Content: "<@&50>", Masquerade: Masquerade{Name: "CI"}})
	if len(w5.repo.stored[m5.ID].MentionRoles) != 0 || len(w5.auth.wideRoles) != 0 {
		t.Errorf("a role was pinged without mass mentions")
	}
}

func TestCreateFromWebhookRoomRules(t *testing.T) {
	space := int64(mirrorSpace)
	on := true
	cases := []struct {
		name string
		room *rooms.Room
		want error
	}{
		{"encrypted", &rooms.Room{ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space, E2EEEnabled: &on}, ErrWebhookEncrypted},
		{"a PM", &rooms.Room{ID: mirrorRoom, Type: rooms.TypePM}, ErrWebhookRoom},
		{"a section", &rooms.Room{ID: mirrorRoom, Type: rooms.TypeRoomSection, SpaceID: &space}, ErrWebhookRoom},
		{"a private thread", &rooms.Room{ID: mirrorRoom, Type: rooms.TypeThread, SpaceID: &space, ThreadPrivate: &on}, ErrWebhookRoom},
		{"a locked thread", &rooms.Room{ID: mirrorRoom, Type: rooms.TypeThread, SpaceID: &space, ThreadLocked: &on}, ErrThreadLocked},
	}
	for _, tc := range cases {
		w := newWhWorld(tc.room)
		_, err := w.svc.CreateFromWebhook(context.Background(), &WebhookSend{WebhookID: hookID, RoomID: mirrorRoom, Content: "x"})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	w := newWhWorld(nil)
	if _, err := w.svc.CreateFromWebhook(context.Background(), &WebhookSend{WebhookID: hookID, RoomID: mirrorRoom}); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty: %v", err)
	}
	// A channel hosted on another instance is not this one's to post in.
	w.svc.federator = &fakeFederator{host: "a.example"}
	if _, err := w.svc.CreateFromWebhook(context.Background(), &WebhookSend{WebhookID: hookID, RoomID: mirrorRoom, Content: "x"}); !errors.Is(err, ErrWebhookRoom) {
		t.Errorf("mirror: %v", err)
	}
}

// A webhook's message serializes with the webhook as its author, never as a Deleted User,
// and with webhook_id and masquerade.
func TestWebhookMessageJSON(t *testing.T) {
	w := newWhWorld(nil)
	m := w.send(t, WebhookSend{Content: "hello", Masquerade: Masquerade{Name: "Deploys", Avatar: "https://img.example/d.png", WebhookName: "CI"}})
	out := w.svc.MessageJSON(context.Background(), w.repo.stored[m.ID], nil)
	author, _ := out["author"].(map[string]interface{})
	if author == nil || author["id"] != id.Format(hookID) || author["username"] != "Deploys" || author["bot"] != true || author["webhook"] != true {
		t.Fatalf("author %v", author)
	}
	if _, deleted := author["deleted"]; deleted {
		t.Error("rendered as a deleted user")
	}
	if out["webhook_id"] != id.Format(hookID) {
		t.Errorf("webhook_id %v", out["webhook_id"])
	}
	q, _ := out["masquerade"].(map[string]interface{})
	via, _ := q["via"].(map[string]interface{})
	hook, _ := via["webhook"].(map[string]interface{})
	if q["kind"] != "webhook" || q["name"] != "Deploys" || hook["id"] != id.Format(hookID) || hook["name"] != "CI" {
		t.Errorf("masquerade %v", q)
	}
	// No image proxy configured: an external avatar is not handed out at all (readers never
	// load it from its source).
	if q["avatar"] != nil || author["avatar"] != "" {
		t.Errorf("avatar leaked: %v / %v", q["avatar"], author["avatar"])
	}
	// The gateway payload and a page of history agree.
	ev := w.svc.messageEventPayloadEnriched(context.Background(), w.repo.stored[m.ID])
	if ev["webhook_id"] != id.Format(hookID) || ev["author"].(map[string]interface{})["webhook"] != true {
		t.Errorf("event %v", ev)
	}
	page := w.svc.MessagesJSON(context.Background(), []Message{*w.repo.stored[m.ID]}, nil)
	if page[0]["author"].(map[string]interface{})["webhook"] != true {
		t.Errorf("page %v", page[0])
	}
}

func TestWebhookMessageEditAndDelete(t *testing.T) {
	ctx := context.Background()
	w := newWhWorld(nil)
	m := w.send(t, WebhookSend{Content: "v1", Masquerade: Masquerade{Name: "CI"}})
	text := "v2 <@3> @everyone"
	if _, err := w.svc.EditWebhookMessage(ctx, &WebhookEdit{WebhookID: hookID + 1, RoomID: mirrorRoom, MessageID: m.ID, Content: &text}); !errors.Is(err, ErrMessageNotFound) {
		t.Errorf("another webhook edited it: %v", err)
	}
	got, err := w.svc.EditWebhookMessage(ctx, &WebhookEdit{WebhookID: hookID, RoomID: mirrorRoom, MessageID: m.ID, Content: &text})
	if err != nil {
		t.Fatal(err)
	}
	if got.Plaintext != text || !slices.Equal(got.Mentions, []int64{bob}) || got.MentionEveryone {
		t.Errorf("edited %+v", got)
	}
	if q := got.Masquerade(); q == nil || q.Name != "CI" {
		t.Error("an edit changed the identity")
	}
	if err := w.svc.DeleteWebhookMessage(ctx, hookID+1, mirrorRoom, m.ID); !errors.Is(err, ErrMessageNotFound) {
		t.Errorf("another webhook deleted it: %v", err)
	}
	if err := w.svc.DeleteWebhookMessage(ctx, hookID, mirrorRoom, m.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.repo.deleted, []int64{m.ID}) {
		t.Errorf("deleted %v", w.repo.deleted)
	}
	// A member's message is never a webhook's to touch.
	w.repo.stored[42] = &Message{ID: 42, RoomID: mirrorRoom, SenderID: hookID, Plaintext: "a person"}
	if _, err := w.svc.GetWebhookMessage(ctx, hookID, mirrorRoom, 42); !errors.Is(err, ErrMessageNotFound) {
		t.Errorf("a non-webhook message: %v", err)
	}
}

func TestWebhookFilesAreTheWebhooks(t *testing.T) {
	w := newWhWorld(nil)
	mine := &AttachmentRow{RoomID: mirrorRoom, ID: 801, UploaderID: hookID, Filename: "a.txt", URL: "https://cdn/x/a.txt", Size: 1}
	theirs := &AttachmentRow{RoomID: mirrorRoom, ID: 802, UploaderID: alice, Filename: "b.txt", URL: "https://cdn/x/b.txt", Size: 1}
	w.repo.uploads[801], w.repo.uploads[802] = mine, theirs
	if _, err := w.svc.CreateFromWebhook(context.Background(), &WebhookSend{WebhookID: hookID, RoomID: mirrorRoom, Attachments: []string{"802"}}); !errors.Is(err, ErrAttachmentNotFound) {
		t.Errorf("a member's upload was claimed: %v", err)
	}
	m := w.send(t, WebhookSend{Attachments: []string{"801"}, Masquerade: Masquerade{Name: "CI"}})
	if len(w.repo.stored[m.ID].Attachments()) != 1 || mine.MessageID == nil || *mine.MessageID != m.ID {
		t.Errorf("file not claimed: %+v", mine)
	}
}

// A webhook of the space's origin notifies a mirror's members of what the origin let it
// mention: it is no member here, so there are no permissions of its own to ask for.
func TestARelayedWebhookMessageNotifies(t *testing.T) {
	ctx := context.Background()
	push.SetProducing(true)
	defer push.SetProducing(false)
	hook := int64(hookID)
	for name, tc := range map[string]struct {
		m    Message
		want []int64
		wide bool
		jobs int
	}{
		"everyone":             {m: Message{MentionEveryone: true}, want: []int64{alice, bob, carol}, jobs: 1},
		"a role":               {m: Message{MentionRoles: []int64{mods}}, want: []int64{bob, carol}, wide: true, jobs: 1},
		"a silent everyone":    {m: Message{MentionEveryone: true, Flags: FlagSilent}},
		"silent, by name":      {m: Message{Mentions: []int64{alice}, MentionRoles: []int64{mods}, Flags: FlagSilent}, wide: true},
		"nobody in particular": {m: Message{}, jobs: 1},
	} {
		t.Run(name, func(t *testing.T) {
			w := newMirrorWorld()
			rdb, mem := redistest.New()
			w.svc.redis = rdb
			mem.AddToSet("push:users", id.Format(alice), id.Format(bob), id.Format(carol))
			m := tc.m
			m.ID, m.RoomID, m.SenderID, m.WebhookID, m.Plaintext, m.CreatedAt = 901, mirrorRoom, hook, &hook, "deployed", time.Now()
			m.SetMasquerade(&Masquerade{Kind: MasqueradeWebhook, Name: "CI"})
			for _, uid := range []int64{alice, bob, carol} {
				w.rooms.totals[uid]++ // an earlier mention, still unread
			}
			if err := w.svc.CreateFederated(ctx, mirrorRoom, []int64{alice, bob, carol}, &m); err != nil {
				t.Fatal(err)
			}
			if got := sorted(w.rooms.incremented); !slices.Equal(got, tc.want) {
				t.Errorf("badges for %v, want %v", got, tc.want)
			}
			if len(w.auth.wideRoles) > 0 && w.auth.wideRoles[0] != tc.wide {
				t.Errorf("roles expanded %v", w.auth.wideRoles)
			}
			if n := len(mem.Stream("push:jobs")); n != tc.jobs {
				t.Errorf("%d push jobs, want %d", n, tc.jobs)
			}
			if m.MentionEveryone != tc.m.MentionEveryone {
				t.Error("the message no longer says whom it mentions")
			}
			if err := w.svc.DeleteFederated(ctx, mirrorRoom, 901); err != nil {
				t.Fatal(err)
			}
			if got := sorted(w.rooms.decremented); !slices.Equal(got, tc.want) {
				t.Errorf("its delete took back %v, want %v", got, tc.want)
			}
		})
	}
}

// A silent message never moved a badge, so deleting it where it was posted eats nobody's.
func TestDeletingASilentWebhookMessage(t *testing.T) {
	w := newWhWorld(nil)
	m := w.send(t, WebhookSend{Content: "@everyone <@2>", MassMentions: true, Silent: true, Masquerade: Masquerade{Name: "CI"}})
	if !m.Silent() || CleanFlags(m.Flags)&FlagSilent == 0 {
		t.Fatalf("flags %d do not say silent", m.Flags)
	}
	w.rooms.totals[alice] = 1
	w.svc.rollbackDeletedMentionsSync(context.Background(), w.rooms.room, []int64{alice, bob, carol}, m)
	if len(w.rooms.decremented) != 0 {
		t.Errorf("took back %v", w.rooms.decremented)
	}
	// Only a webhook can be silent.
	if (&Message{SenderID: alice, Flags: FlagSilent}).Silent() {
		t.Error("a member's message is silent")
	}
}
