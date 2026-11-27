package webhooks

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// The bridge fixture extends the webhooks one (fixture_test.go): a driving bot 7 with Manage
// Webhooks and Masquerade in every room, another bot 8 with the same (a second driver), a
// moderator 12 with Manage Messages, a member 9 of another instance, and member 13 with Manage
// Roles. @everyone may view, send, react, attach and embed everywhere unless a test says
// otherwise.
const (
	driverBot   = 7
	otherDriver = 8
	remoteUser  = 9
	modMessages = 12
	roleManager = 13
)

const driving = permissions.PermViewRoom | permissions.PermSendMessages | permissions.PermReadMessageHistory |
	permissions.PermManageWebhooks | permissions.PermMasquerade | permissions.PermAttachFiles | permissions.PermEmbedLinks |
	permissions.PermAddReactions

// bridgeSpaces is fakeSpaces with what bridges ask of a space.
type bridgeSpaces struct {
	*fakeSpaces
	everyone map[int64]int64 // room -> @everyone's bits (0: every room)
	closed   map[int64]int   // room -> audience, for rooms not open to everyone
	named    map[string]int64
	emojis   map[int64]int64 // emoji -> its space
}

func (f *bridgeSpaces) EveryoneRoomPermissions(_ context.Context, _, roomID int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.everyone[roomID]; ok {
		return p, nil
	}
	return f.everyone[0], nil
}

func (f *bridgeSpaces) RoomAudience(_ context.Context, _, roomID int64) (bool, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.closed[roomID]; ok {
		return false, n
	}
	return true, 20
}

func (f *bridgeSpaces) MemberNamed(_ context.Context, _ int64, name string) (int64, string, bool) {
	uid, ok := f.named[masquerade.Skeleton(name)]
	return uid, "alice", ok
}

func (f *bridgeSpaces) IsMember(_ context.Context, _, userID int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.perms[userID]
	return ok, nil
}

func (f *bridgeSpaces) SpacePermissionBase(_ context.Context, userID, _ int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	byRoom, ok := f.perms[userID]
	if !ok {
		return 0, spaces.ErrNotMember
	}
	if userID == owner {
		return permissions.AllSpace, nil
	}
	return byRoom[0], nil
}

func (f *bridgeSpaces) ListSpacesForUser(_ context.Context, userID int64) ([]spaces.SpaceMemberRow, error) {
	return []spaces.SpaceMemberRow{{UserID: userID, SpaceID: fxSpace}}, nil
}

func (f *bridgeSpaces) EmojiRefByID(_ context.Context, emojiID int64) (*spaces.SpaceEmojiRef, error) {
	sid, ok := f.emojis[emojiID]
	if !ok {
		return nil, nil
	}
	return &spaces.SpaceEmojiRef{ID: emojiID, SpaceID: sid, Name: "e"}, nil
}

func (f *bridgeSpaces) setPerm(userID, roomID, bits int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.perms[userID] == nil {
		f.perms[userID] = map[int64]int64{}
	}
	f.perms[userID][roomID] = bits
}

type reactRec struct {
	room, msg int64
	puppet    messages.PuppetRef
	emoji     string
	remove    bool
}

type noticeRec struct {
	room    int64
	typ     string
	payload map[string]string
}

// bridgeMsgs is fakeMessages with the bridge side of the messages service.
type bridgeMsgs struct {
	*fakeMessages
	mu      sync.Mutex
	all     map[int64]*messages.Message
	gone    map[int64]bool
	sends   []*messages.BridgeSend
	edits   []*messages.BridgeEdit
	deleted []int64
	reacts  []reactRec
	notices []noticeRec
	feed    messages.BridgeFeed
}

func (f *bridgeMsgs) BridgeRoomOK(_ context.Context, roomID int64) (*rooms.Room, error) {
	room := f.rooms[roomID]
	if room == nil {
		return nil, messages.ErrRoomNotFound
	}
	if room.E2EEOn() {
		return nil, messages.ErrWebhookEncrypted
	}
	if room.SpaceID == nil || room.Type != rooms.TypeSpaceText {
		return nil, messages.ErrBridgeRoom
	}
	return room, nil
}

func (f *bridgeMsgs) UploadBridgeFile(_ context.Context, _, _ int64, in *messages.UploadAttachmentInput) (*messages.Attachment, error) {
	return &messages.Attachment{ID: id.Format(id.Next()), Filename: in.Filename, URL: "https://cdn.test/att/" + in.Filename}, nil
}

// put stores a message as if someone had posted it, and tells the feed.
func (f *bridgeMsgs) put(m *messages.Message) *messages.Message {
	f.mu.Lock()
	if f.all == nil {
		f.all = map[int64]*messages.Message{}
	}
	cp := *m
	f.all[m.ID] = &cp
	f.mu.Unlock()
	return &cp
}

func (f *bridgeMsgs) CreateFromBridge(ctx context.Context, in *messages.BridgeSend) (*messages.Message, error) {
	f.mu.Lock()
	f.sends = append(f.sends, in)
	f.mu.Unlock()
	bid := in.BridgeID
	m := &messages.Message{ID: in.MessageID, RoomID: in.RoomID, SenderID: in.DriverID, WebhookID: &bid, Plaintext: in.Content, ReplyToID: in.ReplyToID}
	q := in.Masquerade
	q.Kind, q.Bridge, q.Puppet = messages.MasqueradeBridge, id.Format(in.BridgeID), id.Format(in.PuppetID)
	m.SetMasquerade(&q)
	stored := f.put(m)
	if f.feed != nil {
		f.feed.MessageCreated(ctx, f.rooms[in.RoomID], stored)
	}
	return stored, nil
}

func (f *bridgeMsgs) live(roomID, msgID int64) *messages.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.all[msgID]
	if m == nil || m.RoomID != roomID || f.gone[msgID] {
		return nil
	}
	cp := *m
	return &cp
}

func (f *bridgeMsgs) GetBridgeMessage(_ context.Context, bridgeID, roomID, msgID int64) (*messages.Message, error) {
	m := f.live(roomID, msgID)
	if m == nil {
		return nil, messages.ErrMessageNotFound
	}
	if m.WebhookID == nil || *m.WebhookID != bridgeID {
		return nil, messages.ErrNotBridgeMessage
	}
	return m, nil
}

func (f *bridgeMsgs) GetRoomMessage(_ context.Context, roomID, msgID int64) (*messages.Message, error) {
	if m := f.live(roomID, msgID); m != nil {
		return m, nil
	}
	return nil, messages.ErrMessageNotFound
}

func (f *bridgeMsgs) EditBridgeMessage(_ context.Context, in *messages.BridgeEdit) (*messages.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits = append(f.edits, in)
	m := f.all[in.MessageID]
	if in.Content != nil {
		m.Plaintext = *in.Content
	}
	cp := *m
	return &cp, nil
}

func (f *bridgeMsgs) DeleteBridgeMessage(_ context.Context, bridgeID, _, roomID, msgID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.all[msgID]
	if m == nil || f.gone[msgID] || m.RoomID != roomID || m.WebhookID == nil || *m.WebhookID != bridgeID {
		return messages.ErrMessageNotFound
	}
	if f.gone == nil {
		f.gone = map[int64]bool{}
	}
	f.gone[msgID] = true
	f.deleted = append(f.deleted, msgID)
	return nil
}

func (f *bridgeMsgs) ReactAsPuppet(_ context.Context, roomID, msgID int64, p messages.PuppetRef, emoji string, remove bool) ([]messages.ReactionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reacts = append(f.reacts, reactRec{room: roomID, msg: msgID, puppet: p, emoji: emoji, remove: remove})
	return []messages.ReactionSummary{{Emoji: emoji, Count: 1}}, nil
}

func (f *bridgeMsgs) PostBridgeNotice(_ context.Context, roomID int64, systemType string, payload map[string]string) (*messages.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notices = append(f.notices, noticeRec{room: roomID, typ: systemType, payload: payload})
	return &messages.Message{ID: id.Next(), RoomID: roomID, SystemType: systemType}, nil
}

func (f *bridgeMsgs) BridgeBacklog(_ context.Context, _, roomID, afterID int64, limit int) ([]messages.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []messages.Message
	for _, m := range f.all {
		if m.RoomID == roomID && m.ID > afterID && !f.gone[m.ID] {
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *bridgeMsgs) MessageState(_ context.Context, roomID, msgID int64) (*messages.Message, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.all[msgID]
	if m == nil || m.RoomID != roomID {
		return nil, false, nil
	}
	cp := *m
	return &cp, f.gone[msgID], nil
}

func (f *bridgeMsgs) MessageJSON(_ context.Context, m *messages.Message, _ []messages.ReactionSummary) map[string]interface{} {
	out := map[string]interface{}{"id": id.Format(m.ID), "plaintext": m.Plaintext, "sender_id": id.Format(m.SenderID)}
	if m.ReplyToID != nil {
		out["referenced_message"] = map[string]interface{}{"id": id.Format(*m.ReplyToID)}
	}
	return out
}

// memBridgeStore is BridgeStore in memory (TTLs are recorded, never counted down).
type memBridgeStore struct {
	repo     *memRepo
	mu       sync.Mutex
	puppets  map[int64]map[string]*Puppet
	byID     map[int64]*Puppet
	blocks   map[int64]map[string]*Block
	claims   map[string]*MapEntry
	byMsg    map[[2]int64][]MapEntry
	byBridge map[int64][]MapEntry
	byAuthor map[[2]int64][]MapEntry
	consent  map[int64]map[int64]string
	modes    map[int64]string
	defaults map[int64]string
	ttls     []time.Duration
	// afterConsentRead, when set, runs once after the next SpaceConsent / UserDefault read
	// (unlocked): a write landing between a cache loader's read and its cache write.
	afterConsentRead func()
}

func (m *memBridgeStore) consentReadHook() {
	if hook := m.afterConsentRead; hook != nil {
		m.afterConsentRead = nil
		hook()
	}
}

func newMemBridgeStore(repo *memRepo) *memBridgeStore {
	return &memBridgeStore{repo: repo, puppets: map[int64]map[string]*Puppet{}, byID: map[int64]*Puppet{}, blocks: map[int64]map[string]*Block{},
		claims: map[string]*MapEntry{}, byMsg: map[[2]int64][]MapEntry{}, byBridge: map[int64][]MapEntry{}, byAuthor: map[[2]int64][]MapEntry{},
		consent: map[int64]map[int64]string{}, modes: map[int64]string{}, defaults: map[int64]string{}}
}

func claimKey(bridgeID int64, ext string, part int) string {
	return id.Format(bridgeID) + "|" + ext + "|" + id.Format(int64(part))
}

func (m *memBridgeStore) ListByApplication(_ context.Context, appID int64) ([]int64, error) {
	var out []int64
	for _, w := range m.repo.filter(func(w Webhook) bool { return w.ApplicationID != nil && *w.ApplicationID == appID }) {
		out = append(out, w.ID)
	}
	return out, nil
}

func (m *memBridgeStore) BridgeIDsBySpace(_ context.Context, spaceID int64) ([]int64, error) {
	var out []int64
	for _, w := range m.repo.filter(func(w Webhook) bool { return w.SpaceID == spaceID && w.Type == TypeBridge }) {
		out = append(out, w.ID)
	}
	return out, nil
}

func (m *memBridgeStore) GetPuppet(_ context.Context, bridgeID int64, ext string) (*Puppet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.puppets[bridgeID][ext]; p != nil {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

func (m *memBridgeStore) GetPuppetByID(_ context.Context, pid int64) (*Puppet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.byID[pid]; p != nil {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

func (m *memBridgeStore) PutPuppet(_ context.Context, p *Puppet, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.puppets[p.BridgeID] == nil {
		m.puppets[p.BridgeID] = map[string]*Puppet{}
	}
	cp := *p
	m.puppets[p.BridgeID][p.ExternalUserID] = &cp
	m.byID[p.PuppetID] = &cp
	m.ttls = append(m.ttls, ttl)
	return nil
}

func (m *memBridgeStore) DeletePuppet(_ context.Context, p *Puppet) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.puppets[p.BridgeID], p.ExternalUserID)
	delete(m.byID, p.PuppetID)
	return nil
}

func (m *memBridgeStore) DeletePuppets(_ context.Context, bridgeID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.puppets[bridgeID] {
		delete(m.byID, p.PuppetID)
	}
	delete(m.puppets, bridgeID)
	return nil
}

func (m *memBridgeStore) GetBlock(_ context.Context, bridgeID int64, ext string) (*Block, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b := m.blocks[bridgeID][ext]; b != nil {
		cp := *b
		return &cp, nil
	}
	return nil, nil
}

func (m *memBridgeStore) PutBlock(_ context.Context, b *Block) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks[b.BridgeID] == nil {
		m.blocks[b.BridgeID] = map[string]*Block{}
	}
	cp := *b
	m.blocks[b.BridgeID][b.ExternalUserID] = &cp
	return nil
}

func (m *memBridgeStore) DeleteBlock(_ context.Context, bridgeID int64, ext string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.blocks[bridgeID], ext)
	return nil
}

func (m *memBridgeStore) ListBlocks(_ context.Context, bridgeID int64, _ int) ([]Block, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Block
	for _, b := range m.blocks[bridgeID] {
		out = append(out, *b)
	}
	return out, nil
}

func (m *memBridgeStore) DeleteBlocks(_ context.Context, bridgeID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.blocks, bridgeID)
	return nil
}

func (m *memBridgeStore) ClaimMap(_ context.Context, e *MapEntry, ttl time.Duration) (*MapEntry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := claimKey(e.BridgeID, e.ExternalMessageID, e.Part)
	if cur := m.claims[k]; cur != nil {
		cp := *cur
		return &cp, false, nil
	}
	cp := *e
	m.claims[k] = &cp
	m.ttls = append(m.ttls, ttl)
	return nil, true, nil
}

func (m *memBridgeStore) IndexMap(_ context.Context, e *MapEntry, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byMsg[[2]int64{e.RoomID, e.MessageID}] = append(m.byMsg[[2]int64{e.RoomID, e.MessageID}], *e)
	m.byBridge[e.BridgeID] = append(m.byBridge[e.BridgeID], *e)
	if e.Direction == DirectionOutbound && e.UserID != 0 {
		k := [2]int64{e.BridgeID, e.UserID}
		m.byAuthor[k] = append(m.byAuthor[k], *e)
	}
	return nil
}

func (m *memBridgeStore) ReleaseMap(_ context.Context, bridgeID int64, ext string, part int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.claims, claimKey(bridgeID, ext, part))
	return nil
}

func (m *memBridgeStore) LookupExternal(_ context.Context, bridgeID int64, ext string) ([]MapEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MapEntry
	for _, e := range m.claims {
		if e.BridgeID == bridgeID && e.ExternalMessageID == ext {
			out = append(out, *e)
		}
	}
	return out, nil
}

func (m *memBridgeStore) LookupMessage(_ context.Context, roomID, msgID int64) ([]MapEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MapEntry(nil), m.byMsg[[2]int64{roomID, msgID}]...), nil
}

func (m *memBridgeStore) ListAuthorCopies(_ context.Context, bridgeID, userID int64) ([]MapEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MapEntry(nil), m.byAuthor[[2]int64{bridgeID, userID}]...), nil
}

func (m *memBridgeStore) ListOutbound(_ context.Context, bridgeID int64) ([]MapEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MapEntry
	for _, e := range m.byBridge[bridgeID] {
		if e.Direction == DirectionOutbound {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *memBridgeStore) DeletePuppetMap(_ context.Context, bridgeID, puppetID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.claims {
		if e.BridgeID == bridgeID && e.PuppetID == puppetID && e.Direction == DirectionInbound {
			delete(m.claims, k)
		}
	}
	return nil
}

func (m *memBridgeStore) DeleteBridgeMap(_ context.Context, bridgeID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.claims {
		if e.BridgeID == bridgeID {
			delete(m.claims, k)
		}
	}
	delete(m.byBridge, bridgeID)
	return nil
}

func (m *memBridgeStore) SpaceConsent(_ context.Context, spaceID int64) (map[int64]string, error) {
	m.mu.Lock()
	out := map[int64]string{}
	for k, v := range m.consent[spaceID] {
		out[k] = v
	}
	m.mu.Unlock()
	m.consentReadHook()
	return out, nil
}

func (m *memBridgeStore) SetSpaceConsent(_ context.Context, spaceID, userID int64, state string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.consent[spaceID] == nil {
		m.consent[spaceID] = map[int64]string{}
	}
	if state == "" {
		delete(m.consent[spaceID], userID)
	} else {
		m.consent[spaceID][userID] = state
	}
	return nil
}

func (m *memBridgeStore) SpaceMode(_ context.Context, spaceID int64) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.modes[spaceID], nil
}

func (m *memBridgeStore) SetSpaceMode(_ context.Context, spaceID int64, mode string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.modes[spaceID] = mode
	return nil
}

func (m *memBridgeStore) UserDefault(_ context.Context, userID int64) (string, error) {
	m.mu.Lock()
	v := m.defaults[userID]
	m.mu.Unlock()
	m.consentReadHook()
	return v, nil
}

func (m *memBridgeStore) SetUserDefault(_ context.Context, userID int64, v string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaults[userID] = v
	return nil
}

type bworld struct {
	*world
	bsp   *bridgeSpaces
	bm    *bridgeMsgs
	store *memBridgeStore
	rdb   *redis.Client
}

func newBridgeWorld(t *testing.T) *bworld {
	t.Helper()
	w := newWorld(t)
	rdb, mem := redistest.New()
	w.redis = mem
	bsp := &bridgeSpaces{
		fakeSpaces: w.spaces,
		everyone: map[int64]int64{0: permissions.PermViewRoom | permissions.PermSendMessages | permissions.PermReadMessageHistory |
			permissions.PermAddReactions | permissions.PermAttachFiles | permissions.PermEmbedLinks},
		closed: map[int64]int{},
		named:  map[string]int64{},
		emojis: map[int64]int64{900: fxSpace, 901: fxOther},
	}
	bsp.perms[driverBot] = map[int64]int64{0: driving}
	bsp.perms[otherDriver] = map[int64]int64{0: driving}
	bsp.perms[remoteUser] = map[int64]int64{0: view}
	bsp.perms[modMessages] = map[int64]int64{0: view | permissions.PermManageMessages}
	bsp.perms[roleManager] = map[int64]int64{0: view | permissions.PermManageWebhooks | permissions.PermManageRoles}
	rid := int64(77)
	w.users[driverBot] = &auth.User{ID: driverBot, Username: "strife", DisplayName: "Strife", Bot: true}
	w.users[otherDriver] = &auth.User{ID: otherDriver, Username: "matrixbot", Bot: true}
	w.users[remoteUser] = &auth.User{ID: remoteUser, Username: "far", HomeDomain: "b.test", RemoteID: &rid}
	w.users[modMessages] = &auth.User{ID: modMessages, Username: "moddy"}
	w.users[roleManager] = &auth.User{ID: roleManager, Username: "roles"}
	bm := &bridgeMsgs{fakeMessages: w.msgs, all: map[int64]*messages.Message{}, gone: map[int64]bool{}}
	store := newMemBridgeStore(w.repo)
	w.svc = NewService(w.repo, w.rooms, bsp, bm, w.users, rdb, &config.Config{})
	w.svc.SetAvatarStore(w.avatars)
	w.svc.SetBridgeStore(store)
	w.svc.publish = func(_ context.Context, _, roomID int64) { w.updates = append(w.updates, roomID) }
	w.svc.runLater = func(fn func(context.Context)) { fn(context.Background()) }
	bm.feed = w.svc
	return &bworld{world: w, bsp: bsp, bm: bm, store: store, rdb: rdb}
}

// bridge makes a bridge as the driving bot in roomA, failing the test on an error.
func (w *bworld) bridge(t *testing.T, settings *SettingsPatch) *Webhook {
	t.Helper()
	b, err := w.svc.CreateBridge(context.Background(), w.user(driverBot), roomA, CreateBridgeInput{
		Platform: "discord", Name: "Discord #general", Remote: &Remote{Name: "Example #general", URL: "https://discord.com/channels/1/2"},
		Settings: settings,
	})
	if err != nil {
		t.Fatalf("create bridge: %v", err)
	}
	return b
}

// send posts as an external user, failing the test on an error.
func (w *bworld) send(t *testing.T, b *Webhook, extUser, name, extMsg, content string) *BridgeSendResult {
	t.Helper()
	res, err := w.svc.Send(context.Background(), w.user(driverBot), b.ID, BridgeSendInput{
		ExternalUser: ExternalUser{ID: extUser, Name: name}, ExternalMessageID: extMsg, Content: content,
	})
	if err != nil {
		t.Fatalf("send %s: %v", extMsg, err)
	}
	return res
}

// say posts an ordinary message by userID in roomID and tells the feed, as the messages
// service does.
func (w *bworld) say(userID, roomID int64, text string) *messages.Message {
	m := w.bm.put(&messages.Message{ID: id.Next(), RoomID: roomID, SenderID: userID, Plaintext: text})
	w.svc.MessageCreated(context.Background(), w.rooms[roomID], m)
	return m
}

// driverEvents is every event of a type that went to a user's own channel.
func (w *bworld) userEvents(userID int64, typ string) []redistest.Event {
	var out []redistest.Event
	for _, e := range w.redis.Published() {
		if e.Type == typ && e.UserID == id.Format(userID) {
			out = append(out, e)
		}
	}
	return out
}

// roomEvents is every event of a type that went to a room's channel.
func (w *bworld) roomEvents(roomID int64, typ string) []redistest.Event {
	var out []redistest.Event
	for _, e := range w.redis.Published() {
		if e.Type == typ && e.UserID == "" && e.SpaceID == id.Format(roomID) {
			out = append(out, e)
		}
	}
	return out
}
