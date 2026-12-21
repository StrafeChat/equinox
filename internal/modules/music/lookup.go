// Package music finds album art for songs that arrive without any. A desktop reports
// "Listening to X" with the player's own art address when the player gives one (Spotify on
// Linux and macOS, most MPRIS players); Windows' media controls hand over the picture itself,
// never an address, so those songs - and any other player's that gives none - are looked up
// here, on MusicBrainz and the Cover Art Archive, and get the release's front cover.
package music

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

const (
	// A song's cover is kept a month, a song with none a day (it may be added), so the same
	// song costs this instance a couple of requests a month however many people play it.
	hitTTL  = 30 * 24 * time.Hour
	missTTL = 24 * time.Hour
	// A search hit below this score is another song.
	minScore = 90
	// cacheTimeout bounds the cache read on the gateway's song path.
	cacheTimeout = 500 * time.Millisecond
)

// Result is what a lookup found: the cover's address (the Cover Art Archive's, which goes
// through the image proxy like any art) and, when the release is an album, its title.
type Result struct {
	Art   string
	Album string
}

// cached is a Result as Redis keeps it: the release group, so the address follows
// COVERART_URL. Empty G is a song with no cover.
type cached struct {
	G string `json:"g,omitempty"`
	A string `json:"a,omitempty"`
}

// Lookup finds songs' covers, from the cache or MusicBrainz.
type Lookup struct {
	src    source
	rdb    *redis.Client
	prefix string
	flight singleflight.Group
	// mem stands in for Redis when there is none (tests).
	memMu sync.Mutex
	mem   map[string]string
}

// NewLookup builds the lookup; it answers nothing when MUSIC_ART_LOOKUP is off. contact is
// the instance's public address, for the User-Agent MusicBrainz asks for.
func NewLookup(cfg config.MusicConfig, contact string, rdb *redis.Client, prefix string) *Lookup {
	l := &Lookup{rdb: rdb, prefix: prefix}
	if cfg.ArtLookup && cfg.MusicBrainzURL != "" && cfg.CoverArtURL != "" {
		l.src = newClient(cfg.MusicBrainzURL, cfg.CoverArtURL, contact)
	}
	return l
}

// Enabled reports whether covers can be looked up at all.
func (l *Lookup) Enabled() bool { return l != nil && l.src != nil }

// matchKey is a name reduced to its letters and digits, lowercased.
func matchKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// What players add to a title that the release's own does not have: " - 2011 Remaster",
// " (Remastered 2009)", " [feat. X]", " - Radio Edit" stays (it is a different recording).
var (
	dashSuffix   = regexp.MustCompile(`(?i)\s+-\s+[^-]*\b(remaster(ed)?|feat\.?|ft\.|with)\b.*$`)
	bracketExtra = regexp.MustCompile(`(?i)\s*[\(\[][^\)\]]*\b(remaster(ed)?|feat\.?|ft\.)[^\)\]]*[\)\]]`)
	// "&", "/" and "x" stay: "Simon & Garfunkel", "AC/DC", "Lil Nas X".
	artistSplit = regexp.MustCompile(`(?i)\s*(,|;|\bfeat\.|\bft\.|\bfeaturing\b)\s*`)
)

// What players add to an album's name: " (Remastered)", " [Deluxe Edition]",
// " (2011 Remaster)", " - 50th Anniversary Edition".
var (
	albumWords   = `remaster(ed)?|deluxe|edition|anniversary|expanded|version|bonus|reissue|super`
	albumBracket = regexp.MustCompile(`(?i)\s*[\(\[][^\)\]]*\b(` + albumWords + `)\b[^\)\]]*[\)\]]`)
	albumDash    = regexp.MustCompile(`(?i)\s+-\s+[^-]*\b(` + albumWords + `)\b.*$`)
)

// cleanAlbum is the album's name as its release group has it.
func cleanAlbum(s string) string {
	s = albumBracket.ReplaceAllString(s, "")
	s = albumDash.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// cleanTitle is the title as a release lists it.
func cleanTitle(s string) string {
	s = bracketExtra.ReplaceAllString(s, "")
	s = dashSuffix.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// leadArtist is the first of a player's "A, B feat. C".
func leadArtist(s string) string {
	if parts := artistSplit.Split(s, 2); len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
		return strings.TrimSpace(parts[0])
	}
	return strings.TrimSpace(s)
}

func (l *Lookup) cacheKey(title, artist, album string) string {
	sum := sha256.Sum256([]byte(matchKey(artist) + "\x00" + matchKey(album) + "\x00" + matchKey(title)))
	return l.prefix + "music:art:" + hex.EncodeToString(sum[:12])
}

func (l *Lookup) cacheGet(ctx context.Context, key string) (string, bool) {
	if l.rdb == nil {
		l.memMu.Lock()
		defer l.memMu.Unlock()
		v, ok := l.mem[key]
		return v, ok
	}
	v, err := l.rdb.Get(ctx, key).Result()
	if err != nil {
		return "", false
	}
	return v, true
}

func (l *Lookup) cacheSet(ctx context.Context, key, val string, ttl time.Duration) {
	if l.rdb == nil {
		l.memMu.Lock()
		defer l.memMu.Unlock()
		if l.mem == nil {
			l.mem = map[string]string{}
		}
		l.mem[key] = val
		return
	}
	l.rdb.Set(ctx, key, val, ttl)
}

// usable reports whether a song can be looked up: a title and an artist with something in
// them.
func usable(title, artist string) bool {
	return matchKey(cleanTitle(title)) != "" && matchKey(leadArtist(artist)) != ""
}

func (l *Lookup) serve(raw string, album string) (Result, bool) {
	var c cached
	if json.Unmarshal([]byte(raw), &c) != nil {
		return Result{}, false
	}
	if c.G == "" {
		return Result{}, true
	}
	r := Result{Art: l.src.coverURL(c.G)}
	if album == "" {
		r.Album = c.A
	}
	return r, true
}

// Cached answers from the cache alone. known is false when the cache has nothing on the
// song (or the lookup is off, or the song cannot be looked up): Find would ask MusicBrainz.
func (l *Lookup) Cached(ctx context.Context, title, artist, album string) (r Result, known bool) {
	if !l.Enabled() || !usable(title, artist) {
		return Result{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, cacheTimeout)
	defer cancel()
	raw, ok := l.cacheGet(ctx, l.cacheKey(title, artist, album))
	if !ok {
		return Result{}, false
	}
	return l.serve(raw, album)
}

// Find answers from the cache or MusicBrainz. A Result with no Art is a song MusicBrainz
// has no cover for; an error is a lookup that could not be made this time.
func (l *Lookup) Find(ctx context.Context, title, artist, album string) (Result, error) {
	if !l.Enabled() || !usable(title, artist) {
		return Result{}, nil
	}
	if r, ok := l.Cached(ctx, title, artist, album); ok {
		return r, nil
	}
	key := l.cacheKey(title, artist, album)
	v, err, _ := l.flight.Do(key, func() (any, error) { return l.fetch(ctx, title, artist, album, key) })
	if err != nil {
		return Result{}, err
	}
	r, _ := l.serve(v.(string), album)
	return r, nil
}

// fetch asks MusicBrainz about one song and caches the answer. With an album, the album is
// looked for first: a recording search lists only some of each recording's releases, so a
// well-known song's own album is often not among them. Without one, or when the album is
// not found (a playlist's name, a title MusicBrainz spells differently), the song is: on
// studio releases first, then anywhere.
func (l *Lookup) fetch(ctx context.Context, title, artist, album, key string) (string, error) {
	t, a := cleanTitle(title), leadArtist(artist)
	var groups []rankedGroup
	if al := cleanAlbum(album); matchKey(al) != "" {
		gs, err := l.src.groups(ctx, al, a)
		if err != nil {
			return "", upstream(err)
		}
		groups = rankGroups(gs, al, artist)
	}
	for _, studio := range []bool{true, false} {
		if len(groups) > 0 {
			break
		}
		recs, err := l.src.recordings(ctx, t, a, studio)
		if err != nil {
			return "", upstream(err)
		}
		groups = rankReleases(recs, t, artist, cleanAlbum(album))
	}
	val := "{}"
	for i, g := range groups {
		if i >= maxCoverTries {
			break
		}
		ok, err := l.src.hasCover(ctx, g.id)
		if err != nil {
			return "", upstream(err)
		}
		if ok {
			c := cached{G: g.id}
			if g.album {
				c.A, _ = auth.SanitizeActivityText(g.title)
			}
			raw, _ := json.Marshal(c)
			val = string(raw)
			break
		}
	}
	ttl := missTTL
	if val != "{}" {
		ttl = hitTTL
	}
	l.cacheSet(ctx, key, val, ttl)
	return val, nil
}

func upstream(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return ErrUpstream
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// credited reports whether a credit names the reported artist: the lead of several, or any
// of them.
func credited(credits []mbCredit, artist string) bool {
	ak, leadKey := matchKey(artist), matchKey(leadArtist(artist))
	for _, ac := range credits {
		for _, n := range []string{ac.Name, ac.Artist.Name} {
			if k := matchKey(n); k != "" && (k == leadKey || strings.Contains(ak, k)) {
				return true
			}
		}
	}
	return false
}

// typeScore weighs a release group's types: studio albums first, then EPs and singles;
// anything with a secondary type (live, compilation, interview, remix, ...) well behind.
// isAlbum: its title is worth showing as the album.
func typeScore(primary string, secondary []string) (s int, isAlbum bool) {
	switch primary {
	case "Album":
		s, isAlbum = 10, true
	case "EP":
		s, isAlbum = 6, true
	case "Single":
		s = 6
	case "":
	default: // Broadcast, Other
		s = -10
	}
	if len(secondary) > 0 {
		s -= 30
		isAlbum = false
	}
	return s, isAlbum
}

// rankGroups is an album search's hits that are the album asked about - its name, by the
// artist, a strong hit - best first.
func rankGroups(gs []mbGroup, album, artist string) []rankedGroup {
	k := matchKey(album)
	var out []rankedGroup
	for i, g := range gs {
		if g.Score < minScore || matchKey(g.Title) != k || !uuidRe.MatchString(g.ID) || !credited(g.ArtistCredit, artist) {
			continue
		}
		s, isAlbum := typeScore(g.PrimaryType, g.SecondaryTypes)
		out = append(out, rankedGroup{id: g.ID, title: g.Title, album: isAlbum, score: s + 50 - i})
	}
	sortRanked(out)
	return out
}

func sortRanked(out []rankedGroup) {
	// A short list: insertion sort keeps equal scores in hit order.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].score > out[j-1].score; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
}

type rankedGroup struct {
	id, title string
	// album: the release is an album or EP, so its title is worth showing as the album.
	album bool
	score int
	// base is the best score of one listing, before the bonus for being listed again.
	base int
}

// rankReleases is the release groups the song is on, best first: the reported album's,
// then official studio albums, singles and EPs, with live albums, compilations and bootlegs
// last. Only recordings that are the song asked about count - its title, by its artist, a
// strong search hit - since another song's cover is worse than none.
func rankReleases(recs []mbRecording, title, artist, album string) []rankedGroup {
	tk, albumKey := matchKey(title), matchKey(album)
	byID := map[string]int{}
	seen := map[string]int{}
	var out []rankedGroup
	for ri, rec := range recs {
		if rec.Score < minScore || matchKey(cleanTitle(rec.Title)) != tk {
			continue
		}
		if !credited(rec.ArtistCredit, artist) {
			continue
		}
		for _, rel := range rec.Releases {
			id := rel.ReleaseGroup.ID
			if !uuidRe.MatchString(id) {
				continue
			}
			groupTitle := rel.ReleaseGroup.Title
			if groupTitle == "" {
				groupTitle = rel.Title
			}
			// A single named for another song is one this song is the B-side of: its cover is
			// the other song's.
			if rel.ReleaseGroup.PrimaryType == "Single" && matchKey(cleanTitle(groupTitle)) != tk {
				continue
			}
			s := 50 - ri // earlier hits first, all else equal
			if albumKey != "" && (matchKey(rel.Title) == albumKey || matchKey(groupTitle) == albumKey) {
				s += 200
			}
			switch rel.Status {
			case "Official":
				s += 20
			case "Promotion":
				s -= 20
			case "Bootleg", "Withdrawn", "Pseudo-Release":
				s -= 60
			}
			ts, isAlbum := typeScore(rel.ReleaseGroup.PrimaryType, rel.ReleaseGroup.SecondaryTypes)
			s += ts
			if i, ok := byID[id]; ok {
				// Found again: the song's own release is on many of its recordings (masters,
				// mixes, regional pressings).
				if seen[id] < 5 {
					seen[id]++
					out[i].score += 3
				}
				if s > out[i].base {
					out[i].score += s - out[i].base
					out[i].base = s
				}
				continue
			}
			byID[id] = len(out)
			// The group's own title: a release's may be a translation or an edition's.
			out = append(out, rankedGroup{id: id, title: groupTitle, album: isAlbum, score: s, base: s})
		}
	}
	sortRanked(out)
	return out
}
