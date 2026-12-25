package webhooks

import (
	"context"
	"io"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// The fixture: space 10 with text rooms 100 and 101, voice room 102, an encrypted room 103,
// a thread 104 of room 100 and a thread 105 of room 101; a PM 200; space 11's room 110.
//
// People: owner 1 (every bit), manager 2 (Manage Webhooks in room 100 only), viewer 3 (can
// view, nothing else), stranger 4 (not a member), mod 5 (Manage Webhooks + Mention Everyone
// everywhere), bot 6 (no permissions at all).
const (
	fxSpace   = 10
	fxOther   = 11
	roomA     = 100
	roomB     = 101
	roomVoice = 102
	roomE2EE  = 103
	threadA   = 104
	threadB   = 105
	roomPM    = 200
	roomOther = 110

	owner    = 1
	manager  = 2
	viewer   = 3
	stranger = 4
	mod      = 5
	botUser  = 6
)

type memRepo struct {
	writeMu sync.Mutex
	mu      sync.Mutex
	rows    map[int64]Webhook
	// beforeUpdate, when set, runs once at the start of the next Update (unlocked): a test's
	// way to land a concurrent write between a request's read and its write.
	beforeUpdate func()
	// afterList, when set, runs once after the next ListByRoom read (unlocked).
	afterList func()
}

func (r *memRepo) WithWebhookWrite(ctx context.Context, spaceID int64, write func(context.Context, []webhookSlot) error) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	list, err := r.ListBySpace(ctx, spaceID)
	if err != nil {
		return err
	}
	var slots []webhookSlot
	for _, wh := range list {
		slots = append(slots, webhookSlot{wh.ID, wh.RoomID, wh.Type})
	}
	return write(ctx, slots)
}

func (r *memRepo) Create(_ context.Context, w *Webhook) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[w.ID] = *w
	return nil
}

func (r *memRepo) Get(_ context.Context, id int64) (*Webhook, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.rows[id]
	if !ok {
		return nil, nil
	}
	return &w, nil
}

func (r *memRepo) filter(keep func(Webhook) bool) []Webhook {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Webhook
	for _, w := range r.rows {
		if keep(w) {
			out = append(out, w)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *memRepo) ListByRoom(_ context.Context, roomID int64) ([]Webhook, error) {
	out := r.filter(func(w Webhook) bool { return w.RoomID == roomID })
	if hook := r.afterList; hook != nil {
		r.afterList = nil
		hook()
	}
	return out, nil
}

func (r *memRepo) ListBySpace(_ context.Context, spaceID int64) ([]Webhook, error) {
	return r.filter(func(w Webhook) bool { return w.SpaceID == spaceID }), nil
}

func (r *memRepo) ListByApplication(_ context.Context, appID int64) ([]int64, error) {
	var out []int64
	for _, w := range r.filter(func(w Webhook) bool { return w.ApplicationID != nil && *w.ApplicationID == appID }) {
		out = append(out, w.ID)
	}
	return out, nil
}

func (r *memRepo) CountByRoom(ctx context.Context, roomID int64) (int, error) {
	l, _ := r.ListByRoom(ctx, roomID)
	return len(l), nil
}

func (r *memRepo) CountBySpace(ctx context.Context, spaceID int64) (int, error) {
	l, _ := r.ListBySpace(ctx, spaceID)
	return len(l), nil
}

func (r *memRepo) Update(_ context.Context, w *Webhook, cols ...string) error {
	if hook := r.beforeUpdate; hook != nil {
		r.beforeUpdate = nil
		hook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.rows[w.ID]
	for _, col := range cols {
		switch col {
		case ColName:
			cur.Name = w.Name
		case ColAvatar:
			cur.Avatar = w.Avatar
		case ColMassMentions:
			cur.MassMentions = w.MassMentions
		case ColTokenHash:
			cur.TokenHash = w.TokenHash
		case ColRemote:
			cur.Remote = w.Remote
		case ColSettings:
			cur.Settings = w.Settings
		case ColState:
			cur.State, cur.StateReason = w.State, w.StateReason
		}
	}
	cur.UpdatedAt = w.UpdatedAt
	r.rows[w.ID] = cur
	return nil
}

func (r *memRepo) Move(ctx context.Context, w *Webhook, _ int64, cols ...string) error {
	if err := r.Update(ctx, w, cols...); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.rows[w.ID]
	cur.RoomID = w.RoomID
	r.rows[w.ID] = cur
	return nil
}

func (r *memRepo) Delete(_ context.Context, w *Webhook) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, w.ID)
	return nil
}

func (r *memRepo) TouchLastUsed(_ context.Context, id int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.rows[id]; ok {
		cur.LastUsedAt = &at
		r.rows[id] = cur
	}
	return nil
}

type memRooms map[int64]*rooms.Room

func (m memRooms) GetByID(_ context.Context, id int64) (*rooms.Room, error) { return m[id], nil }

func ptr[T any](v T) *T { return &v }

func fixtureRooms() memRooms {
	sp, other := int64(fxSpace), int64(fxOther)
	return memRooms{
		roomA:     {ID: roomA, Type: rooms.TypeSpaceText, SpaceID: &sp, Name: "general"},
		roomB:     {ID: roomB, Type: rooms.TypeSpaceText, SpaceID: &sp, Name: "builds"},
		roomVoice: {ID: roomVoice, Type: rooms.TypeSpaceVoice, SpaceID: &sp, Name: "voice"},
		roomE2EE:  {ID: roomE2EE, Type: rooms.TypeSpaceText, SpaceID: &sp, Name: "secret", E2EEEnabled: ptr(true)},
		threadA:   {ID: threadA, Type: rooms.TypeThread, SpaceID: &sp, ParentID: ptr(int64(roomA))},
		threadB:   {ID: threadB, Type: rooms.TypeThread, SpaceID: &sp, ParentID: ptr(int64(roomB))},
		roomPM:    {ID: roomPM, Type: rooms.TypePM},
		roomOther: {ID: roomOther, Type: rooms.TypeSpaceText, SpaceID: &other},
	}
}

type audit struct {
	actor   int64
	action  string
	target  string
	changes map[string]spaces.AuditChange
	reason  string
}

type fakeSpaces struct {
	mu     sync.Mutex
	perms  map[int64]map[int64]int64 // user -> room -> bits (room 0: every room)
	audits []audit
	names  spaces.MasqueradeNames
}

func (f *fakeSpaces) EffectiveChannelPermissions(_ context.Context, userID, _, roomID int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	byRoom, ok := f.perms[userID]
	if !ok {
		return 0, spaces.ErrNotMember
	}
	if p, ok := byRoom[roomID]; ok {
		return p, nil
	}
	return byRoom[0], nil
}

func (f *fakeSpaces) RecordAudit(_ context.Context, _, actorID int64, action, targetID string, changes map[string]spaces.AuditChange, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, audit{actor: actorID, action: action, target: targetID, changes: changes, reason: reason})
}

func (f *fakeSpaces) SpaceMasqueradeNames(context.Context, int64) (*spaces.MasqueradeNames, error) {
	return &f.names, nil
}

func (f *fakeSpaces) last() audit {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.audits) == 0 {
		return audit{}
	}
	return f.audits[len(f.audits)-1]
}

// fakeMessages is the messages service as the webhooks module reaches it: the room rule of
// messages.WebhookRoomOK over the fixture's rooms, and a record of what was sent.
type fakeMessages struct {
	rooms   memRooms
	mu      sync.Mutex
	sent    []*messages.WebhookSend
	uploads []string // filenames
	edits   []*messages.WebhookEdit
	deleted []int64
	stored  map[int64]*messages.Message
}

func (f *fakeMessages) WebhookRoomOK(_ context.Context, roomID int64) (*rooms.Room, error) {
	room := f.rooms[roomID]
	if room == nil {
		return nil, messages.ErrRoomNotFound
	}
	if !messages.WebhookRoom(room) {
		return nil, messages.ErrWebhookRoom
	}
	if room.E2EEOn() {
		return nil, messages.ErrWebhookEncrypted
	}
	return room, nil
}

func (f *fakeMessages) UploadWebhookFile(_ context.Context, _, _ int64, in *messages.UploadAttachmentInput) (*messages.Attachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(in.Body)
	f.uploads = append(f.uploads, in.Filename+":"+string(b))
	return &messages.Attachment{ID: id.Format(id.Next()), Filename: in.Filename}, nil
}

func (f *fakeMessages) CreateFromWebhook(_ context.Context, in *messages.WebhookSend) (*messages.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, in)
	wid := in.WebhookID
	m := &messages.Message{ID: id.Next(), RoomID: in.RoomID, SenderID: wid, WebhookID: &wid, Plaintext: in.Content}
	q := in.Masquerade
	q.Kind = messages.MasqueradeWebhook
	m.SetMasquerade(&q)
	if f.stored == nil {
		f.stored = map[int64]*messages.Message{}
	}
	f.stored[m.ID] = m
	return m, nil
}

func (f *fakeMessages) GetWebhookMessage(_ context.Context, webhookID, roomID, msgID int64) (*messages.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.stored[msgID]
	if m == nil || *m.WebhookID != webhookID || m.RoomID != roomID {
		return nil, messages.ErrMessageNotFound
	}
	return m, nil
}

func (f *fakeMessages) EditWebhookMessage(_ context.Context, in *messages.WebhookEdit) (*messages.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits = append(f.edits, in)
	m := f.stored[in.MessageID]
	if in.Content != nil {
		m.Plaintext = *in.Content
	}
	return m, nil
}

func (f *fakeMessages) DeleteWebhookMessage(_ context.Context, webhookID, roomID, msgID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.stored[msgID]; m == nil || *m.WebhookID != webhookID || m.RoomID != roomID {
		return messages.ErrMessageNotFound
	}
	f.deleted = append(f.deleted, msgID)
	delete(f.stored, msgID)
	return nil
}

type memUsers map[int64]*auth.User

func (m memUsers) GetByID(_ context.Context, id int64) (*auth.User, error) { return m[id], nil }

type memAvatars struct {
	mu      sync.Mutex
	put     []string
	deleted []string
}

func (m *memAvatars) Configured() bool { return true }
func (m *memAvatars) MaxBytes() int    { return 1 << 20 }
func (m *memAvatars) Put(_ context.Context, key string, _ []byte, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.put = append(m.put, key)
	return "https://cdn.test/v1/" + key, nil
}
func (m *memAvatars) Delete(_ context.Context, url string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleted = append(m.deleted, url)
}

type world struct {
	svc     *Service
	repo    *memRepo
	rooms   memRooms
	spaces  *fakeSpaces
	msgs    *fakeMessages
	users   memUsers
	avatars *memAvatars
	redis   *redistest.Redis
	updates []int64 // rooms WEBHOOKS_UPDATE went to
}

const view = permissions.PermViewRoom | permissions.PermSendMessages | permissions.PermReadMessageHistory

func newWorld(t *testing.T) *world {
	t.Helper()
	rdb, mem := redistest.New()
	w := &world{
		repo:  &memRepo{rows: map[int64]Webhook{}},
		rooms: fixtureRooms(),
		spaces: &fakeSpaces{perms: map[int64]map[int64]int64{
			owner:   {0: permissions.AllRoom},
			manager: {0: view, roomA: view | permissions.PermManageWebhooks},
			viewer:  {0: view},
			mod:     {0: view | permissions.PermManageWebhooks | permissions.PermMentionEveryone},
			botUser: {0: 0},
		}, names: spaces.MasqueradeNames{Staff: []string{"Sam"}, Roles: []string{"Moderators"}}},
		users: memUsers{
			owner:    {ID: owner, Username: "owner"},
			manager:  {ID: manager, Username: "manager"},
			viewer:   {ID: viewer, Username: "viewer"},
			stranger: {ID: stranger, Username: "stranger"},
			mod:      {ID: mod, Username: "mod"},
			botUser:  {ID: botUser, Username: "ci-bot", Bot: true},
		},
		avatars: &memAvatars{},
		redis:   mem,
	}
	w.msgs = &fakeMessages{rooms: w.rooms}
	w.svc = NewService(w.repo, w.rooms, w.spaces, w.msgs, w.users, rdb, &config.Config{})
	w.svc.SetAvatarStore(w.avatars)
	w.svc.publish = func(_ context.Context, _, roomID int64) { w.updates = append(w.updates, roomID) }
	return w
}

func (w *world) user(uid int64) *auth.User { return w.users[uid] }

// create makes a webhook as uid in roomID, failing the test on an error.
func (w *world) create(t *testing.T, uid, roomID int64, name string) *Created {
	t.Helper()
	c, err := w.svc.Create(context.Background(), w.user(uid), roomID, CreateInput{Name: name})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return c
}
