package music

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	rgLive   = "11111111-1111-1111-1111-111111111111"
	rgAlbum  = "22222222-2222-2222-2222-222222222222"
	rgSingle = "33333333-3333-3333-3333-333333333333"
	rgOther  = "44444444-4444-4444-4444-444444444444"
)

func rel(title, status, rg, primary string, secondary ...string) mbRelease {
	var r mbRelease
	r.Title, r.Status = title, status
	r.ReleaseGroup.ID, r.ReleaseGroup.PrimaryType, r.ReleaseGroup.SecondaryTypes = rg, primary, secondary
	return r
}

func rec(score int, title, artist string, rels ...mbRelease) mbRecording {
	return mbRecording{Score: score, Title: title, Releases: rels, ArtistCredit: []mbCredit{{Name: artist}}}
}

func group(score int, id, title, artist, primary string, secondary ...string) mbGroup {
	return mbGroup{ID: id, Score: score, Title: title, PrimaryType: primary, SecondaryTypes: secondary, ArtistCredit: []mbCredit{{Name: artist}}}
}

// fakeSource answers from fixed data and counts what it was asked.
type fakeSource struct {
	mu       sync.Mutex
	recs     map[bool][]mbRecording // by studio filter
	groupsBy map[string][]mbGroup   // by album
	covers   map[string]bool
	err      error
	searches []string
	checks   []string
}

func (f *fakeSource) recordings(_ context.Context, title, artist string, studio bool) ([]mbRecording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches = append(f.searches, fmt.Sprintf("%s|%s|studio=%v", title, artist, studio))
	if f.err != nil {
		return nil, f.err
	}
	return f.recs[studio], nil
}

func (f *fakeSource) groups(_ context.Context, album, artist string) ([]mbGroup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches = append(f.searches, "album:"+album+"|"+artist)
	if f.err != nil {
		return nil, f.err
	}
	return f.groupsBy[album], nil
}

func (f *fakeSource) hasCover(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks = append(f.checks, id)
	return f.covers[id], nil
}

func (f *fakeSource) coverURL(id string) string {
	return "https://coverartarchive.org/release-group/" + id + "/front-250"
}

func newTestLookup(src source) *Lookup { return &Lookup{src: src, prefix: "t:"} }

func TestCleanTitleAndLeadArtist(t *testing.T) {
	for in, want := range map[string]string{
		"Blinding Lights":                        "Blinding Lights",
		"Here Comes the Sun - 2019 Mix":          "Here Comes the Sun - 2019 Mix",
		"Come Together - Remastered 2009":        "Come Together",
		"Song (feat. Someone)":                   "Song",
		"Song [Remastered]":                      "Song",
		"Under Pressure - Remastered 2011":       "Under Pressure",
		"Stay - Radio Edit":                      "Stay - Radio Edit",
		"Lose Yourself - From \"8 Mile\"":        "Lose Yourself - From \"8 Mile\"",
		"Peaches (feat. Daniel Caesar & Giveon)": "Peaches",
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("cleanTitle(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"Abbey Road (Remastered)":              "Abbey Road",
		"A Night At The Opera (2011 Remaster)": "A Night At The Opera",
		"Rumours [Super Deluxe]":               "Rumours",
		"Nevermind - 30th Anniversary Edition": "Nevermind",
		"Back in Black":                        "Back in Black",
		"(What's the Story) Morning Glory?":    "(What's the Story) Morning Glory?",
	} {
		if got := cleanAlbum(in); got != want {
			t.Errorf("cleanAlbum(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"The Weeknd":                   "The Weeknd",
		"Justin Bieber, Daniel Caesar": "Justin Bieber",
		"Simon & Garfunkel":            "Simon & Garfunkel",
		"AC/DC":                        "AC/DC",
		"Lil Nas X":                    "Lil Nas X",
		"Drake feat. Rihanna":          "Drake",
	} {
		if got := leadArtist(in); got != want {
			t.Errorf("leadArtist(%q) = %q, want %q", in, got, want)
		}
	}
}

// The official studio album beats a live album listed first, and the reported album beats
// everything; another artist's song of the same name, or a weak hit, never counts.
func TestRankReleases(t *testing.T) {
	recs := []mbRecording{
		rec(100, "Blinding Lights", "The Weeknd",
			rel("Live at SoFi Stadium", "Official", rgLive, "Album", "Live"),
			rel("After Hours", "Official", rgAlbum, "Album"),
			rel("Blinding Lights", "Official", rgSingle, "Single")),
		rec(100, "Blinding Lights", "Someone Else", rel("Covers", "Official", rgOther, "Album")),
		rec(60, "Blinding Lights", "The Weeknd", rel("Weak", "Official", rgOther, "Album")),
	}
	got := rankReleases(recs, "Blinding Lights", "The Weeknd", "")
	if len(got) != 3 || got[0].id != rgAlbum || got[len(got)-1].id != rgLive {
		t.Fatalf("no album: %+v", got)
	}
	if !got[0].album {
		t.Error("a studio album's title should be usable as the album")
	}
	got = rankReleases(recs, "Blinding Lights", "The Weeknd", "Blinding Lights")
	if got[0].id != rgSingle {
		t.Errorf("reported album first: %+v", got)
	}
	if got := rankReleases(recs, "Save Your Tears", "The Weeknd", ""); len(got) != 0 {
		t.Errorf("another title matched: %+v", got)
	}
	// A credit naming one of several reported artists counts.
	if got := rankReleases(recs[:1], "Blinding Lights", "The Weeknd, Someone", ""); len(got) == 0 {
		t.Error("lead artist of several did not match")
	}
}

func TestFindCachesHitsAndMisses(t *testing.T) {
	src := &fakeSource{
		recs: map[bool][]mbRecording{true: {rec(100, "Blinding Lights", "The Weeknd",
			rel("Live", "Official", rgLive, "Album", "Live"),
			rel("After Hours", "Official", rgAlbum, "Album"))}},
		covers: map[string]bool{rgAlbum: true},
	}
	l := newTestLookup(src)
	ctx := context.Background()
	if _, known := l.Cached(ctx, "Blinding Lights", "The Weeknd", ""); known {
		t.Fatal("cache knew a song nobody asked about")
	}
	r, err := l.Find(ctx, "Blinding Lights", "The Weeknd", "")
	if err != nil || r.Art != src.coverURL(rgAlbum) || r.Album != "After Hours" {
		t.Fatalf("find: %+v %v", r, err)
	}
	if r2, known := l.Cached(ctx, "blinding lights", "THE WEEKND", ""); !known || r2 != r {
		t.Errorf("cached: %+v %v", r2, known)
	}
	// An album the player gave is never replaced.
	if r3, _ := l.Find(ctx, "Blinding Lights", "The Weeknd", ""); r3.Album != "After Hours" {
		t.Errorf("album: %q", r3.Album)
	}
	if len(src.searches) != 1 {
		t.Errorf("searches: %v", src.searches)
	}

	// A song with no cover is remembered as one.
	r, err = l.Find(ctx, "Unknown", "Nobody", "")
	if err != nil || r.Art != "" {
		t.Fatalf("miss: %+v %v", r, err)
	}
	if _, known := l.Cached(ctx, "Unknown", "Nobody", ""); !known {
		t.Error("miss not cached")
	}
}

// With an album, the album is looked for first - the recording search may not list it -
// cleaned of the player's "(Remastered)"; when it is not found, the song is.
func TestFindAlbumFirst(t *testing.T) {
	src := &fakeSource{
		groupsBy: map[string][]mbGroup{"Abbey Road": {
			group(100, rgLive, "Abbey Road", "The Beatles", "Album", "Live"),
			group(100, rgOther, "Abbey Road", "Someone Else", "Album"),
			group(100, rgAlbum, "Abbey Road", "The Beatles", "Album"),
		}},
		recs:   map[bool][]mbRecording{true: {rec(100, "Song", "Artist", rel("Real Album", "Official", rgSingle, "Album"))}},
		covers: map[string]bool{rgAlbum: true, rgLive: true, rgSingle: true},
	}
	l := newTestLookup(src)
	r, err := l.Find(context.Background(), "Come Together - Remastered 2009", "The Beatles", "Abbey Road (Remastered)")
	if err != nil || r.Art != src.coverURL(rgAlbum) || r.Album != "" {
		t.Fatalf("album first: %+v %v (the album must stay the player's)", r, err)
	}
	if len(src.searches) != 1 || src.searches[0] != "album:Abbey Road|The Beatles" {
		t.Errorf("searches: %v", src.searches)
	}

	src.searches = nil
	r, err = l.Find(context.Background(), "Song", "Artist", "My Playlist")
	if err != nil || r.Art != src.coverURL(rgSingle) {
		t.Fatalf("song when the album is not found: %+v %v", r, err)
	}
	if len(src.searches) != 2 || src.searches[1] != "Song|Artist|studio=true" {
		t.Errorf("searches: %v", src.searches)
	}
}

// A single named for another song is that song's (this one is its B-side) and is left out;
// an interview album is behind the song's own album.
func TestRankReleasesBSideAndInterview(t *testing.T) {
	recs := []mbRecording{
		rec(100, "Come Together", "The Beatles", rel("Tapes", "Official", rgOther, "Album", "Interview")),
		rec(100, "Come Together", "The Beatles", rel("Something", "Official", rgSingle, "Single")),
		rec(100, "Come Together", "The Beatles", rel("Abbey Road", "", rgAlbum, "Album")),
	}
	got := rankReleases(recs, "Come Together", "The Beatles", "")
	if len(got) != 2 || got[0].id != rgAlbum || got[1].id != rgOther {
		t.Fatalf("got %+v", got)
	}
	// The release the song's many recordings share beats a one-off listed first.
	recs = []mbRecording{rec(100, "Come Together", "The Beatles", rel("Top Medleys", "Official", rgOther, "Album"))}
	for i := 0; i < 4; i++ {
		recs = append(recs, rec(100, "Come Together", "The Beatles", rel("Abbey Road", "Official", rgAlbum, "Album")))
	}
	if got := rankReleases(recs, "Come Together", "The Beatles", ""); got[0].id != rgAlbum {
		t.Errorf("repeated release: %+v", got)
	}
}

// A failure is not cached, so the song is tried again.
func TestFindFailureNotCached(t *testing.T) {
	src := &fakeSource{err: ErrUpstream}
	l := newTestLookup(src)
	if _, err := l.Find(context.Background(), "Song", "Artist", ""); !errors.Is(err, ErrUpstream) {
		t.Fatalf("err: %v", err)
	}
	if _, known := l.Cached(context.Background(), "Song", "Artist", ""); known {
		t.Error("failure was cached")
	}
}

func TestUnusableSongsAreNotLookedUp(t *testing.T) {
	src := &fakeSource{}
	l := newTestLookup(src)
	for _, s := range [][2]string{{"Song", ""}, {"", "Artist"}, {"!!!", "Artist"}} {
		if _, err := l.Find(context.Background(), s[0], s[1], ""); err != nil {
			t.Error(err)
		}
	}
	if len(src.searches) != 0 {
		t.Errorf("searched: %v", src.searches)
	}
	var off *Lookup
	if off.Enabled() {
		t.Error("nil lookup enabled")
	}
}

// The real client: the query MusicBrainz is sent, its busy answer, and the Cover Art
// Archive's redirect read as "has a cover" without being followed.
func TestClientAgainstServer(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	busy := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "Strafe/1.0 ( https://chat.example.org )" {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/ws/2/recording"):
			mu.Lock()
			queries = append(queries, r.URL.Query().Get("query"))
			b := busy
			mu.Unlock()
			if b {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"The MusicBrainz web server is currently busy."}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"recordings": []mbRecording{
				rec(100, "Say \"Hi\"", "A", rel("Al", "Official", rgAlbum, "Album")),
			}})
		case strings.HasPrefix(r.URL.Path, "/ws/2/release-group"):
			mu.Lock()
			queries = append(queries, r.URL.Query().Get("query"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"release-groups": []mbGroup{group(100, rgAlbum, "Al", "A", "Album")}})
		case r.URL.Path == "/release-group/"+rgAlbum+"/front-250":
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		case r.URL.Path == "/elsewhere":
			t.Error("the cover redirect was followed")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newClient(srv.URL, srv.URL, "https://chat.example.org")
	c.interval, c.busyWait = 0, time.Millisecond
	ctx := context.Background()
	recs, err := c.recordings(ctx, `Say "Hi"`, "A", true)
	if err != nil || len(recs) != 1 {
		t.Fatalf("recordings: %v %v", recs, err)
	}
	if want := `recording:"Say \"Hi\"" AND artist:"A"` + studioFilter; queries[0] != want {
		t.Errorf("query %q, want %q", queries[0], want)
	}
	if gs, err := c.groups(ctx, "Al", "A"); err != nil || len(gs) != 1 || gs[0].ID != rgAlbum {
		t.Errorf("groups: %+v %v", gs, err)
	} else if want := `releasegroup:"Al" AND artist:"A"`; queries[len(queries)-1] != want {
		t.Errorf("query %q, want %q", queries[len(queries)-1], want)
	}
	if ok, err := c.hasCover(ctx, rgAlbum); !ok || err != nil {
		t.Errorf("cover: %v %v", ok, err)
	}
	if ok, err := c.hasCover(ctx, rgOther); ok || err != nil {
		t.Errorf("no cover: %v %v", ok, err)
	}
	mu.Lock()
	busy = true
	mu.Unlock()
	n := len(queries)
	if _, err := c.recordings(ctx, "S", "A", false); !errors.Is(err, ErrUpstream) {
		t.Fatalf("busy: %v", err)
	}
	if got := len(queries) - n; got != 1+busyRetries {
		t.Errorf("busy searches: %d, want %d", got, 1+busyRetries)
	}
	// The next search waits out the backoff rather than failing.
	mu.Lock()
	busy = false
	mu.Unlock()
	c.busyWait = 200 * time.Millisecond
	c.backOff(c.busyWait)
	start := time.Now()
	if _, err := c.recordings(ctx, "S", "A", false); err != nil {
		t.Fatalf("after busy: %v", err)
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Error("did not wait out the backoff")
	}
}
