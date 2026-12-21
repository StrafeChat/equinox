package music

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
)

// MUSIC_LIVE=1 go test ./internal/modules/music/ -run Live -v asks the real MusicBrainz and
// Cover Art Archive about a few songs, as Spotify on Windows reports them.
func TestLiveLookup(t *testing.T) {
	if os.Getenv("MUSIC_LIVE") == "" {
		t.Skip("set MUSIC_LIVE=1 to ask the real MusicBrainz")
	}
	l := NewLookup(config.MusicConfig{ArtLookup: true, MusicBrainzURL: "https://musicbrainz.org", CoverArtURL: "https://coverartarchive.org"}, "", nil, "")
	for _, s := range [][3]string{
		{"Blinding Lights", "The Weeknd", "After Hours"},
		{"Blinding Lights", "The Weeknd", ""},
		{"Come Together - Remastered 2009", "The Beatles", "Abbey Road (Remastered)"},
		{"Bohemian Rhapsody - Remastered 2011", "Queen", "A Night At The Opera (2011 Remaster)"},
		{"Peaches (feat. Daniel Caesar & Giveon)", "Justin Bieber, Daniel Caesar, Giveon", "Justice"},
		{"Highway to Hell", "AC/DC", "Highway to Hell"},
		{"Highway to Hell", "AC/DC", ""},
		{"Come Together", "The Beatles", ""},
		{"Dreams - 2004 Remaster", "Fleetwood Mac", "Rumours (Super Deluxe)"},
		{"Not A Real Song Title Xyzzy", "Nobody At All", ""},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		start := time.Now()
		r, err := l.Find(ctx, s[0], s[1], s[2])
		cancel()
		t.Logf("%-40q %-30q -> art=%s album=%q err=%v (%s)", s[0], s[1], r.Art, r.Album, err, time.Since(start).Round(time.Millisecond))
	}
}
