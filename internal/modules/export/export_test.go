package export

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/connections"
	"github.com/StrafeChat/equinox/internal/modules/discover"
	"github.com/StrafeChat/equinox/internal/modules/games"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/oauth"
	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/relationships"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/saved"
	"github.com/StrafeChat/equinox/internal/modules/scheduled"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/sso"
)

// secret is in every column that must never reach an archive.
const secret = "TOPSECRET"

var at = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

type users map[int64]*auth.User

func (f users) GetByID(_ context.Context, uid int64) (*auth.User, error) { return f[uid], nil }
func (f users) GetByIDs(_ context.Context, ids []int64) ([]*auth.User, error) {
	out := make([]*auth.User, len(ids))
	for i, uid := range ids {
		out[i] = f[uid]
	}
	return out, nil
}

type sessions map[int64]auth.Session

func (f sessions) ListByUser(context.Context, int64) (out []auth.Session, _ error) {
	for _, s := range f {
		out = append(out, s)
	}
	return out, nil
}
func (f sessions) GetByUserSession(_ context.Context, _, sid int64) (*auth.Session, error) {
	if s, ok := f[sid]; ok {
		return &s, nil
	}
	return nil, nil
}

type passkeys struct{}

func (passkeys) ListWebAuthnCredentials(context.Context, int64) ([]auth.WebAuthnCredentialRow, error) {
	return []auth.WebAuthnCredentialRow{{CredentialID: secret, Credential: []byte(secret), Name: "Yubikey"}}, nil
}

type relations struct{}

func (relations) GetIncoming(context.Context, int64) ([]relationships.Request, error) {
	return []relationships.Request{{FromUserID: 3, ToUserID: 1, CreatedAt: at}}, nil
}
func (relations) GetOutgoing(context.Context, int64) ([]relationships.Request, error) {
	return nil, nil
}
func (relations) GetNicknames(context.Context, int64, []int64) (map[int64]string, error) {
	return map[int64]string{2: "Bobby"}, nil
}

type roomSource map[int64]*rooms.Room

func (roomSource) ListByUser(context.Context, int64) ([]rooms.RoomRow, error) {
	return []rooms.RoomRow{{RoomID: 10, JoinedAt: at}, {RoomID: 40}}, nil
}
func (roomSource) ListUserThreadIDs(context.Context, int64) ([]int64, error) { return nil, nil }
func (f roomSource) ListBySpace(_ context.Context, sid int64) (out []rooms.RoomBySpaceRow, _ error) {
	for _, r := range f {
		if r.SpaceID != nil && *r.SpaceID == sid {
			out = append(out, rooms.RoomBySpaceRow{SpaceID: sid, RoomID: r.ID})
		}
	}
	return out, nil
}
func (f roomSource) GetByIDs(_ context.Context, ids []int64) ([]*rooms.Room, error) {
	out := make([]*rooms.Room, len(ids))
	for i, rid := range ids {
		out[i] = f[rid]
	}
	return out, nil
}
func (roomSource) GetParticipants(context.Context, int64) ([]int64, error) { return []int64{1, 2}, nil }

type spaceSource struct{ rooms roomSource }

func (spaceSource) AccountEvents(context.Context, int64, []int64) ([]spaces.SpaceEvent, error) {
	return []spaces.SpaceEvent{{ID: 1, SpaceID: 2, CreatorID: 1, Title: "Film night", Mine: &spaces.EventRSVP{Status: spaces.RSVPGoing}},
		{ID: 3, SpaceID: 2, CreatorID: 9, Title: "Someone's party", Description: "not theirs", Mine: &spaces.EventRSVP{Status: spaces.RSVPInterested}}}, nil
}
func (spaceSource) AccountSpaceIDs(context.Context, int64, []int64) ([]int64, error) {
	return []int64{100, 666}, nil // 666 is gone, and still on the account
}
func (f spaceSource) VisibleSpaceRooms(context.Context, int64, int64) ([]*rooms.Room, *spaces.Snapshot, error) {
	return []*rooms.Room{f.rooms[20]}, nil, nil
}
func (spaceSource) SpaceRoles(context.Context, int64) ([]spaces.SpaceRole, error) {
	return []spaces.SpaceRole{{ID: 5, Name: "Gardener"}, {ID: 6, Name: "Not mine"}}, nil
}
func (spaceSource) GetByID(_ context.Context, sid int64) (*spaces.Space, error) {
	if sid == 100 {
		return &spaces.Space{ID: 100, Name: "Garden"}, nil
	}
	return nil, nil
}
func (spaceSource) GetMember(_ context.Context, sid, _ int64) (*spaces.SpaceMember, error) {
	return &spaces.SpaceMember{SpaceID: sid, RoleIDs: []int64{5}, JoinedAt: at}, nil
}

type authored struct {
	earlier map[int64][]messages.Version
	byRoom  map[int64][]messages.Message
	broken  int64
}

func (f authored) Each(_ context.Context, roomID, sender, before int64, fn func(*messages.Message) bool) error {
	if roomID == f.broken {
		return errors.New("no")
	}
	for _, m := range f.byRoom[roomID] {
		if m.SenderID != sender || (before != 0 && m.ID >= before) {
			continue
		}
		if !fn(&m) {
			return nil
		}
	}
	return nil
}

func (f authored) Versions(context.Context, int64, int64) (map[int64][]messages.Version, error) {
	return f.earlier, nil
}

type linked struct{}

func (linked) List(context.Context, int64) ([]connections.Connection, error) {
	return []connections.Connection{{Provider: "github", Name: "alice", Proof: secret}}, nil
}
func (linked) PublicPage(context.Context, int64) (bool, error) { return true, nil }

type apps struct{}

func (apps) ListByOwner(context.Context, int64) ([]applications.Application, error) {
	return []applications.Application{{ID: 70, Name: "Weather", SecretHash: secret, BotUserID: 70}}, nil
}
func (apps) GetByID(context.Context, int64) (*applications.Application, error) {
	return &applications.Application{ID: 71, Name: "Calendar", SecretHash: secret}, nil
}

type grants struct{}

func (grants) ListGrants(context.Context, int64) ([]oauth.Grant, error) {
	return []oauth.Grant{{ApplicationID: 71, Scopes: []string{"identify"}}}, nil
}

type pushes struct{}

func (pushes) ListByUser(context.Context, int64) ([]push.Subscription, error) {
	return []push.Subscription{{SessionID: 9, Endpoint: secret, P256dh: secret, Auth: secret, Kind: "webpush"}}, nil
}

type identities struct{}

func (identities) ListByUser(context.Context, int64) ([]sso.Identity, error) { return nil, nil }

type themeSource struct{}

func (themeSource) List(context.Context, string) ([]discover.Listing, error) {
	return []discover.Listing{{ID: 80, RequestedBy: 1}, {ID: 81, RequestedBy: 2}}, nil
}
func (themeSource) GetTheme(_ context.Context, tid int64) (*discover.Theme, error) {
	return &discover.Theme{ID: tid, AuthorID: 1, Name: "Moss", CSS: ".a{}"}, nil
}

type savedSource struct{}

func (savedSource) List(context.Context, int64) ([]saved.Item, error) {
	return []saved.Item{{MessageID: 1000, RoomID: 20, SavedAt: at}}, nil
}

type scheduledSource struct{}

func (scheduledSource) List(context.Context, int64) ([]scheduled.Item, error) {
	return []scheduled.Item{{ID: 90, RoomID: 20, Content: "later", SendAt: at}, {ID: 91, RoomID: 10, Content: secret, Encrypted: true, SendAt: at}}, nil
}

type played struct{}

func (played) Enabled(context.Context, int64) (bool, error) { return true, nil }
func (played) List(context.Context, int64) ([]games.Played, error) {
	return []games.Played{{Name: "Tetris", StartedAt: at.UnixMilli(), LastPlayedAt: at.UnixMilli()}}, nil
}

type memTickets map[string][]byte

func (m memTickets) Put(_ context.Context, ns, key string, val []byte, _ time.Duration) error {
	m[ns+key] = val
	return nil
}
func (m memTickets) Take(_ context.Context, ns, key string) ([]byte, bool, error) {
	v, ok := m[ns+key]
	delete(m, ns+key)
	return v, ok, nil
}

type world struct {
	*Service
	alice    *auth.User
	sessions sessions
	tickets  memTickets
	notices  []string
	msgs     *authored
}

func ptr[T any](v T) *T { return &v }

func newWorld() *world {
	const store = "https://cdn.test/v1/"
	alice := &auth.User{ID: 1, Username: "alice", Email: "alice@test", PasswordHash: secret, TOTPSecret: secret,
		Relationships: []int64{2}, Avatar: store + "avatars/1/a.png"}
	rs := roomSource{
		10: {ID: 10, Type: rooms.TypePM},
		20: {ID: 20, Type: rooms.TypeSpaceText, SpaceID: ptr(int64(100)), Name: "seeds"},
		21: {ID: 21, Type: rooms.TypeSpaceText, SpaceID: ptr(int64(100)), Name: "moderators"},
		22: {ID: 22, Type: rooms.TypeThread, SpaceID: ptr(int64(100)), ParentID: ptr(int64(20)), Name: "old thread", ThreadArchived: ptr(true)},
		23: {ID: 23, Type: rooms.TypeThread, SpaceID: ptr(int64(100)), ParentID: ptr(int64(20)), Name: "secret thread", ThreadArchived: ptr(true), ThreadPrivate: ptr(true)},
		30: {ID: 30, Type: rooms.TypeRoomSection, SpaceID: ptr(int64(100)), Name: "a section"},
		40: {ID: 40, Type: rooms.TypeSpaceText, SpaceID: ptr(int64(200)), Name: "room of a space alice left"},
	}
	file := messages.Message{ID: 1003, SenderID: 1, Plaintext: "with a file", CreatedAt: at}
	file.SetAttachments([]messages.Attachment{{ID: "500", Filename: "../../etc/passwd", URL: store + "attachments/500"}, {ID: "501", Filename: "far.png", URL: "https://elsewhere.test/v1/x"}})
	gone := messages.Message{ID: 1002, SenderID: 1, Plaintext: "broken file", CreatedAt: at}
	gone.SetAttachments([]messages.Attachment{{ID: "502", Filename: "gone.txt", URL: store + "attachments/missing"}})
	w := &world{alice: alice, tickets: memTickets{}, sessions: sessions{
		7: {UserID: 1, SessionID: 7, TokenHash: secret, ExpiresAt: at.Add(time.Hour), UserAgent: "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0"},
	}, msgs: &authored{byRoom: map[int64][]messages.Message{
		10: {{ID: 901, SenderID: 1, Ciphertext: secret, CreatedAt: at}},
		20: {file, gone, {ID: 1001, SenderID: 2, Plaintext: "not alice's"}, {ID: 1000, SenderID: 1, AttachmentsJSON: gone.AttachmentsJSON, Plaintext: `<b>"hi"</b>`, ReplyToID: ptr(int64(999)), CreatedAt: at}},
		21: {{ID: 1100, SenderID: 1, Plaintext: "before I lost access", CreatedAt: at}},
		22: {{ID: 1200, SenderID: 1, Plaintext: "in a thread", CreatedAt: at}},
		23: {{ID: 1300, SenderID: 1, Plaintext: "removed from it", CreatedAt: at}},
		40: {{ID: 1400, SenderID: 1, Ciphertext: "PLAIN:still mine", CreatedAt: at, UpdatedAt: at.Add(time.Hour)}},
	}, earlier: map[int64][]messages.Version{1400: {{MessageID: 1400, WrittenAt: at, Plaintext: "said before"}, {MessageID: 1400, WrittenAt: at.Add(time.Hour), Plaintext: "still mine"}}}}}
	src := Sources{
		Users: users{1: alice, 2: {ID: 2, Username: "bob", HomeDomain: "b.test", RemoteID: ptr(int64(5))}}, Sessions: w.sessions, Passkeys: passkeys{},
		Relationships: relations{}, Rooms: rs, Spaces: spaceSource{rs}, SpaceRows: spaceSource{rs}, Messages: w.msgs, Connections: linked{},
		Applications: apps{}, ApplicationRows: apps{}, Grants: grants{}, Push: pushes{}, SSO: identities{}, Themes: themeSource{},
		Saved: savedSource{}, Scheduled: scheduledSource{}, Games: played{},
		SpaceLayout: func(context.Context, int64) (any, error) { return nil, nil },
		Holds:       func(url string) bool { return strings.HasPrefix(url, store) },
		Open: func(_ context.Context, url string) (io.ReadCloser, error) {
			if strings.HasSuffix(url, "missing") {
				return nil, errors.New("404")
			}
			return io.NopCloser(strings.NewReader("bytes of " + url)), nil
		},
	}
	w.Service = NewService(src, w.tickets,
		func(_ context.Context, u *auth.User, in auth.StepUpInput) (*auth.User, error) {
			if in.Password != "right" {
				return nil, auth.ErrPasswordRequired
			}
			return u, nil
		},
		func(_ context.Context, _ int64, text string) error { w.notices = append(w.notices, text); return nil })
	w.now = func() time.Time { return at }
	return w
}

func (w *world) archive(t *testing.T, files bool) map[string]string {
	t.Helper()
	var buf bytes.Buffer
	if err := w.Write(context.Background(), &buf, func() error { return nil }, "x.test", w.alice, files); err != nil {
		t.Fatal(err)
	}
	r, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range r.File {
		if strings.Contains(f.Name, "..") && strings.Contains(f.Name, "/../") {
			t.Fatalf("%q leaves the folder it is unpacked in", f.Name)
		}
		if _, dup := out[f.Name]; dup {
			t.Fatalf("%q is in the archive twice", f.Name)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(b)
		if strings.HasSuffix(f.Name, ".json") && !json.Valid(b) {
			t.Fatalf("%s is not JSON:\n%s", f.Name, b)
		}
	}
	return out
}

func TestArchiveHoldsNoSecretsAndOnlyOnesOwnWords(t *testing.T) {
	w := newWorld()
	for name, body := range w.archive(t, true) {
		for _, never := range []string{secret, "not alice's", "moderators", "secret thread", "room of a space alice left"} {
			if strings.Contains(body, never) && !(name == "index.html" || name == "export.json") {
				t.Errorf("%s has %q in it:\n%s", name, never, body)
			}
			if never == secret && strings.Contains(body, never) {
				t.Errorf("%s has a secret in it", name)
			}
		}
	}
}

func TestArchive(t *testing.T) {
	w := newWorld()
	got := w.archive(t, true)
	for name, want := range map[string][]string{
		"export.json":                  {"Reactions you added to messages."},
		"account.json":                 {`"alice@test"`},
		"relationships.json":           {"bob@b.test", "Bobby", "incoming_requests"},
		"spaces.json":                  {"Garden", "Gardener"},
		"themes.json":                  {"Moss"},
		"applications.json":            {"Weather"},
		"authorized_applications.json": {"Calendar"},
		"scheduled_messages.json":      {"later"},
		"events.json":                  {"Film night", "going", "Someone's party", "interested"},
		"security.json":                {"Yubikey", "Firefox/140.0"},
		"activity.json":                {"Tetris"},
		"files/500-.._.._etc_passwd":   {"attachments/500"},
		"files/avatar.png":             {"avatars/1"},
		"index.html":                   {"This export is incomplete", "1 of your files could not be read", "1 of your messages are end-to-end encrypted"},
	} {
		for _, s := range want {
			if !strings.Contains(got[name], s) {
				t.Errorf("%s lacks %q:\n%s", name, s, got[name])
			}
		}
	}
	if strings.Contains(got["themes.json"], `"81"`) {
		t.Error("somebody else's theme is in the archive")
	}
	var m struct {
		Rooms []struct {
			Room      Place        `json:"room"`
			Messages  []messageRow `json:"messages"`
			Encrypted int          `json:"encrypted_messages"`
		} `json:"rooms"`
	}
	if err := json.Unmarshal([]byte(got["messages.json"]), &m); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got["messages.json"], `"earlier_versions":[{"written_at":"`+at.Format(time.RFC3339)+`","text":"said before"}]`) {
		t.Errorf("no earlier version: %s", got["messages.json"])
	}
	if !strings.Contains(got["messages.json"], `"text":"still mine"`) {
		t.Error("an old PLAIN: message is not encrypted, and belongs in the archive")
	}
	seen := map[string]string{}
	for _, r := range m.Rooms {
		seen[r.Room.ID] = r.Room.Name
		if r.Room.ID == "10" && (r.Encrypted != 1 || len(r.Messages) != 0 || r.Room.People[0].Username != "bob@b.test") {
			t.Errorf("the PM: %+v", r)
		}
		if r.Room.ID == "20" {
			if len(r.Messages) != 3 || r.Messages[2].Text != `<b>"hi"</b>` || r.Messages[2].ReplyTo != "999" || r.Messages[0].Files[0].Path == "" || r.Messages[0].Files[1].Path != "" {
				t.Errorf("the room: %+v", r.Messages)
			}
		}
	}
	// What was written where access was lost is still there; the names are not.
	if want := map[string]string{"10": "", "20": "seeds", "21": "", "22": "old thread", "23": "", "40": ""}; len(seen) != len(want) {
		t.Errorf("rooms %v", seen)
	} else {
		for k, v := range want {
			if seen[k] != v {
				t.Errorf("room %s is named %q, want %q", k, seen[k], v)
			}
		}
	}

	bare := w.archive(t, false)
	for name := range bare {
		if strings.HasPrefix(name, "files/") {
			t.Errorf("%s, though files were not asked for", name)
		}
	}
	if !strings.Contains(bare["messages.json"], "far.png") || strings.Contains(bare["index.html"], "incomplete</h2>") {
		t.Error("without files, messages still name them and nothing is missing")
	}

	// An unreadable room costs that room, and says so.
	w.msgs.broken = 20
	if got := w.archive(t, false); !strings.Contains(got["index.html"], "in 1 rooms") || !strings.Contains(got["messages.json"], "in a thread") {
		t.Errorf("%s\n%s", got["index.html"], got["messages.json"])
	}
}

func TestWriteStopsWhenTheReaderIsGone(t *testing.T) {
	w := newWorld()
	gone := errors.New("gone")
	pr, pw := io.Pipe()
	pr.CloseWithError(gone)
	if err := w.Write(context.Background(), pw, func() error { return gone }, "x.test", w.alice, true); !errors.Is(err, gone) {
		t.Fatalf("got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Write(ctx, io.Discard, func() error { return nil }, "x.test", w.alice, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestTicketWorksOnceForASessionStillSignedIn(t *testing.T) {
	ctx, w := context.Background(), newWorld()
	sess := w.sessions[7]
	ask := func() string {
		t.Helper()
		token, exp, err := w.Request(ctx, w.alice, &sess, Input{Password: "right", Files: true})
		if err != nil || !exp.Equal(at.Add(TicketTTL)) {
			t.Fatal(exp, err)
		}
		return token
	}
	if _, _, err := w.Request(ctx, w.alice, &sess, Input{Password: "wrong"}); err == nil || len(w.tickets) != 0 || len(w.notices) != 0 {
		t.Fatalf("a wrong password: %v, %d tickets, %d notices", err, len(w.tickets), len(w.notices))
	}
	token := ask()
	if len(w.notices) != 1 || !strings.Contains(w.notices[0], "Firefox on Linux") {
		t.Fatalf("notices %q", w.notices)
	}
	for k := range w.tickets {
		if strings.Contains(k, token) {
			t.Fatal("the store holds the link itself")
		}
	}
	u, tk, release, err := w.Redeem(ctx, token)
	if err != nil || u.ID != 1 || !tk.Files {
		t.Fatal(u, tk, err)
	}
	release()
	if _, _, _, err := w.Redeem(ctx, token); !errors.Is(err, ErrTicket) {
		t.Fatalf("used twice: %v", err)
	}

	// Signed out since: the link is dead.
	token = ask()
	revoked := sess
	revoked.RevokedAt = at
	w.sessions[7] = revoked
	if _, _, _, err := w.Redeem(ctx, token); !errors.Is(err, ErrTicket) {
		t.Fatalf("after signing out: %v", err)
	}
	w.sessions[7] = sess

	// A full server refuses without using the link up, and refusals give their slot back.
	token = ask()
	for range maxRunning {
		w.slots <- struct{}{}
	}
	if _, _, _, err := w.Redeem(ctx, token); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy: %v", err)
	}
	for range maxRunning {
		<-w.slots
	}
	if _, _, release, err := w.Redeem(ctx, token); err != nil {
		t.Fatal(err)
	} else {
		release()
	}
	if len(w.slots) != 0 {
		t.Fatalf("%d slots leaked", len(w.slots))
	}
}

func TestEncryptedPages(t *testing.T) {
	w := newWorld()
	fill := func(n int, from int64) (list []messages.Message) {
		for i := range n {
			list = append(list, messages.Message{ID: from - int64(i), SenderID: 1, Ciphertext: "c"})
		}
		return list
	}
	w.msgs.byRoom = map[int64][]messages.Message{1: fill(250, 9000), 2: {{ID: 1, SenderID: 1, Plaintext: "plain"}, {ID: 3, SenderID: 2, Ciphertext: "theirs"}}, 3: fill(50, 5000), 4: fill(1, 100)}
	ids, before, seen, pages := []int64{1, 2, 3, 4}, int64(0), map[string]bool{}, 0
	for {
		page, next, err := w.Encrypted(context.Background(), 1, ids, before)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, m := range page {
			if k := m.RoomID + ":" + m.ID; seen[k] {
				t.Fatalf("%s twice", k)
			} else {
				seen[k] = true
			}
		}
		if next == nil {
			break
		}
		for ids[0] != mustParse(t, next.RoomID) {
			ids = ids[1:]
		}
		before = mustParse(t, next.BeforeID)
	}
	if len(seen) != 301 || pages != 4 {
		t.Fatalf("%d messages in %d pages", len(seen), pages)
	}
}

func mustParse(t *testing.T, s string) (n int64) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"1-photo.png": "1-photo.png", "..": "file", "": "file", "a/../b": "a_.._b", "x\u202egnp.exe": "x_gnp.exe", "CON:": "CON_", "trailing. ": "trailing",
	} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := safeName(strings.Repeat("é", 500) + ".png"); len([]rune(got)) != 120 || !strings.HasSuffix(got, ".png") {
		t.Errorf("long name became %q", got)
	}
}

func TestDeviceLabel(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Windows NT 10.0) Chrome/143.0 Safari/537.36 Edg/143.0":               "Edge on Windows",
		"Mozilla/5.0 (Linux; Android 16) Chrome/143.0 Mobile Safari/537.36":                "Chrome on Android",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 19_0 like Mac OS X) Version/19.0 Safari/604.1": "Safari on iPhone",
		"curl/8": "one of your devices",
	} {
		if got := deviceLabel(ua); got != want {
			t.Errorf("deviceLabel(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestArchiveInterruptedUpload(t *testing.T) {
	w := newWorld()
	open := w.src.Open
	w.src.Open = func(ctx context.Context, url string) (io.ReadCloser, error) {
		if url == w.alice.Avatar {
			return io.NopCloser(io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))), nil
		}
		return open(ctx, url)
	}
	got := w.archive(t, true)
	if _, ok := got["files/avatar.png"]; ok {
		t.Error("interrupted download kept under the final name")
	}
	if !strings.Contains(got["export.json"], "files/avatar.png") || !strings.Contains(got["index.html"], "files/avatar.png") {
		t.Error("missing file not identified")
	}
	if got["files/500-.._.._etc_passwd"] == "" {
		t.Error("lost a readable file")
	}
}
