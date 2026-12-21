package stargate

import (
	"context"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/safego"
)

// A song reported without art (Windows' media controls hand over the picture, never an
// address) gets its cover from the instance's own lookup (internal/modules/music). The
// song's worker reads the lookup's cache before it writes, so a song already known goes out
// with its cover at once; one that is not goes out without, and the cover follows when the
// lookup lands - if the connection is still on that song - as one more write of the slot.

// songArtTimeout bounds one lookup made off the worker: MusicBrainz is paced to a request a
// second and sheds load at busy times, so a lookup may wait its turn. One that fails is
// tried once more songArtRetryAfter later, if the connection is still on the song.
var (
	songArtTimeout    = 40 * time.Second
	songArtRetryAfter = time.Minute
)

// SongArtResult is a lookup's answer: the cover's address and, when the song came without
// one and the release is an album, its title.
type SongArtResult struct {
	Art   string
	Album string
}

// SongArtFinder finds covers. Cached answers from the cache alone; known is false when it
// has nothing on the song, and Find would ask.
type SongArtFinder interface {
	Cached(ctx context.Context, title, artist, album string) (r SongArtResult, known bool)
	Find(ctx context.Context, title, artist, album string) (SongArtResult, error)
}

var (
	songArtMu sync.RWMutex
	songArt   SongArtFinder
)

// SetSongArt installs the cover lookup (nil turns it off).
func SetSongArt(f SongArtFinder) {
	songArtMu.Lock()
	songArt = f
	songArtMu.Unlock()
}

func currentSongArt() SongArtFinder {
	songArtMu.RLock()
	defer songArtMu.RUnlock()
	return songArt
}

// needsArt reports whether a report is a song the lookup could give a cover.
func needsArt(r *activityReport) bool {
	return r.act != nil && r.act.Type == auth.ActivityTypeListening && r.act.Art == "" && r.act.Artist != ""
}

// withArt is a copy of a song with what a lookup found: the art, and the album only when
// the song had none.
func withArt(act auth.Activity, res SongArtResult) auth.Activity {
	act.Art = res.Art
	if act.Album == "" {
		act.Album = res.Album
	}
	return act
}

// fillSongArt runs on the worker, before the write of a song with no art: from the cache, the
// cover goes into this write; otherwise a lookup starts in the background. It returns the
// activity to write and whether it differs from the one reported.
func (c *Client) fillSongArt(a *clientActivity, r activityReport) (*auth.Activity, bool) {
	f := currentSongArt()
	if f == nil || !needsArt(&r) {
		return r.act, false
	}
	res, known := f.Cached(context.Background(), r.act.Name, r.act.Artist, r.act.Album)
	if known {
		if res.Art == "" {
			return r.act, false
		}
		filled := withArt(*r.act, res)
		return &filled, true
	}
	reported := r.act
	safego.Go("stargate", func() { c.lookupSongArt(a, f, reported) })
	return r.act, false
}

// lookupSongArt asks the finder about a song and, if the connection still shows exactly that
// song as reported, queues it again with its cover.
func (c *Client) lookupSongArt(a *clientActivity, f SongArtFinder, reported *auth.Activity) {
	var res SongArtResult
	for try := 0; ; try++ {
		ctx, cancel := context.WithTimeout(context.Background(), songArtTimeout)
		r, err := f.Find(ctx, reported.Name, reported.Artist, reported.Album)
		cancel()
		if err == nil {
			res = r
			break
		}
		// The song is not logged; it is tried again when it is next played.
		logger.Debug("stargate", "album art lookup failed: user_id=%d: %v", c.userID, err)
		if try > 0 {
			return
		}
		time.Sleep(songArtRetryAfter)
		a.mu.Lock()
		still := c.stillOnSongLocked(a, reported)
		a.mu.Unlock()
		if !still {
			return
		}
	}
	if res.Art == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !c.stillOnSongLocked(a, reported) || a.stale || a.pending != nil {
		return // something newer is on its way
	}
	filled := withArt(*reported, res)
	a.pending = &activityReport{act: &filled, at: a.currentAt, shown: true, reported: reported}
	c.kickActivityLocked(a)
}

// stillOnSongLocked reports whether the connection still shows exactly that song as
// reported, with no cover yet. Caller holds a.mu.
func (c *Client) stillOnSongLocked(a *clientActivity, reported *auth.Activity) bool {
	return !a.closed && a.current == reported && a.reported == nil
}
