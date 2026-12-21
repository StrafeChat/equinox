package auth

import (
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// An activity is what someone is doing right now - the game they are playing, and the
// music they are listening to - reported by the desktop app (or a bot) over the gateway. It is presence, not profile: it
// lives in Redis for as long as the connection that reported it (see internal/stargate's
// activity store), never in ScyllaDB, never in UserPresence or the user cache, and it is
// shown to exactly the people who see the user's status, never while they look offline.

const (
	// ActivityTypePlaying is a game. Presence carries it in "activities", the list every
	// client and peer has read since activities began.
	ActivityTypePlaying = "playing"
	// ActivityTypeListening is music. Presence carries it in its own "listening" field
	// (WithActivities), never in "activities": clients and peers from before it read
	// activities[0] as "Playing X", and a peer refuses a relay whose list is longer than
	// it allows - so they simply never see it.
	ActivityTypeListening = "listening"
)

const (
	// MaxActivities is how many activities one report may carry: one of each type.
	MaxActivities = 2
	// MaxActivityTextRunes bounds a song's artist, album and player names.
	MaxActivityTextRunes = 128
	// MaxActivityPlayerRunes bounds the player's name ("Spotify").
	MaxActivityPlayerRunes = 32
	// MaxTrackLength: ends_at further than this after started_at is dropped (not refused),
	// as is one at or before it - a stream or a broken duration, shown without a bar.
	MaxTrackLength = 12 * time.Hour
	// maxArtURLLen bounds an album art address.
	maxArtURLLen = 512
	// MaxActivityNameRunes bounds a name, counted in code points (JS [...s].length, Rust
	// chars().count()) after sanitising.
	MaxActivityNameRunes = 128
	// MaxActivityAge is how far back started_at may reach; older is clamped to it.
	MaxActivityAge = 7 * 24 * time.Hour
)

// ErrInvalidActivity: a report or relay that breaks the rules below.
var ErrInvalidActivity = errors.New("invalid activity")

// Activity is one entry of a presence's activities. StartedAt and EndsAt are unix
// milliseconds. Name is the game, or the song's title; the rest are a song's only, and
// empty on a game.
type Activity struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	StartedAt int64  `json:"started_at,omitempty"`
	// EndsAt is when the song ends at this rate of play, for a progress bar.
	EndsAt int64  `json:"ends_at,omitempty"`
	Artist string `json:"artist,omitempty"`
	Album  string `json:"album,omitempty"`
	// Player is the app playing it ("Spotify"), as the desktop names it.
	Player string `json:"player,omitempty"`
	// Art is the album art. Reported as the player's own https address on a known art host
	// (ArtHostAllowed); handed to clients only through this instance's image proxy
	// (ActivityArtURL), never as the third party's address, and never relayed to peers.
	Art string `json:"art,omitempty"`
}

// SanitizeActivityName applies the display-text rule to a game name: forbidden runes
// (control characters, line/paragraph separators, bidi controls) are removed, runs of
// whitespace collapse to one space and the ends are trimmed. What is left must hold at
// least one visible rune and at most MaxActivityNameRunes runes. Joiners (U+200D) and
// variation selectors (U+FE0F) are kept, so emoji sequences survive. ok is false when the
// name cannot be used.
func SanitizeActivityName(s string) (name string, ok bool) {
	return sanitizeActivityText(s, MaxActivityNameRunes)
}

// sanitizeActivityText is SanitizeActivityName's rule with its own length bound.
func sanitizeActivityText(s string, limit int) (name string, ok bool) {
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	space := false
	visible := false
	for _, r := range s {
		if ForbiddenTextRune(r) {
			continue
		}
		if unicode.IsSpace(r) {
			space = n > 0 // a leading run is trimmed; an inner one becomes one space
			continue
		}
		if space {
			b.WriteByte(' ')
			n++
			space = false
		}
		b.WriteRune(r)
		n++
		if IsVisibleRune(r) {
			visible = true
		}
		if n > limit {
			return "", false
		}
	}
	if !visible {
		return "", false
	}
	return b.String(), true
}

// ClampActivityStart puts started_at (unix ms) into [now - MaxActivityAge, now]. 0 means
// "now", and a time in the future - a desktop whose clock runs fast - becomes now rather
// than being refused, so a skewed clock costs a few minutes of "for 1 h 2 min", not the
// whole activity.
func ClampActivityStart(v int64, now time.Time) int64 {
	n := now.UnixMilli()
	if v == 0 || v > n {
		return n
	}
	if oldest := n - MaxActivityAge.Milliseconds(); v < oldest {
		return oldest
	}
	return v
}

// NormalizeActivity checks one activity and returns it sanitised: the type must be
// "playing" or "listening", the name must survive SanitizeActivityName, started_at is
// clamped. A game keeps nothing else. A song's artist, album and player follow the same
// text rule with their own bounds and are dropped (not refused) when they fail it, as are
// an ends_at that is not a plausible end and art that is not on a known host.
func NormalizeActivity(a Activity, now time.Time) (Activity, error) {
	name, ok := SanitizeActivityName(a.Name)
	if !ok {
		return Activity{}, ErrInvalidActivity
	}
	start := ClampActivityStart(a.StartedAt, now)
	switch a.Type {
	case ActivityTypePlaying:
		return Activity{Type: a.Type, Name: name, StartedAt: start}, nil
	case ActivityTypeListening:
		out := Activity{Type: a.Type, Name: name, StartedAt: start}
		out.Artist, _ = sanitizeActivityText(a.Artist, MaxActivityTextRunes)
		out.Album, _ = sanitizeActivityText(a.Album, MaxActivityTextRunes)
		out.Player, _ = sanitizeActivityText(a.Player, MaxActivityPlayerRunes)
		// The end moves with the start: a start clamped to now (a clock running fast)
		// keeps the song's length.
		if a.EndsAt > a.StartedAt && a.StartedAt > 0 {
			if d := a.EndsAt - a.StartedAt; d <= MaxTrackLength.Milliseconds() {
				out.EndsAt = start + d
			}
		}
		if ArtHostAllowed(a.Art) {
			out.Art = a.Art
		}
		return out, nil
	}
	return Activity{}, ErrInvalidActivity
}

// SanitizeActivityText applies the display-text rule to a song's artist or album, at most
// MaxActivityTextRunes runes; ok is false when nothing is left. For text found on the
// server's side (music.Lookup's album), held to what a client's report is held to.
func SanitizeActivityText(s string) (string, bool) {
	return sanitizeActivityText(s, MaxActivityTextRunes)
}

// artHosts are where players' album art lives: Spotify, YouTube (Music), Apple Music and the
// Cover Art Archive. Art elsewhere is dropped, so a client cannot make this instance's image
// proxy fetch whatever it names on everyone's behalf.
var artHosts = []string{"i.scdn.co", "mosaic.scdn.co", "i.ytimg.com", "lh3.googleusercontent.com", "coverartarchive.org"}

// artHostSuffixes cover hosts that come numbered (is1-ssl.mzstatic.com, image-cdn-ak.spotifycdn.com).
var artHostSuffixes = []string{".mzstatic.com", ".spotifycdn.com", ".archive.org"}

// ArtHostAllowed reports whether raw is an https address, without credentials, port or
// fragment, on one of the known album art hosts.
func ArtHostAllowed(raw string) bool {
	if raw == "" || len(raw) > maxArtURLLen {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range artHosts {
		if host == h {
			return true
		}
	}
	for _, suf := range artHostSuffixes {
		if strings.HasSuffix(host, suf) && len(host) > len(suf) {
			return true
		}
	}
	return false
}

// NormalizeActivities is NormalizeActivity over a whole op 9 report: empty means none,
// more than MaxActivities or two of one type is invalid, and one bad entry makes the whole
// list invalid.
func NormalizeActivities(in []Activity, now time.Time) ([]Activity, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > MaxActivities {
		return nil, ErrInvalidActivity
	}
	out := make([]Activity, 0, len(in))
	seen := map[string]bool{}
	for _, a := range in {
		n, err := NormalizeActivity(a, now)
		if err != nil {
			return nil, err
		}
		if seen[n.Type] {
			return nil, ErrInvalidActivity
		}
		seen[n.Type] = true
		out = append(out, n)
	}
	return out, nil
}

// ActivityArtURL turns a song's art into the address clients load it from: this instance's
// image proxy. Set at start-up by each binary that serves presence (the API and the
// gateway); while it is nil, or when it answers "", art is left out.
var ActivityArtURL func(src string) string

// WithActivities attaches acts to a presence that is not offline, for clients: the games in
// Activities, a song in Listening with its art through the image proxy (ActivityArtURL).
// ToPublicPresence with forOthers already turned invisible into offline, so this one rule
// keeps an invisible or offline user's activity from everyone else, while the self view
// (forOthers false) keeps it for an invisible user's own devices. Nothing is shared with acts.
func WithActivities(pub PublicPresence, acts []Activity) PublicPresence {
	return withActivities(pub, acts, true)
}

// WithActivitiesForPeer is WithActivities for a relay to another instance: the same split,
// with no art - this instance's proxy address means nothing to a peer, and the third party's
// address is not ours to pass on.
func WithActivitiesForPeer(pub PublicPresence, acts []Activity) PublicPresence {
	return withActivities(pub, acts, false)
}

func withActivities(pub PublicPresence, acts []Activity, art bool) PublicPresence {
	pub.Activities, pub.Listening = nil, nil
	if pub.Status == "offline" {
		return pub
	}
	for _, a := range acts {
		switch a.Type {
		case ActivityTypeListening:
			if pub.Listening != nil {
				continue
			}
			l := a
			l.Art = ""
			if art && a.Art != "" && ActivityArtURL != nil {
				l.Art = ActivityArtURL(a.Art)
			}
			pub.Listening = &l
		default:
			pub.Activities = append(pub.Activities, a)
		}
	}
	return pub
}

// SameActivity compares what others see of two activities - every field - and nothing else
// (never when or from where it was reported). nil is "no activity".
func SameActivity(a, b *Activity) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
