package music

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
)

// MusicBrainz (https://musicbrainz.org/doc/MusicBrainz_API) finds which release a song is on,
// and the Cover Art Archive (https://coverartarchive.org) has that release's front cover.
// Both are open, need no key, and are reached by this server only: what they learn is that
// this instance asked about a song - never who is playing it, since answers are cached and
// asked on nobody's behalf in particular.

const (
	httpTimeout = 8 * time.Second
	// A page of ten recordings with their releases is a few tens of KiB.
	maxBody = 1 << 20
	// MusicBrainz allows one request a second per address; every gateway process keeps to
	// that on its own (an instance runs one or two).
	mbInterval = 1100 * time.Millisecond
	// A lookup that would wait longer than this for its turn is not made: the caller tries
	// again when the song comes round, rather than piling up behind a busy hour.
	maxQueueWait = 15 * time.Second
	// MusicBrainz answers 503 when it sheds load, which it often does for a moment: after
	// one, nothing is asked for its Retry-After (busyBackoff without one, at most
	// maxRetryAfter), and the same search is tried again up to busyRetries times. After a network failure, nothing is asked for failBackoff. A request that would
	// have to wait past maxQueueWait for its turn is refused instead.
	busyBackoff   = 2 * time.Second
	busyRetries   = 5
	maxRetryAfter = 10 * time.Second
	failBackoff   = 10 * time.Second
	// How many of the best releases' covers are tried before giving up.
	maxCoverTries = 3

	// defaultContact is the User-Agent's contact when the instance has no address of its own.
	defaultContact = "https://strafe.chat"
)

// userAgent is what MusicBrainz asks every client to send: the application and a way to
// reach whoever runs it - the instance, so instances are not one client to its limits.
func userAgent(contact string) string {
	if contact == "" {
		contact = defaultContact
	}
	return "Strafe/1.0 ( " + contact + " )"
}

// ErrUpstream: MusicBrainz or the Cover Art Archive failed, was busy, or answered something
// unusable. Nothing is cached for it.
var ErrUpstream = errors.New("music details are unavailable")

// mbRecording is the part of a MusicBrainz recording search hit the lookup reads.
type mbRecording struct {
	Score        int         `json:"score"`
	Title        string      `json:"title"`
	ArtistCredit []mbCredit  `json:"artist-credit"`
	Releases     []mbRelease `json:"releases"`
}

// mbGroup is the part of a MusicBrainz release-group search hit the lookup reads.
type mbGroup struct {
	ID             string     `json:"id"`
	Score          int        `json:"score"`
	Title          string     `json:"title"`
	PrimaryType    string     `json:"primary-type"`
	SecondaryTypes []string   `json:"secondary-types"`
	ArtistCredit   []mbCredit `json:"artist-credit"`
}

type mbCredit struct {
	Name   string `json:"name"`
	Artist struct {
		Name string `json:"name"`
	} `json:"artist"`
}

type mbRelease struct {
	Title        string `json:"title"`
	Status       string `json:"status"`
	ReleaseGroup struct {
		ID             string   `json:"id"`
		Title          string   `json:"title"`
		PrimaryType    string   `json:"primary-type"`
		SecondaryTypes []string `json:"secondary-types"`
	} `json:"release-group"`
}

// source answers the two questions a lookup asks. An interface so tests need no network.
type source interface {
	// recordings searches for a song; studio limits it to official albums, singles and EPs
	// that are not compilations, live, interviews or remixes.
	recordings(ctx context.Context, title, artist string, studio bool) ([]mbRecording, error)
	// groups searches for an album.
	groups(ctx context.Context, album, artist string) ([]mbGroup, error)
	// hasCover reports whether the release group has a front cover.
	hasCover(ctx context.Context, groupID string) (bool, error)
	// coverURL is the address of a release group's front cover.
	coverURL(groupID string) string
}

// client is the real source.
type client struct {
	mbURL, caaURL string
	ua            string
	http          *http.Client
	// interval and busyWait are mbInterval and busyBackoff (shorter in tests).
	interval, busyWait time.Duration

	mu          sync.Mutex
	last        time.Time
	failedUntil time.Time
}

func newClient(mbURL, caaURL, contact string) *client {
	return &client{
		mbURL: mbURL, caaURL: caaURL, ua: userAgent(contact), interval: mbInterval, busyWait: busyBackoff,
		http: &http.Client{
			Timeout: httpTimeout,
			// The Cover Art Archive answers a cover with a redirect to where the file is; the
			// redirect is the answer, so it is never followed (the image proxy fetches the
			// picture later, when someone looks at it).
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// pace holds a MusicBrainz request until its turn - interval after the previous one, and
// not before a backoff ends - refusing at once when that is more than maxQueueWait away.
func (c *client) pace(ctx context.Context) error {
	c.mu.Lock()
	now := time.Now()
	next := c.last.Add(c.interval)
	if c.failedUntil.After(next) {
		next = c.failedUntil
	}
	wait := next.Sub(now)
	if wait < 0 {
		wait = 0
	}
	if wait > maxQueueWait {
		c.mu.Unlock()
		return ErrUpstream
	}
	c.last = now.Add(wait)
	c.mu.Unlock()
	if wait == 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *client) backOff(d time.Duration) {
	c.mu.Lock()
	if until := time.Now().Add(d); until.After(c.failedUntil) {
		c.failedUntil = until
	}
	c.mu.Unlock()
}

// errBusy is a 503 from MusicBrainz: worth asking again in a moment.
var errBusy = errors.New("musicbrainz is busy")

// phrase quotes s as a Lucene phrase: inside quotes only a quote and a backslash need
// escaping.
func phrase(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
	return `"` + s + `"`
}

// studioFilter keeps a recording search to the releases a song's cover should come from: a
// well-known song is on dozens of compilations, and a search lists only some of each
// recording's releases, so without it the song's own album is often missing.
const studioFilter = ` AND status:official AND (primarytype:album OR primarytype:single OR primarytype:ep)` +
	` AND NOT secondarytype:(compilation OR live OR interview OR remix OR "dj-mix")`

func (c *client) recordings(ctx context.Context, title, artist string, studio bool) ([]mbRecording, error) {
	q := "recording:" + phrase(title) + " AND artist:" + phrase(artist)
	if studio {
		q += studioFilter
	}
	var out struct {
		Recordings []mbRecording `json:"recordings"`
	}
	if err := c.searchRetrying(ctx, "recording", q, &out); err != nil {
		return nil, err
	}
	return out.Recordings, nil
}

func (c *client) groups(ctx context.Context, album, artist string) ([]mbGroup, error) {
	q := "releasegroup:" + phrase(album) + " AND artist:" + phrase(artist)
	var out struct {
		Groups []mbGroup `json:"release-groups"`
	}
	if err := c.searchRetrying(ctx, "release-group", q, &out); err != nil {
		return nil, err
	}
	return out.Groups, nil
}

// searchRetrying is a search, asked again while MusicBrainz says it is busy.
func (c *client) searchRetrying(ctx context.Context, entity, q string, out any) error {
	for try := 0; ; try++ {
		err := c.search(ctx, entity, q, out)
		if errors.Is(err, errBusy) {
			if try < busyRetries {
				continue
			}
			logger.Debug("music", "musicbrainz stayed busy")
			return ErrUpstream
		}
		return err
	}
}

// search is one search, in its turn, decoded into out.
func (c *client) search(ctx context.Context, entity, q string, out any) error {
	if err := c.pace(ctx); err != nil {
		return err
	}
	u := c.mbURL + "/ws/2/" + entity + "/?" + url.Values{"query": {q}, "limit": {"10"}, "fmt": {"json"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.ua)
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			c.backOff(failBackoff)
			// The URL holds the song, which is not logged.
			logger.Warn("music", "musicbrainz request failed: %v", scrubErr(err))
		}
		return ErrUpstream
	}
	raw, rerr := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	res.Body.Close()
	if res.StatusCode == http.StatusServiceUnavailable || res.StatusCode == http.StatusTooManyRequests {
		wait := c.busyWait
		if n, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && n > 0 {
			wait = min(time.Duration(n)*time.Second, maxRetryAfter)
		}
		c.backOff(wait)
		return errBusy
	}
	if res.StatusCode != http.StatusOK {
		c.backOff(failBackoff)
		logger.Warn("music", "musicbrainz answered %d", res.StatusCode)
		return ErrUpstream
	}
	if rerr != nil || len(raw) > maxBody {
		return ErrUpstream
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Error != "" || json.Unmarshal(raw, out) != nil {
		// "The MusicBrainz web server is currently busy" can come back as a 200 too.
		c.backOff(c.busyWait)
		return errBusy
	}
	return nil
}

func (c *client) coverURL(groupID string) string {
	return c.caaURL + "/release-group/" + groupID + "/front-250"
}

func (c *client) hasCover(ctx context.Context, groupID string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.coverURL(groupID), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", c.ua)
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("music", "cover art archive request failed: %v", scrubErr(err))
		}
		return false, ErrUpstream
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	res.Body.Close()
	switch {
	case res.StatusCode == http.StatusOK || (res.StatusCode >= 300 && res.StatusCode < 400):
		return true, nil
	case res.StatusCode == http.StatusNotFound:
		return false, nil
	default:
		logger.Warn("music", "cover art archive answered %d", res.StatusCode)
		return false, ErrUpstream
	}
}

// scrubErr is an error's cause without the URL net/http wraps it in, which holds the song.
func scrubErr(err error) string {
	for {
		var ue *url.Error
		if !errors.As(err, &ue) || ue.Err == nil {
			break
		}
		err = ue.Err
	}
	return fmt.Sprint(err)
}
