package messages

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// Messages a bridge posts: sent by the driving bot as a bridged person (a puppet).

const (
	bridgeID  = int64(6000)
	driver    = int64(70)
	puppetOne = int64(6101)
	puppetTwo = int64(6102)
)

// brRepo is whRepo with reactions.
type brRepo struct {
	*whRepo
	reactions []Reaction
}

func (r *brRepo) WithReactionWrite(ctx context.Context, roomID, messageID int64, write func(context.Context, []Reaction) error) error {
	rows, err := r.ListReactions(ctx, roomID, messageID)
	if err != nil {
		return err
	}
	return write(ctx, rows)
}

func (r *brRepo) AddReaction(_ context.Context, roomID, msgID, userID int64, emoji string) error {
	r.reactions = append(r.reactions, Reaction{RoomID: roomID, MessageID: msgID, UserID: userID, Emoji: emoji})
	return nil
}

func (r *brRepo) RemoveReaction(_ context.Context, _, msgID, userID int64, emoji string) (bool, error) {
	before := len(r.reactions)
	out := r.reactions[:0]
	for _, x := range r.reactions {
		if !(x.MessageID == msgID && x.UserID == userID && x.Emoji == emoji) {
			out = append(out, x)
		}
	}
	r.reactions = out
	return len(out) < before, nil
}

func (r *brRepo) ListReactorIDs(_ context.Context, roomID, messageID int64, emoji string) ([]int64, error) {
	var ids []int64
	for _, row := range r.reactions {
		if row.RoomID == roomID && row.MessageID == messageID && row.Emoji == emoji {
			ids = append(ids, row.UserID)
		}
	}
	return ids, nil
}

func (r *brRepo) ListReactions(_ context.Context, _, msgID int64) ([]Reaction, error) {
	var out []Reaction
	for _, x := range r.reactions {
		if x.MessageID == msgID {
			out = append(out, x)
		}
	}
	return out, nil
}

// brPolicyAuth is fakeAuth with a space policy (automod) for SendPolicy.
type brPolicyAuth struct {
	*fakeAuth
	policy spaces.SendPolicy
}

func (p *brPolicyAuth) SendPolicy(context.Context, int64, int64) (*spaces.SendPolicy, error) {
	cp := p.policy
	return &cp, nil
}

type recordingFeed struct {
	created, updated, deleted []int64
	reactions                 []string
}

func (f *recordingFeed) MessageCreated(_ context.Context, _ *rooms.Room, m *Message) {
	f.created = append(f.created, m.ID)
}
func (f *recordingFeed) MessageUpdated(_ context.Context, _ *rooms.Room, m *Message) {
	f.updated = append(f.updated, m.ID)
}
func (f *recordingFeed) MessageDeleted(_ context.Context, _ *rooms.Room, m *Message, _ int64) {
	f.deleted = append(f.deleted, m.ID)
}
func (f *recordingFeed) ReactionChanged(_ context.Context, _ *rooms.Room, _, _ int64, emoji string, p *PuppetRef, added bool) {
	tag := emoji
	if p != nil {
		tag += ":puppet"
	}
	if !added {
		tag += ":removed"
	}
	f.reactions = append(f.reactions, tag)
}

type puppetDir map[int64]PuppetRef

func (d puppetDir) Puppets(_ context.Context, ids []int64) map[int64]PuppetRef {
	out := map[int64]PuppetRef{}
	for _, pid := range ids {
		if p, ok := d[pid]; ok {
			out[pid] = p
		}
	}
	return out
}

type brWorld struct {
	svc   *Service
	repo  *brRepo
	rooms *fakeRooms
	auth  *brPolicyAuth
	feed  *recordingFeed
	mem   *redistest.Redis
}

func newBrWorld(room *rooms.Room) *brWorld {
	space := int64(mirrorSpace)
	if room == nil {
		room = &rooms.Room{ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space}
	}
	rdb, mem := redistest.New()
	w := &brWorld{
		repo:  &brRepo{whRepo: &whRepo{stored: map[int64]*Message{}, uploads: map[int64]*AttachmentRow{}}},
		rooms: &fakeRooms{room: room, totals: map[int64]int{}, baselines: map[int64]int64{}, readTo: map[int64]int64{}},
		auth:  &brPolicyAuth{fakeAuth: &fakeAuth{perms: map[int64]int64{alice: permissions.DefaultEveryone, driver: permissions.DefaultEveryone}, ownInvites: map[string]bool{}}},
		feed:  &recordingFeed{},
		mem:   mem,
	}
	users := deletionUsers{rows: map[int64]*auth.User{
		driver: {ID: driver, Username: "strife", DisplayName: "Strife", Bot: true},
		alice:  {ID: alice, Username: "alice"},
	}}
	w.svc = &Service{repo: w.repo, rooms: w.rooms, spaceAuth: w.auth, userRepo: users, redis: rdb, cfg: &config.Config{}}
	w.svc.SetBridgeFeed(w.feed)
	return w
}

func (w *brWorld) send(t *testing.T, in BridgeSend) *Message {
	t.Helper()
	in.BridgeID, in.DriverID = bridgeID, driver
	if in.RoomID == 0 {
		in.RoomID = mirrorRoom
	}
	if in.PuppetID == 0 {
		in.PuppetID = puppetOne
	}
	if in.Masquerade.Name == "" {
		in.Masquerade = Masquerade{Name: "Alice", Avatar: "https://cdn.discordapp.com/a.png", WebhookName: "Discord #general", Platform: "discord"}
	}
	m, err := w.svc.CreateFromBridge(context.Background(), &in)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCreateFromBridge(t *testing.T) {
	w := newBrWorld(nil)
	m := w.send(t, BridgeSend{MessageID: 777, Content: "hi <@2> @everyone <@&60>"})
	stored := w.repo.stored[777]
	if stored == nil || stored.SenderID != driver || stored.WebhookID == nil || *stored.WebhookID != bridgeID || stored.IsWebhookMessage() || !stored.IsBridgeMessage() {
		t.Fatalf("stored %+v", stored)
	}
	q := stored.Masquerade()
	if q.Kind != MasqueradeBridge || q.Bridge != id.Format(bridgeID) || q.Puppet != id.Format(puppetOne) || q.Platform != "discord" {
		t.Errorf("masquerade %+v", q)
	}
	// A bridged message pings nobody: no users, no roles, no @everyone.
	if len(stored.Mentions) != 0 || stored.MentionEveryone || len(stored.MentionRoles) != 0 || len(w.rooms.incremented) != 0 {
		t.Errorf("mentions %v / %v / %v, badges %v", stored.Mentions, stored.MentionEveryone, stored.MentionRoles, w.rooms.incremented)
	}
	if len(w.rooms.readTo) != 0 {
		t.Error("the driver's read cursor moved")
	}
	if !slices.Equal(w.feed.created, []int64{m.ID}) {
		t.Errorf("feed %v", w.feed.created)
	}
	// A reply pings the person replied to (reply_pings), and only them.
	w.repo.stored[900] = &Message{ID: 900, RoomID: mirrorRoom, SenderID: alice, Plaintext: "question"}
	parent := int64(900)
	r := w.send(t, BridgeSend{MessageID: 778, Content: "answer", ReplyToID: &parent, ReplyPing: true})
	if !slices.Equal(w.repo.stored[r.ID].Mentions, []int64{alice}) || !slices.Equal(w.rooms.incremented, []int64{alice}) {
		t.Errorf("reply ping %v / %v", w.repo.stored[r.ID].Mentions, w.rooms.incremented)
	}
	// Not when the parent is itself bridged (it has no person to ping).
	parent = 777
	r2 := w.send(t, BridgeSend{MessageID: 779, Content: "re", ReplyToID: &parent, ReplyPing: true})
	if len(w.repo.stored[r2.ID].Mentions) != 0 {
		t.Errorf("pinged a bridged message's sender: %v", w.repo.stored[r2.ID].Mentions)
	}
	// The room rules: never a thread, a voice room's text or an encrypted room.
	space := int64(mirrorSpace)
	on := true
	for name, room := range map[string]*rooms.Room{
		"thread":    {ID: mirrorRoom, Type: rooms.TypeThread, SpaceID: &space},
		"voice":     {ID: mirrorRoom, Type: rooms.TypeSpaceVoice, SpaceID: &space},
		"encrypted": {ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space, E2EEEnabled: &on},
	} {
		w := newBrWorld(room)
		_, err := w.svc.CreateFromBridge(context.Background(), &BridgeSend{BridgeID: bridgeID, DriverID: driver, PuppetID: puppetOne, RoomID: mirrorRoom, Content: "x"})
		if err == nil {
			t.Errorf("%s: posted", name)
		}
	}
}

func TestBridgedMessageJSON(t *testing.T) {
	w := newBrWorld(nil)
	m := w.send(t, BridgeSend{MessageID: 801, Content: "hello", Masquerade: Masquerade{
		Name: "Alice", Avatar: "https://cdn.discordapp.com/a.png", WebhookName: "Discord #general", Platform: "other", PlatformName: "Mastodon",
		ExternalBot: true, ProfileURL: "https://example.social/@alice", Lookalike: &Lookalike{ID: "2", Username: "alice"},
	}})
	out := w.svc.MessageJSON(context.Background(), w.repo.stored[m.ID], nil)
	author, _ := out["author"].(map[string]interface{})
	if author["id"] != id.Format(puppetOne) || author["username"] != "Alice" || author["bot"] != true || author["webhook"] != true {
		t.Fatalf("author %v", author)
	}
	if out["sender_id"] != id.Format(driver) || out["webhook_id"] != id.Format(bridgeID) {
		t.Errorf("ids %v / %v", out["sender_id"], out["webhook_id"])
	}
	q, _ := out["masquerade"].(map[string]interface{})
	b, _ := q["bridge"].(map[string]interface{})
	via, _ := q["via"].(map[string]interface{})
	if q["kind"] != "bridge" || q["name"] != "Alice" || b["id"] != id.Format(bridgeID) || b["puppet_id"] != id.Format(puppetOne) ||
		b["platform"] != "other" || b["platform_name"] != "Mastodon" || b["name"] != "Discord #general" || b["external_bot"] != true ||
		b["profile_url"] != "https://example.social/@alice" {
		t.Errorf("masquerade %v", q)
	}
	if via["id"] != id.Format(driver) || via["bot"] != true {
		t.Errorf("via %v", via)
	}
	if la, _ := q["lookalike"].(map[string]interface{}); la["username"] != "alice" {
		t.Errorf("lookalike %v", q["lookalike"])
	}
	// The external user id is nowhere; the avatar never from its source without a proxy.
	for _, k := range []string{"external_user_id", "external_id"} {
		if _, ok := b[k]; ok {
			t.Errorf("%s leaked", k)
		}
	}
	if q["avatar"] != nil || author["avatar"] != "" {
		t.Errorf("avatar from its source: %v / %v", q["avatar"], author["avatar"])
	}
	if PlatformLabel("discord", "") != "Discord" || PlatformLabel("other", "Mastodon") != "Mastodon" || PlatformLabel("other", "") != "bridge" {
		t.Error("platform labels")
	}
}

func TestBridgeEditDeleteAndOwnership(t *testing.T) {
	ctx := context.Background()
	w := newBrWorld(nil)
	m := w.send(t, BridgeSend{MessageID: 811, Content: "v1"})
	text := "v2 <@2>"
	if _, err := w.svc.EditBridgeMessage(ctx, &BridgeEdit{BridgeID: bridgeID + 1, RoomID: mirrorRoom, MessageID: m.ID, Content: &text}); !errors.Is(err, ErrNotBridgeMessage) {
		t.Errorf("another bridge edited it: %v", err)
	}
	got, err := w.svc.EditBridgeMessage(ctx, &BridgeEdit{BridgeID: bridgeID, RoomID: mirrorRoom, MessageID: m.ID, Content: &text})
	if err != nil || got.Plaintext != text || got.Masquerade().Name != "Alice" || len(got.Mentions) != 0 {
		t.Fatalf("edit %v %+v", err, got)
	}
	if !slices.Equal(w.feed.updated, []int64{m.ID}) {
		t.Errorf("feed %v", w.feed.updated)
	}
	// The driving bot can't edit it through the ordinary route: it is the puppet's.
	if _, err := w.svc.Edit(ctx, driver, mirrorRoom, m.ID, &EditMessageInput{Plaintext: "sneaky"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("ordinary edit: %v", err)
	}
	if err := w.svc.DeleteBridgeMessage(ctx, bridgeID, driver, mirrorRoom, m.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.repo.deleted, []int64{m.ID}) || !slices.Equal(w.feed.deleted, []int64{m.ID}) {
		t.Errorf("deleted %v feed %v", w.repo.deleted, w.feed.deleted)
	}
	if st, gone, err := w.svc.MessageState(ctx, mirrorRoom, 999); st != nil || gone || err != nil {
		t.Errorf("state of nothing: %v %v %v", st, gone, err)
	}
}

func TestPuppetSlowmodeAndAutomod(t *testing.T) {
	space := int64(mirrorSpace)
	w := newBrWorld(&rooms.Room{ID: mirrorRoom, Type: rooms.TypeSpaceText, SpaceID: &space, SlowmodeSeconds: 30})
	w.send(t, BridgeSend{MessageID: 821, Content: "one"})
	_, err := w.svc.CreateFromBridge(context.Background(), &BridgeSend{BridgeID: bridgeID, DriverID: driver, PuppetID: puppetOne, RoomID: mirrorRoom, Content: "two",
		Masquerade: Masquerade{Name: "Alice"}})
	var slow *SlowmodeError
	if !errors.As(err, &slow) {
		t.Errorf("slowmode per puppet: %v", err)
	}
	// Another puppet has its own window.
	w.send(t, BridgeSend{MessageID: 822, PuppetID: puppetTwo, Content: "other"})
	if !w.mem.HasString("slow:" + id.Format(mirrorRoom) + ":p" + id.Format(puppetOne)) {
		t.Error("slowmode key not per puppet")
	}

	// Automod: repeated text from one puppet.
	w2 := newBrWorld(nil)
	w2.auth.policy = spaces.SendPolicy{AutomodFlags: spaces.AutomodRepeatedMessages}
	text := "buy cheap followers now at my site"
	var aerr *AutomodError
	blocked := false
	for i := 0; i < 6; i++ {
		_, err := w2.svc.CreateFromBridge(context.Background(), &BridgeSend{BridgeID: bridgeID, DriverID: driver, PuppetID: puppetOne, RoomID: mirrorRoom, Content: text,
			MessageID: int64(830 + i), Masquerade: Masquerade{Name: "Spammer"}})
		if errors.As(err, &aerr) {
			blocked = true
			break
		}
	}
	if !blocked {
		t.Error("repeated text from a puppet was never stopped")
	}
}

func TestPuppetReactions(t *testing.T) {
	ctx := context.Background()
	w := newBrWorld(nil)
	w.svc.cfg = &config.Config{}
	m := w.send(t, BridgeSend{MessageID: 841, Content: "react to me"})
	p := PuppetRef{BridgeID: bridgeID, PuppetID: puppetTwo, Name: "Bob", Avatar: "https://cdn.discordapp.com/b.png", Platform: "discord"}
	sum, err := w.svc.ReactAsPuppet(ctx, mirrorRoom, m.ID, p, "👍", false)
	if err != nil || len(sum) != 1 || sum[0].Count != 1 {
		t.Fatalf("react %v %v", sum, err)
	}
	var ev *redistest.Event
	for _, e := range w.mem.Published() {
		if e.Type == "MESSAGE_REACTION_ADD" {
			e := e
			ev = &e
		}
	}
	if ev == nil || ev.Data["user_id"] != id.Format(puppetTwo) || ev.Data["puppet"].(map[string]any)["name"] != "Bob" || ev.Data["puppet"].(map[string]any)["avatar"] != nil ||
		ev.Data["puppet"].(map[string]any)["platform_name"] != "Discord" {
		t.Fatalf("event %+v", ev)
	}
	if !slices.Equal(w.feed.reactions, []string{"👍:puppet"}) {
		t.Errorf("feed %v", w.feed.reactions)
	}
	// Reactor lists name the puppet (not a Deleted User), from the directory or, on a mirror,
	// from what the relay said.
	w.svc.SetPuppetDirectory(puppetDir{puppetTwo: p})
	users, puppets, err := w.svc.ListReactorsWithPuppets(ctx, alice, mirrorRoom, m.ID, "👍")
	if err != nil || len(users) != 1 || users[0].Username != "Bob" || !users[0].Bot || users[0].IsDeleted() || puppets[puppetTwo].BridgeID != bridgeID {
		t.Fatalf("reactors %+v %v %v", users, puppets, err)
	}
	if pj := PuppetJSON(puppets[puppetTwo]); pj["platform"] != "discord" || pj["platform_name"] != "Discord" ||
		pj["bridge_id"] != id.Format(bridgeID) || pj["puppet_id"] != id.Format(puppetTwo) {
		t.Errorf("puppet json %v", pj)
	}
	if pj := PuppetJSON(PuppetRef{Platform: "other", PlatformName: "Mastodon"}); pj["platform_name"] != "Mastodon" {
		t.Errorf("other platform %v", pj)
	}
	w.svc.SetPuppetDirectory(nil)
	w.svc.puppets = nil
	w.svc.RememberPuppet(ctx, p)
	users, _, _ = w.svc.ListReactorsWithPuppets(ctx, alice, mirrorRoom, m.ID, "👍")
	if len(users) != 1 || users[0].Username != "Bob" {
		t.Errorf("remembered puppet %+v", users)
	}
	if _, err := w.svc.ReactAsPuppet(ctx, mirrorRoom, m.ID, p, "👍", true); err != nil {
		t.Fatal(err)
	}
	if len(w.repo.reactions) != 0 {
		t.Errorf("not withdrawn: %v", w.repo.reactions)
	}
	// From the origin, on a mirror.
	if err := w.svc.ReactAsPuppetFederated(ctx, mirrorRoom, m.ID, p, "🎉", false); err != nil || len(w.repo.reactions) != 1 || w.repo.reactions[0].UserID != puppetTwo {
		t.Errorf("federated %v %v", err, w.repo.reactions)
	}
}

func TestBridgeNotice(t *testing.T) {
	w := newBrWorld(nil)
	n, err := w.svc.PostBridgeNotice(context.Background(), mirrorRoom, "bridge_created", map[string]string{"platform": "discord", "bridge_id": "1"})
	if err != nil || n.SystemType != "bridge_created" || n.SenderID != 0 || w.repo.stored[n.ID] == nil {
		t.Fatalf("notice %v %+v", err, n)
	}
	if len(w.feed.created) != 0 {
		t.Error("a notice went on the feed")
	}
}
