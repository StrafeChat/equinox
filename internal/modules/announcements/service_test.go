package announcements

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/webhooks"
)

// ---- fakes ----------------------------------------------------------------------------

type memRepo struct {
	followers map[int64][]Follower
	copies    map[string][]CopyRow
}

func newMemRepo() *memRepo {
	return &memRepo{followers: map[int64][]Follower{}, copies: map[string][]CopyRow{}}
}

func (r *memRepo) AddFollower(_ context.Context, f *Follower) error {
	r.followers[f.SourceRoomID] = append(r.followers[f.SourceRoomID], *f)
	return nil
}
func (r *memRepo) RemoveFollower(_ context.Context, src int64, domain string, wid int64) error {
	list := r.followers[src][:0:0]
	for _, f := range r.followers[src] {
		if f.Domain != domain || f.WebhookID != wid {
			list = append(list, f)
		}
	}
	r.followers[src] = list
	return nil
}
func (r *memRepo) ListFollowers(_ context.Context, src int64) ([]Follower, error) {
	return append([]Follower(nil), r.followers[src]...), nil
}
func (r *memRepo) DeleteFollowers(_ context.Context, src int64) error {
	delete(r.followers, src)
	return nil
}
func (r *memRepo) PutCopy(_ context.Context, c *CopyRow) error {
	r.copies[c.Source] = append(r.copies[c.Source], *c)
	return nil
}
func (r *memRepo) ListCopies(_ context.Context, src string) ([]CopyRow, error) {
	return append([]CopyRow(nil), r.copies[src]...), nil
}
func (r *memRepo) DeleteCopies(_ context.Context, src string) error {
	delete(r.copies, src)
	return nil
}

type memRooms map[int64]*rooms.Room

func (m memRooms) GetByID(_ context.Context, id int64) (*rooms.Room, error) { return m[id], nil }

type memSpaces struct {
	perms map[[2]int64]int64 // (user, room) -> bits
	names map[int64]string
	adult map[int64]bool // room -> age-restricted
}

func (s *memSpaces) RoomAgeRestricted(_ context.Context, room *rooms.Room) (bool, error) {
	return s.adult[room.ID], nil
}

func (s *memSpaces) EffectiveChannelPermissions(_ context.Context, userID, _, roomID int64) (int64, error) {
	p, ok := s.perms[[2]int64{userID, roomID}]
	if !ok {
		return 0, spaces.ErrNotMember
	}
	return p, nil
}
func (s *memSpaces) GetSpace(_ context.Context, id int64) (*spaces.Space, error) {
	return &spaces.Space{ID: id, Name: s.names[id], Icon: "https://cdn.example/icon.png"}, nil
}

type memMsgs struct {
	msgs    map[int64]*messages.Message
	nextID  int64
	created []*messages.Copy
	updated []int64
	deleted []int64
	notices []int64
}

func (m *memMsgs) PublishableMessage(_ context.Context, roomID, msgID int64) (*rooms.Room, *messages.Message, error) {
	msg := m.msgs[msgID]
	if msg == nil || msg.RoomID != roomID {
		return nil, nil, messages.ErrMessageNotFound
	}
	if msg.SystemType != "" || msg.Flags&messages.FlagIsCrosspost != 0 {
		return nil, nil, messages.ErrNotPublishable
	}
	cp := *msg
	return &rooms.Room{ID: roomID}, &cp, nil
}
func (m *memMsgs) MarkPublished(_ context.Context, _ *rooms.Room, msg *messages.Message) (*messages.Message, error) {
	m.msgs[msg.ID].Flags |= messages.FlagPublished
	cp := *m.msgs[msg.ID]
	return &cp, nil
}
func (m *memMsgs) CreateCopy(_ context.Context, in *messages.Copy) (*messages.Message, error) {
	m.nextID++
	m.created = append(m.created, in)
	return &messages.Message{ID: 9000 + m.nextID, RoomID: in.RoomID}, nil
}
func (m *memMsgs) UpdateCopy(_ context.Context, _, _, msgID int64, _ string, _ []messages.Embed) error {
	m.updated = append(m.updated, msgID)
	return nil
}
func (m *memMsgs) DeleteCopy(_ context.Context, _, _, msgID int64) error {
	m.deleted = append(m.deleted, msgID)
	return nil
}
func (m *memMsgs) PostFollowNotice(_ context.Context, roomID, _ int64, _, _ string) {
	m.notices = append(m.notices, roomID)
}
func (m *memMsgs) FlattenMentions(_ context.Context, _ int64, text string) string {
	return "flat:" + text
}
func (m *memMsgs) Get(_ context.Context, _, _, msgID int64) (*messages.Message, []messages.ReactionSummary, error) {
	return m.msgs[msgID], nil, nil
}

type memHooks struct {
	hooks   map[int64]*webhooks.Webhook
	next    int64
	removed []int64
	refuse  error
}

func (h *memHooks) FollowTarget(_ context.Context, _ *auth.User, roomID int64, src webhooks.FollowSource) (*rooms.Room, error) {
	if h.refuse != nil {
		return nil, h.refuse
	}
	for _, w := range h.hooks {
		if w.RoomID == roomID && w.FollowsFrom(src.Domain, src.RoomID) {
			return nil, webhooks.ErrAlreadyFollowing
		}
	}
	sid := int64(77)
	return &rooms.Room{ID: roomID, SpaceID: &sid, Type: rooms.TypeSpaceText}, nil
}
func (h *memHooks) CreateFollower(_ context.Context, _ *auth.User, room *rooms.Room, src webhooks.FollowSource) (*webhooks.Webhook, error) {
	h.next++
	sid, rid := src.SpaceID, src.RoomID
	w := &webhooks.Webhook{ID: 500 + h.next, Type: webhooks.TypeFollower, RoomID: room.ID, SpaceID: *room.SpaceID, SourceSpaceID: &sid, SourceRoomID: &rid, SourceDomain: src.Domain}
	h.hooks[w.ID] = w
	return w, nil
}
func (h *memHooks) RemoveFollower(_ context.Context, wid int64, domain string, src int64) {
	if w := h.hooks[wid]; w != nil && w.FollowsFrom(domain, src) {
		delete(h.hooks, wid)
		h.removed = append(h.removed, wid)
	}
}
func (h *memHooks) Follower(_ context.Context, wid int64, domain string, src int64) *webhooks.Webhook {
	if w := h.hooks[wid]; w != nil && w.FollowsFrom(domain, src) {
		return w
	}
	return nil
}

type memFed struct {
	origin     map[int64]string
	follows    []int64
	unfollows  []int64
	deliveries map[string][]*Delivery
	published  []int64
}

func (f *memFed) OriginOf(_ context.Context, room *rooms.Room) (string, int64, int64) {
	if d := f.origin[room.ID]; d != "" {
		return d, 4000, room.ID + 1000
	}
	return "", 0, 0
}
func (f *memFed) Follow(_ context.Context, _ string, _ *rooms.Room, _ *auth.User, wid int64) error {
	f.follows = append(f.follows, wid)
	return nil
}
func (f *memFed) Unfollow(_ context.Context, _ string, _, wid int64) {
	f.unfollows = append(f.unfollows, wid)
}
func (f *memFed) Deliver(_ context.Context, domain string, d *Delivery) {
	f.deliveries[domain] = append(f.deliveries[domain], d)
}
func (f *memFed) PublishRemote(_ context.Context, _ string, _ *rooms.Room, _, msgID int64) error {
	f.published = append(f.published, msgID)
	return nil
}

// ---- fixture ---------------------------------------------------------------------------

const (
	spaceA    = 1
	annRoom   = 10 // announcement room in space A
	plainRoom = 11 // plain text room in space A
	mirrorAnn = 12 // a mirrored announcement room hosted on b.example
	target    = 20 // a room in another space here
	alice     = 100
	bob       = 101
)

type fixture struct {
	svc   *Service
	repo  *memRepo
	msgs  *memMsgs
	hooks *memHooks
	fed   *memFed
	sp    *memSpaces
}

func newFixture() *fixture {
	on := true
	sid := int64(spaceA)
	rs := memRooms{
		annRoom:   {ID: annRoom, Type: rooms.TypeSpaceText, SpaceID: &sid, Name: "news", Announcement: &on},
		plainRoom: {ID: plainRoom, Type: rooms.TypeSpaceText, SpaceID: &sid, Name: "chat"},
		mirrorAnn: {ID: mirrorAnn, Type: rooms.TypeSpaceText, SpaceID: &sid, Name: "remote-news", Announcement: &on},
	}
	view := permissions.PermViewRoom
	send := view | permissions.PermSendMessages
	mod := send | permissions.PermManageMessages
	sp := &memSpaces{perms: map[[2]int64]int64{
		{alice, annRoom}: mod, {alice, plainRoom}: send, {alice, mirrorAnn}: mod,
		{bob, annRoom}: send,
	}, names: map[int64]string{spaceA: "Space A"}}
	f := &fixture{
		repo: newMemRepo(), sp: sp,
		msgs:  &memMsgs{msgs: map[int64]*messages.Message{}},
		hooks: &memHooks{hooks: map[int64]*webhooks.Webhook{}},
		fed:   &memFed{origin: map[int64]string{mirrorAnn: "b.example"}, deliveries: map[string][]*Delivery{}},
	}
	f.svc = NewService(f.repo, rs, f.msgs, f.hooks, sp, nil, "")
	f.svc.SetFederator(f.fed)
	f.svc.runLater = func(fn func(context.Context)) { fn(context.Background()) }
	return f
}

func (f *fixture) message(id, roomID, sender int64, text string) {
	f.msgs.msgs[id] = &messages.Message{ID: id, RoomID: roomID, SenderID: sender, Plaintext: text}
}

var (
	userAlice = &auth.User{ID: alice}
	userBob   = &auth.User{ID: bob}
)

// ---- tests ----------------------------------------------------------------------------

func TestFollowLocal(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	got, err := f.svc.Follow(ctx, userAlice, annRoom, target)
	if err != nil {
		t.Fatal(err)
	}
	if got.RoomID != annRoom || f.hooks.hooks[got.WebhookID] == nil {
		t.Fatalf("follow answer %+v", got)
	}
	if fl := f.repo.followers[annRoom]; len(fl) != 1 || fl[0].Domain != "" || fl[0].TargetRoomID != target {
		t.Fatalf("followers %+v", fl)
	}
	if len(f.msgs.notices) != 1 || f.msgs.notices[0] != target {
		t.Fatalf("notice %+v", f.msgs.notices)
	}
	// Following twice into the same room is refused; following a plain room is not possible.
	if _, err := f.svc.Follow(ctx, userAlice, annRoom, target); !errors.Is(err, webhooks.ErrAlreadyFollowing) {
		t.Fatalf("second follow: %v", err)
	}
	if _, err := f.svc.Follow(ctx, userAlice, plainRoom, target); !errors.Is(err, ErrNotAnnouncement) {
		t.Fatalf("plain room: %v", err)
	}
	// Someone who cannot see the room learns nothing about it.
	if _, err := f.svc.Follow(ctx, &auth.User{ID: 999}, annRoom, target); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("stranger: %v", err)
	}
	if _, err := f.svc.Follow(ctx, userAlice, annRoom, annRoom); !errors.Is(err, ErrFollowSelf) {
		t.Fatalf("self: %v", err)
	}
}

func TestFollowRemoteRegistersAtOrigin(t *testing.T) {
	f := newFixture()
	got, err := f.svc.Follow(context.Background(), userAlice, mirrorAnn, target)
	if err != nil {
		t.Fatal(err)
	}
	w := f.hooks.hooks[got.WebhookID]
	if w.SourceDomain != "b.example" || *w.SourceRoomID != mirrorAnn+1000 {
		t.Fatalf("webhook source %+v", w)
	}
	if len(f.fed.follows) != 1 || len(f.repo.followers) != 0 {
		t.Fatalf("remote follow kept locally: %+v %+v", f.fed.follows, f.repo.followers)
	}
	// Removing the webhook tells the origin.
	f.svc.Unfollowed(context.Background(), w)
	if len(f.fed.unfollows) != 1 || f.fed.unfollows[0] != w.ID {
		t.Fatalf("unfollow %+v", f.fed.unfollows)
	}
}

func TestPublishPermissionsAndFanOut(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	local, _ := f.svc.Follow(ctx, userAlice, annRoom, target)
	// A follower on another instance.
	_ = f.repo.AddFollower(ctx, &Follower{SourceRoomID: annRoom, Domain: "c.example", WebhookID: 7})
	f.message(1, annRoom, alice, "hello <@5>")
	f.message(2, annRoom, alice, "alice again")
	// Bob may publish his own message, not Alice's.
	f.message(3, annRoom, bob, "bob's")
	if _, err := f.svc.Publish(ctx, userBob, annRoom, 1); err == nil {
		t.Fatal("bob published alice's message")
	} else {
		var pe *webhooks.PermissionError
		if !errors.As(err, &pe) || pe.Permission != "MANAGE_MESSAGES" {
			t.Fatalf("bob: %v", err)
		}
	}
	if _, err := f.svc.Publish(ctx, userBob, annRoom, 3); err != nil {
		t.Fatalf("bob's own: %v", err)
	}
	m, err := f.svc.Publish(ctx, userAlice, annRoom, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.Flags&messages.FlagPublished == 0 {
		t.Fatal("not marked published")
	}
	// Two publications reached the local follower and the remote one.
	if len(f.msgs.created) != 2 {
		t.Fatalf("local copies %d", len(f.msgs.created))
	}
	c := f.msgs.created[1]
	if c.WebhookID != local.WebhookID || c.Content != "flat:hello <@5>" || c.Masquerade.Name != "Space A" || c.Masquerade.WebhookName != "#news" ||
		c.Reference.RoomID != annRoom || c.Reference.MessageID != 1 {
		t.Fatalf("copy %+v", c)
	}
	if d := f.fed.deliveries["c.example"]; len(d) != 2 || d[1].Op != OpCreate || d[1].Webhooks[0] != 7 || d[1].Content != "flat:hello <@5>" {
		t.Fatalf("remote deliveries %+v", d)
	}
	// Publishing again sends nothing more.
	if _, err := f.svc.Publish(ctx, userAlice, annRoom, 1); err != nil {
		t.Fatal(err)
	}
	if len(f.msgs.created) != 2 {
		t.Fatal("published twice")
	}
	// A plain room publishes nothing.
	f.message(4, plainRoom, alice, "x")
	if _, err := f.svc.Publish(ctx, userAlice, plainRoom, 4); !errors.Is(err, ErrNotAnnouncement) {
		t.Fatalf("plain room: %v", err)
	}
}

func TestPublishOnMirrorGoesToOrigin(t *testing.T) {
	f := newFixture()
	f.message(8, mirrorAnn, alice, "remote")
	if _, err := f.svc.Publish(context.Background(), userAlice, mirrorAnn, 8); err != nil {
		t.Fatal(err)
	}
	if len(f.fed.published) != 1 || len(f.msgs.created) != 0 {
		t.Fatalf("mirror publish %+v %d", f.fed.published, len(f.msgs.created))
	}
}

func TestEditAndDeleteReachCopies(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	_, _ = f.svc.Follow(ctx, userAlice, annRoom, target)
	_ = f.repo.AddFollower(ctx, &Follower{SourceRoomID: annRoom, Domain: "c.example", WebhookID: 7})
	f.message(1, annRoom, alice, "v1")
	if _, err := f.svc.Publish(ctx, userAlice, annRoom, 1); err != nil {
		t.Fatal(err)
	}
	room := &rooms.Room{ID: annRoom, SpaceID: ptr(int64(spaceA)), Type: rooms.TypeSpaceText, Name: "news", Announcement: ptrB(true)}
	edited := *f.msgs.msgs[1]
	edited.Plaintext = "v2"
	f.svc.PublishedEdited(ctx, room, &edited)
	if len(f.msgs.updated) != 1 {
		t.Fatalf("updated %+v", f.msgs.updated)
	}
	f.svc.PublishedDeleted(ctx, room, &edited)
	if len(f.msgs.deleted) != 1 || len(f.repo.copies) != 0 {
		t.Fatalf("deleted %+v copies %+v", f.msgs.deleted, f.repo.copies)
	}
	var ops []string
	for _, d := range f.fed.deliveries["c.example"] {
		ops = append(ops, d.Op)
	}
	if want := []string{OpCreate, OpUpdate, OpDelete}; !equal(ops, want) {
		t.Fatalf("remote ops %v", ops)
	}
}

func TestSourceGoneRemovesFollowers(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	got, _ := f.svc.Follow(ctx, userAlice, annRoom, target)
	_ = f.repo.AddFollower(ctx, &Follower{SourceRoomID: annRoom, Domain: "c.example", WebhookID: 7})
	f.svc.AnnouncementChanged(ctx, spaceA, annRoom, false)
	if len(f.hooks.removed) != 1 || f.hooks.removed[0] != got.WebhookID {
		t.Fatalf("removed %+v", f.hooks.removed)
	}
	if d := f.fed.deliveries["c.example"]; len(d) != 1 || d[0].Op != OpGone {
		t.Fatalf("remote %+v", d)
	}
	if len(f.repo.followers[annRoom]) != 0 {
		t.Fatal("followers kept")
	}
}

func TestDeliveredOnlyThroughRealFollowers(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	// A local follower webhook of b.example's room 1012, and one of another room.
	sid, rid, other := int64(4000), int64(1012), int64(1099)
	f.hooks.hooks[600] = &webhooks.Webhook{ID: 600, Type: webhooks.TypeFollower, RoomID: target, SourceSpaceID: &sid, SourceRoomID: &rid, SourceDomain: "b.example"}
	f.hooks.hooks[601] = &webhooks.Webhook{ID: 601, Type: webhooks.TypeFollower, RoomID: target, SourceSpaceID: &sid, SourceRoomID: &other, SourceDomain: "b.example"}
	f.svc.Delivered(ctx, "b.example", &Delivery{Op: OpCreate, SpaceID: sid, RoomID: rid, MessageID: 55, Content: "hi", Webhooks: []int64{600, 601, 602}})
	if len(f.msgs.created) != 1 || f.msgs.created[0].WebhookID != 600 || f.msgs.created[0].Reference.Domain != "b.example" {
		t.Fatalf("copies %+v", f.msgs.created)
	}
	// Another instance cannot use b.example's followers.
	f.svc.Delivered(ctx, "evil.example", &Delivery{Op: OpCreate, RoomID: rid, MessageID: 56, Content: "x", Webhooks: []int64{600}})
	if len(f.msgs.created) != 1 {
		t.Fatal("a foreign instance posted through a follower")
	}
	f.svc.Delivered(ctx, "b.example", &Delivery{Op: OpGone, RoomID: rid, Webhooks: []int64{600, 601}})
	if len(f.hooks.removed) != 1 || f.hooks.removed[0] != 600 {
		t.Fatalf("gone removed %+v", f.hooks.removed)
	}
}

func TestRemoteFollowNeedsAccess(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	if err := f.svc.RemoteFollow(ctx, "c.example", &auth.User{ID: 999}, annRoom, 7); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("stranger: %v", err)
	}
	if err := f.svc.RemoteFollow(ctx, "c.example", userBob, annRoom, 7); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RemoteFollow(ctx, "c.example", userAlice, mirrorAnn, 8); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("a mirror kept a follower: %v", err)
	}
}

func ptr(v int64) *int64 { return &v }
func ptrB(v bool) *bool  { return &v }

func equal(a, b []string) bool {
	sort.Strings(a)
	sort.Strings(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAgeRestrictedRoomIsNotPublished(t *testing.T) {
	f := newFixture()
	f.sp.adult = map[int64]bool{annRoom: true}
	f.message(500, annRoom, alice, "hi")
	if _, err := f.svc.Follow(context.Background(), &auth.User{ID: alice}, annRoom, target); !errors.Is(err, ErrAgeRestricted) {
		t.Errorf("follow: %v", err)
	}
	if _, err := f.svc.Publish(context.Background(), &auth.User{ID: alice}, annRoom, 500); !errors.Is(err, ErrAgeRestricted) {
		t.Errorf("publish: %v", err)
	}
}
