package stargate

import (
	"context"
	"sync"
	"testing"
	"time"
)

// fakeArt is a SongArtFinder: known songs answer from "cache", the rest wait for release.
type fakeArt struct {
	mu      sync.Mutex
	cache   map[string]SongArtResult
	release chan struct{}
	finds   int
}

func (f *fakeArt) Cached(_ context.Context, title, _, _ string) (SongArtResult, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.cache[title]
	return r, ok
}

func (f *fakeArt) Find(ctx context.Context, title, _, _ string) (SongArtResult, error) {
	f.mu.Lock()
	f.finds++
	f.mu.Unlock()
	select {
	case <-f.release:
	case <-ctx.Done():
		return SongArtResult{}, ctx.Err()
	}
	r := SongArtResult{Art: "https://coverartarchive.org/release-group/x/front-250", Album: "Found Album"}
	f.mu.Lock()
	f.cache[title] = r
	f.mu.Unlock()
	return r, nil
}

func useSongArt(t *testing.T, f SongArtFinder) {
	t.Helper()
	prev := currentSongArt()
	SetSongArt(f)
	t.Cleanup(func() { SetSongArt(prev) })
}

func songOf(t *testing.T, userID int64) (art, album string) {
	t.Helper()
	for _, a := range ActivitiesOf(context.Background(), userID) {
		if a.Type == "listening" {
			return a.Art, a.Album
		}
	}
	t.Fatal("no song")
	return "", ""
}

// A song the cache knows goes out with its cover in the same write; one it does not goes
// out without, and the cover follows when the lookup lands. The same song reported again
// (as the desktop does) writes nothing more.
func TestSongArtFilledByLookup(t *testing.T) {
	store := &countingStore{MemoryActivityStore: NewMemoryActivityStore()}
	useActivityStore(t, store)
	art := &fakeArt{cache: map[string]SongArtResult{"Known": {Art: "https://coverartarchive.org/a", Album: "Cached Album"}}, release: make(chan struct{})}
	useSongArt(t, art)
	n := &recNotifier{}
	h := newActivityHub(t, n)
	c := newClient(h, nil, 1, 0)
	now := time.Now().UnixMilli()

	c.handleActivity(frame(listening("Known", "Artist", now, 0)))
	settle(t, c)
	if a, al := songOf(t, 1); a != "https://coverartarchive.org/a" || al != "Cached Album" {
		t.Fatalf("cached: %q %q", a, al)
	}
	writes := store.count()
	c.handleActivity(frame(listening("Known", "Artist", now, 0)))
	settle(t, c)
	if store.count() != writes {
		t.Error("the same song reported again was written again")
	}

	// Not in the cache: written without art first.
	c.handleActivity(frame(listening("New", "Artist", now, 0)))
	settle(t, c)
	if a, _ := songOf(t, 1); a != "" {
		t.Fatalf("art before the lookup landed: %q", a)
	}
	before := n.count(1)
	close(art.release)
	waitFor(t, "the looked-up cover", func() bool {
		for _, a := range ActivitiesOf(context.Background(), 1) {
			if a.Art != "" && a.Name == "New" {
				return true
			}
		}
		return false
	})
	settle(t, c)
	if n.count(1) <= before {
		t.Error("the cover was not published")
	}
	writes = store.count()
	c.handleActivity(frame(listening("New", "Artist", now, 0)))
	settle(t, c)
	if store.count() != writes {
		t.Error("re-report after the lookup was written again")
	}
	// A song with an album keeps it.
	c.handleActivity([]byte(`{"op":9,"d":{"activities":[{"type":"listening","name":"Known","artist":"Artist","album":"Mine"}]}}`))
	settle(t, c)
	if _, al := songOf(t, 1); al != "Mine" {
		t.Errorf("album replaced: %q", al)
	}
}

// A lookup that lands after the song changed does nothing.
func TestSongArtLateLookupDropped(t *testing.T) {
	useActivityStore(t, NewMemoryActivityStore())
	art := &fakeArt{cache: map[string]SongArtResult{}, release: make(chan struct{})}
	useSongArt(t, art)
	h := newActivityHub(t, &recNotifier{})
	c := newClient(h, nil, 1, 0)
	now := time.Now().UnixMilli()

	c.handleActivity(frame(listening("First", "Artist", now, 0)))
	settle(t, c)
	c.handleActivity(frame(listening("Second", "Artist", now, 0)))
	settle(t, c)
	close(art.release)
	waitFor(t, "both lookups", func() bool {
		art.mu.Lock()
		defer art.mu.Unlock()
		return len(art.cache) == 2
	})
	// Second's lookup applies; First's must not have replaced it.
	waitFor(t, "second's cover", func() bool {
		for _, a := range ActivitiesOf(context.Background(), 1) {
			if a.Name == "Second" && a.Art != "" {
				return true
			}
		}
		return false
	})
	settle(t, c)
	acts := ActivitiesOf(context.Background(), 1)
	if len(acts) != 1 || acts[0].Name != "Second" {
		t.Fatalf("got %+v", acts)
	}
}
