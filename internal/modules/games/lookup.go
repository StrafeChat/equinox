package games

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

const (
	// A found game's details are kept a week, a name IGDB does not know a day (a new release
	// may be added), so the same game costs this instance one IGDB call a week however many
	// people play it.
	hitTTL  = 7 * 24 * time.Hour
	missTTL = 24 * time.Hour
	// MaxLookupNames is how many names one lookup may ask about.
	MaxLookupNames = 20
	// maxMissesPerLookup bounds the IGDB calls one request may cause; the rest of its names
	// are left unanswered, for the client to ask again.
	maxMissesPerLookup = 6

	maxSummaryRunes = 600
	maxGenres       = 4
	maxPlatforms    = 6
	maxDevelopers   = 2
)

// Details is what clients show about a game beside its name. Cover is an address on this
// instance's image proxy, never IGDB's own; URL is the game's IGDB page, for the
// attribution link.
type Details struct {
	IGDBID      int64    `json:"igdb_id"`
	Name        string   `json:"name"`
	Summary     string   `json:"summary,omitempty"`
	URL         string   `json:"url,omitempty"`
	ReleaseYear int      `json:"release_year,omitempty"`
	Genres      []string `json:"genres,omitempty"`
	Platforms   []string `json:"platforms,omitempty"`
	Developers  []string `json:"developers,omitempty"`
	Cover       string   `json:"cover,omitempty"`
}

// cached is Details as Redis keeps it: the cover by IGDB image id, so the proxy address is
// signed when it is served (the proxy's key and public address can change).
type cached struct {
	Details
	CoverID string `json:"cover_id,omitempty"`
}

// ImageSigner turns an external image into an address on the instance's image proxy
// (media.Service); "" when it will not.
type ImageSigner interface {
	ProxyURL(src string) string
}

// Lookup finds games' details, from the cache or IGDB.
type Lookup struct {
	search searcher
	rdb    *redis.Client
	prefix string
	images ImageSigner
	flight singleflight.Group
	// mem stands in for Redis when there is none (tests).
	mem map[string]string
}

// NewLookup builds the lookup; it answers nothing unless the IGDB credentials are set.
func NewLookup(cfg config.GamesConfig, rdb *redis.Client, prefix string, images ImageSigner) *Lookup {
	l := &Lookup{rdb: rdb, prefix: prefix, images: images}
	if cfg.IGDBEnabled() {
		l.search = newIGDBClient(cfg.IGDBClientID, cfg.IGDBClientSecret)
	}
	return l
}

// Enabled reports whether game details can be looked up at all.
func (l *Lookup) Enabled() bool { return l != nil && l.search != nil }

// matchKey is a name reduced to its letters and digits, lowercased: "Counter-Strike 2",
// "COUNTER-STRIKE 2" and "Counter Strike 2™" are one game.
func matchKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// pick is the candidate that is the game asked about: its name, or one of its alternative
// names, the same once reduced to letters and digits. Nothing otherwise - another game's
// cover is worse than none.
func pick(cands []igdbGame, name string) *igdbGame {
	k := matchKey(name)
	if k == "" {
		return nil
	}
	for i := range cands {
		if matchKey(cands[i].Name) == k {
			return &cands[i]
		}
	}
	for i := range cands {
		for _, a := range cands[i].AlternativeNames {
			if matchKey(a.Name) == k {
				return &cands[i]
			}
		}
	}
	return nil
}

// cleanText keeps a line of upstream text safe to display: no control or bidi characters
// (newlines kept when multiline), trimmed, at most max runes (cut at a word, with an
// ellipsis).
func cleanText(s string, max int, multiline bool) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r == '\n' && multiline {
			b.WriteRune(r)
			n++
		} else if r == '\n' || r == '\t' {
			b.WriteByte(' ')
			n++
		} else if !auth.ForbiddenTextRune(r) {
			b.WriteRune(r)
			n++
		}
		if n > max {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if n > max {
		rs := []rune(out)
		if len(rs) > max {
			rs = rs[:max]
		}
		out = string(rs)
		if i := strings.LastIndexAny(out, " \n"); i > len(out)/2 {
			out = out[:i]
		}
		out = strings.TrimRight(out, " ,.;:\n") + "…"
	}
	return out
}

// toCached keeps what clients show of an IGDB game, cleaned and bounded.
func toCached(g *igdbGame) cached {
	d := Details{IGDBID: g.ID, Name: cleanText(g.Name, 128, false), Summary: cleanText(g.Summary, maxSummaryRunes, true)}
	if strings.HasPrefix(g.URL, "https://www.igdb.com/games/") {
		d.URL = g.URL
	}
	if g.FirstReleaseDate > 0 {
		d.ReleaseYear = time.Unix(g.FirstReleaseDate, 0).UTC().Year()
	}
	add := func(list []string, v string, max int) []string {
		v = cleanText(v, 64, false)
		if v == "" || len(list) >= max {
			return list
		}
		for _, x := range list {
			if x == v {
				return list
			}
		}
		return append(list, v)
	}
	for _, x := range g.Genres {
		d.Genres = add(d.Genres, x.Name, maxGenres)
	}
	for _, x := range g.Platforms {
		v := x.Abbreviation
		if v == "" {
			v = x.Name
		}
		d.Platforms = add(d.Platforms, v, maxPlatforms)
	}
	for _, x := range g.InvolvedCompanies {
		if x.Developer && x.Company != nil {
			d.Developers = add(d.Developers, x.Company.Name, maxDevelopers)
		}
	}
	c := cached{Details: d}
	if g.Cover != nil && validImageID(g.Cover.ImageID) {
		c.CoverID = g.Cover.ImageID
	}
	return c
}

// validImageID: IGDB image ids are short lowercase alphanumerics; anything else is not put
// into a URL.
func validImageID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// serve is a cached entry as a client receives it.
func (l *Lookup) serve(c cached) *Details {
	d := c.Details
	if c.CoverID != "" && l.images != nil {
		d.Cover = l.images.ProxyURL(fmt.Sprintf(coverURL, c.CoverID))
	}
	return &d
}

func (l *Lookup) cacheKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return l.prefix + "games:igdb:" + hex.EncodeToString(sum[:12])
}

func (l *Lookup) cacheGet(ctx context.Context, keys []string) []string {
	out := make([]string, len(keys))
	if l.rdb == nil {
		for i, k := range keys {
			out[i] = l.mem[k]
		}
		return out
	}
	vals, err := l.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return out
	}
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[i] = s
		}
	}
	return out
}

func (l *Lookup) cacheSet(ctx context.Context, key, val string, ttl time.Duration) {
	if l.rdb == nil {
		if l.mem == nil {
			l.mem = map[string]string{}
		}
		l.mem[key] = val
		return
	}
	l.rdb.Set(ctx, key, val, ttl)
}

// Find answers for each name it was given - details, or nil when IGDB has no such game -
// keyed by the name as asked. A name it could not answer this time (IGDB failed, or the
// request's share of IGDB calls ran out) is absent, for the client to ask about again later.
func (l *Lookup) Find(ctx context.Context, names []string) (map[string]*Details, error) {
	if !l.Enabled() {
		return nil, ErrNotConfigured
	}
	type item struct{ asked, clean, key string }
	items := make([]item, 0, len(names))
	seen := map[string]bool{}
	for _, n := range names {
		clean, ok := auth.SanitizeActivityName(n)
		if !ok || seen[n] || len(items) >= MaxLookupNames {
			continue
		}
		seen[n] = true
		k := matchKey(clean)
		if k == "" {
			continue
		}
		items = append(items, item{asked: n, clean: clean, key: l.cacheKey(k)})
	}
	out := make(map[string]*Details, len(items))
	if len(items) == 0 {
		return out, nil
	}
	keys := make([]string, len(items))
	for i, it := range items {
		keys[i] = it.key
	}
	hits := l.cacheGet(ctx, keys)
	misses := 0
	var lastErr error
	for i, it := range items {
		raw := hits[i]
		if raw == "" {
			if misses >= maxMissesPerLookup {
				continue
			}
			misses++
			v, err, _ := l.flight.Do(it.key, func() (any, error) { return l.fetch(ctx, it.clean, it.key) })
			if err != nil {
				lastErr = err
				continue
			}
			raw = v.(string)
		}
		if raw == "null" {
			out[it.asked] = nil
			continue
		}
		var c cached
		if json.Unmarshal([]byte(raw), &c) != nil || c.Name == "" {
			continue
		}
		out[it.asked] = l.serve(c)
	}
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

// fetch asks IGDB about one name and caches the answer, "null" for no such game.
func (l *Lookup) fetch(ctx context.Context, name, key string) (string, error) {
	cands, err := l.search.search(ctx, name)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", ErrUpstream
	}
	g := pick(cands, name)
	if g == nil {
		l.cacheSet(ctx, key, "null", missTTL)
		return "null", nil
	}
	raw, err := json.Marshal(toCached(g))
	if err != nil {
		return "", err
	}
	l.cacheSet(ctx, key, string(raw), hitTTL)
	return string(raw), nil
}
