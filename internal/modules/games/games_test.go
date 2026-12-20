package games

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type fakeSearch struct {
	calls   int
	results map[string][]igdbGame
	err     error
}

func (f *fakeSearch) search(_ context.Context, name string) ([]igdbGame, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.results[name], nil
}

type fakeSigner struct{}

func (fakeSigner) ProxyURL(src string) string {
	return "https://chat.example/media/v1/external/sig/" + src
}

func TestMatchKeyAndPick(t *testing.T) {
	if matchKey("Counter-Strike 2™") != matchKey("counter strike 2") {
		t.Fatal("punctuation and case should not matter")
	}
	cands := []igdbGame{
		{ID: 1, Name: "Minecraft: Story Mode"},
		{ID: 2, Name: "Minecraft"},
	}
	if g := pick(cands, "MINECRAFT"); g == nil || g.ID != 2 {
		t.Fatalf("pick = %+v, want the exact game", g)
	}
	if g := pick(cands, "Minecraft Dungeons"); g != nil {
		t.Fatalf("a near name must not match: %+v", g)
	}
	alt := []igdbGame{{ID: 3, Name: "The Legend of Zelda: Breath of the Wild", AlternativeNames: []struct {
		Name string `json:"name"`
	}{{Name: "BotW"}}}}
	if g := pick(alt, "botw"); g == nil || g.ID != 3 {
		t.Fatal("an alternative name should match")
	}
	if pick(cands, "!!!") != nil {
		t.Fatal("a name with no letters matches nothing")
	}
}

func TestApicalypseStringDropsQuotes(t *testing.T) {
	got := apicalypseString(`Bad"; fields *; \x` + "\n")
	if strings.Count(got, `"`) != 2 || strings.Contains(got, `\`) || strings.Contains(got, "\n") {
		t.Fatalf("unsafe search string %q", got)
	}
}

func TestCleanText(t *testing.T) {
	if got := cleanText("a\u202Eb\tc", 50, false); got != "ab c" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("word ", 200)
	got := cleanText(long, 30, true)
	if len([]rune(got)) > 31 || !strings.HasSuffix(got, "…") {
		t.Fatalf("not cut: %q", got)
	}
	if got := cleanText("line one\r\nline two", 50, true); got != "line one\nline two" {
		t.Fatalf("multiline lost: %q", got)
	}
}

func TestToCachedBounds(t *testing.T) {
	g := &igdbGame{ID: 9, Name: "Game", URL: "https://evil.example/x", FirstReleaseDate: 1262304000}
	g.Cover = &struct {
		ImageID string `json:"image_id"`
	}{ImageID: "../x"}
	for i := 0; i < 10; i++ {
		g.Genres = append(g.Genres, struct {
			Name string `json:"name"`
		}{Name: "Genre" + string(rune('A'+i))})
	}
	c := toCached(g)
	if c.URL != "" || c.CoverID != "" {
		t.Fatalf("foreign URL or odd image id kept: %+v", c)
	}
	if c.ReleaseYear != 2010 || len(c.Genres) != maxGenres {
		t.Fatalf("year %d genres %v", c.ReleaseYear, c.Genres)
	}
}

func newTestLookup(f searcher) *Lookup {
	return &Lookup{search: f, images: fakeSigner{}, prefix: "t:"}
}

func TestFindCachesHitsAndMisses(t *testing.T) {
	f := &fakeSearch{results: map[string][]igdbGame{
		"Minecraft": {{ID: 2, Name: "Minecraft", Cover: &struct {
			ImageID string `json:"image_id"`
		}{ImageID: "co49x5"}}},
	}}
	l := newTestLookup(f)
	ctx := context.Background()
	got, err := l.Find(ctx, []string{"Minecraft", "Not A Real Game", "Minecraft"})
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 2 {
		t.Fatalf("calls = %d, want 2 (duplicates asked once)", f.calls)
	}
	d := got["Minecraft"]
	if d == nil || d.IGDBID != 2 || !strings.Contains(d.Cover, "images.igdb.com") || !strings.HasPrefix(d.Cover, "https://chat.example/") {
		t.Fatalf("details %+v", d)
	}
	if v, ok := got["Not A Real Game"]; !ok || v != nil {
		t.Fatalf("an unknown game is answered null, got %v %v", v, ok)
	}
	// Both now cached, including the miss; another spelling of the same game hits too.
	if _, err := l.Find(ctx, []string{"MINECRAFT", "Not A Real Game"}); err != nil {
		t.Fatal(err)
	}
	if f.calls != 2 {
		t.Fatalf("cached names were asked again: %d calls", f.calls)
	}
}

func TestFindUpstreamFailureNotCached(t *testing.T) {
	f := &fakeSearch{err: ErrUpstream}
	l := newTestLookup(f)
	if _, err := l.Find(context.Background(), []string{"Game"}); !errors.Is(err, ErrUpstream) {
		t.Fatalf("err = %v", err)
	}
	f.err = nil
	f.results = map[string][]igdbGame{"Game": {{ID: 1, Name: "Game"}}}
	got, err := l.Find(context.Background(), []string{"Game"})
	if err != nil || got["Game"] == nil {
		t.Fatalf("a failure must not be cached as a miss: %v %v", got, err)
	}
}

func TestFindCapsMisses(t *testing.T) {
	f := &fakeSearch{results: map[string][]igdbGame{}}
	l := newTestLookup(f)
	names := []string{}
	for i := 0; i < MaxLookupNames; i++ {
		names = append(names, "Game "+string(rune('A'+i)))
	}
	got, _ := l.Find(context.Background(), names)
	if f.calls != maxMissesPerLookup || len(got) != maxMissesPerLookup {
		t.Fatalf("calls %d answered %d, want %d", f.calls, len(got), maxMissesPerLookup)
	}
}

func TestDisabledLookup(t *testing.T) {
	var l *Lookup
	if l.Enabled() {
		t.Fatal("nil lookup enabled")
	}
	if _, err := (&Lookup{}).Find(context.Background(), []string{"x"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatal(err)
	}
}

func TestIGDBClientTokenInBodyAndRetryOn401(t *testing.T) {
	var tokens, searches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.URL.RawQuery != "" {
				t.Errorf("credentials in the URL: %q", r.URL.RawQuery)
			}
			_ = r.ParseForm()
			if r.PostForm.Get("client_secret") != "shh" || r.PostForm.Get("grant_type") != "client_credentials" {
				t.Errorf("form %v", r.PostForm)
			}
			n := tokens.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok" + string(rune('0'+n)), "expires_in": 3600})
		case "/games":
			n := searches.Add(1)
			if r.Header.Get("Client-ID") != "cid" {
				t.Errorf("client id header %q", r.Header.Get("Client-ID"))
			}
			if n == 1 {
				if r.Header.Get("Authorization") != "Bearer tok1" {
					t.Errorf("auth %q", r.Header.Get("Authorization"))
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			body, _ := io.ReadAll(r.Body)
			if !strings.HasPrefix(string(body), `search "Hades";`) {
				t.Errorf("body %q", body)
			}
			_, _ = w.Write([]byte(`[{"id":7,"name":"Hades"}]`))
		}
	}))
	defer srv.Close()
	c := newIGDBClient("cid", "shh")
	c.tokenURL, c.gamesURL = srv.URL+"/token", srv.URL+"/games"
	got, err := c.search(context.Background(), "Hades")
	if err != nil || len(got) != 1 || got[0].ID != 7 {
		t.Fatalf("got %v %v", got, err)
	}
	if tokens.Load() != 2 {
		t.Fatalf("a 401 should fetch a new token once, tokens = %d", tokens.Load())
	}
}

// ---- recent activity -------------------------------------------------------------------

type users map[int64]*auth.User

func (u users) GetByID(_ context.Context, id int64) (*auth.User, error) { return u[id], nil }

func play(name string, started int64) auth.Activity {
	return auth.Activity{Type: auth.ActivityTypePlaying, Name: name, StartedAt: started}
}

func TestRecordRules(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	us := users{
		1: {ID: 1, Presence: auth.UserPresence{Status: "online"}},
		2: {ID: 2, Presence: auth.UserPresence{Status: "invisible"}},
		3: {ID: 3, Bot: true},
	}
	h := NewHistory(st, us, nil, nil, "")
	now := time.UnixMilli(1_700_000_000_000)
	h.now = func() time.Time { return now }

	h.Record(ctx, 1, play("Hades", now.UnixMilli()-1000), true)
	if l, _ := st.List(ctx, 1); len(l) != 0 {
		t.Fatal("recorded while recent activity is off")
	}
	for _, uid := range []int64{1, 2, 3} {
		_ = st.SetEnabled(ctx, uid, true)
		h.Record(ctx, uid, play("Hades", now.UnixMilli()-1000), true)
	}
	if l, _ := st.List(ctx, 1); len(l) != 1 || l[0].LastPlayedAt != now.UnixMilli() || l[0].StartedAt != now.UnixMilli()-1000 {
		t.Fatalf("list %+v", l)
	}
	if l, _ := st.List(ctx, 2); len(l) != 0 {
		t.Fatal("recorded an invisible account")
	}
	if l, _ := st.List(ctx, 3); len(l) != 0 {
		t.Fatal("recorded a bot")
	}
	// The cap: a new game past MaxRecentGames is dropped, a known one still updates.
	for i := 0; i < MaxRecentGames; i++ {
		_ = st.Put(ctx, 1, Played{Name: "G" + string(rune(0x100+i)), StartedAt: 1, LastPlayedAt: 1})
	}
	h.Record(ctx, 1, play("Brand New", 0), true)
	if l, _ := st.List(ctx, 1); hasName(l, "Brand New") {
		t.Fatal("cap not applied")
	}
	h.Record(ctx, 1, play("Hades", now.UnixMilli()-1000), true)
	// Turning it off deletes everything.
	if err := h.SetEnabled(ctx, us[1], false); err != nil {
		t.Fatal(err)
	}
	if l, _ := st.List(ctx, 1); len(l) != 0 {
		t.Fatal("off kept the list")
	}
}

func TestSees(t *testing.T) {
	owner := &auth.User{ID: 1, Relationships: []int64{2}, Spaces: []int64{100}}
	friend := &auth.User{ID: 2}
	member := &auth.User{ID: 3, Spaces: []int64{100}}
	stranger := &auth.User{ID: 4, Spaces: []int64{200}}
	bot := &auth.User{ID: 5, Bot: true, Spaces: []int64{100}}
	blocked := &auth.User{ID: 6, Spaces: []int64{100}, Blocks: []int64{1}}
	cases := []struct {
		v    *auth.User
		want bool
	}{{owner, true}, {friend, true}, {member, true}, {stranger, false}, {bot, false}, {blocked, false}, {nil, false}}
	for _, c := range cases {
		if got := Sees(owner, c.v); got != c.want {
			t.Errorf("viewer %+v: got %v", c.v, got)
		}
	}
}

func TestForWindowOrderAndVisibility(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.UnixMilli(1_800_000_000_000)
	us := users{
		1: {ID: 1, Spaces: []int64{9}},
		2: {ID: 2, Spaces: []int64{9}},
		3: {ID: 3},
	}
	h := NewHistory(st, us, nil, nil, "")
	h.now = func() time.Time { return now }
	_ = st.SetEnabled(ctx, 1, true)
	_ = st.Put(ctx, 1, Played{Name: "Old", StartedAt: 1, LastPlayedAt: now.Add(-RecentWindow - time.Hour).UnixMilli()})
	_ = st.Put(ctx, 1, Played{Name: "A", StartedAt: 1, LastPlayedAt: now.Add(-2 * time.Hour).UnixMilli()})
	_ = st.Put(ctx, 1, Played{Name: "B", StartedAt: 1, LastPlayedAt: now.Add(-1 * time.Hour).UnixMilli()})

	got, err := h.For(ctx, us[2], 1)
	if err != nil || len(got) != 2 || got[0].Name != "B" || got[1].Name != "A" {
		t.Fatalf("got %+v %v", got, err)
	}
	if got, _ := h.For(ctx, us[3], 1); len(got) != 0 {
		t.Fatal("a stranger saw recent activity")
	}
	_ = st.SetEnabled(ctx, 1, false)
	if got, _ := h.For(ctx, us[2], 1); len(got) != 0 {
		t.Fatal("shown while off")
	}
}

type fakeFed struct {
	local  string
	fids   map[string]int64
	domain map[string]string
}

func (f fakeFed) FIDOf(u *auth.User) string { return "" }
func (f fakeFed) ResolveFID(_ context.Context, fid string) (int64, string, error) {
	id, ok := f.fids[fid]
	if !ok {
		return 0, "", errors.New("unknown")
	}
	return id, f.domain[fid], nil
}
func (f fakeFed) LocalDomain() string { return f.local }
func (f fakeFed) Ask(context.Context, string, string, string, any, any) error {
	return errors.New("not here")
}

func TestForPeerChecksRequester(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	us := users{
		1:  {ID: 1, Relationships: []int64{50}},
		50: {ID: 50, HomeDomain: "b.example", RemoteID: ptr(int64(7))},
	}
	h := NewHistory(st, us, nil, nil, "")
	h.SetFederation(fakeFed{local: "a.example",
		fids:   map[string]int64{"1@a.example": 1, "7@b.example": 50},
		domain: map[string]string{"1@a.example": "a.example", "7@b.example": "b.example"}})
	_ = st.SetEnabled(ctx, 1, true)
	_ = st.Put(ctx, 1, Played{Name: "Hades", StartedAt: 1, LastPlayedAt: time.Now().UnixMilli()})

	req := FederatedRequest{User: "1@a.example", Viewer: "7@b.example"}
	if r, _ := h.ForPeer(ctx, "b.example", req); len(r.Games) != 1 {
		t.Fatalf("the friend's instance should get the list: %+v", r)
	}
	if r, _ := h.ForPeer(ctx, "c.example", req); len(r.Games) != 0 {
		t.Fatal("another instance asked on b's user's behalf")
	}
	if r, _ := h.ForPeer(ctx, "b.example", FederatedRequest{User: "1@a.example"}); len(r.Games) != 0 {
		t.Fatal("no viewer must mean nothing")
	}
}

func ptr[T any](v T) *T { return &v }

func TestIGDBClientBacksOffAfterTokenFailure(t *testing.T) {
	var tokens atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	c := newIGDBClient("cid", "wrong")
	c.tokenURL, c.gamesURL = srv.URL+"/token", srv.URL+"/games"
	for i := 0; i < 3; i++ {
		if _, err := c.search(context.Background(), "Hades"); !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v", err)
		}
	}
	if tokens.Load() != 1 {
		t.Fatalf("token requests = %d, want 1 while backing off", tokens.Load())
	}
}
