package spaces

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// A delete can win between reading the previous cover and updating the event.
type missingMirrorEvent struct{ *memEvents }

func (m missingMirrorEvent) UpdateEvent(context.Context, *SpaceEvent) (bool, error) {
	return false, nil
}

func TestMirrorReleasesReplacedCover(t *testing.T) {
	w := newEventWorld(t)
	w.fed.mirrors[rfSpace] = "origin.example"
	var mu sync.Mutex
	var deleted []string
	check := func(want ...string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(deleted, want) {
			t.Fatalf("deleted %v, want %v", deleted, want)
		}
	}
	neb := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodDelete {
			t.Errorf("unexpected %s", req.Method)
		}
		mu.Lock()
		deleted = append(deleted, req.URL.Path)
		mu.Unlock()
		rw.WriteHeader(http.StatusNoContent)
	}))
	defer neb.Close()
	w.svc.cfg.Nebula.BaseURL = neb.URL
	w.svc.cfg.Nebula.PublicURL = "https://files.example"
	w.svc.cfg.Nebula.UploadSecret = "test"
	path := "/v1/" + eventCoverPrefix(rfSpace)
	first := path + "banner-0123456789abcdef.png"
	second := path + "banner-abcdef0123456789.jpg"
	base := SpaceEvent{SpaceID: rfSpace, ID: 7, Title: "Film night", StartAt: w.now.Add(time.Hour), EndAt: w.now.Add(2 * time.Hour), Timezone: "UTC", Location: "the park", CreatedAt: w.now}
	apply := func(rev int, cover string) {
		t.Helper()
		e := base
		e.Cover = cover
		e.UpdatedAt = w.now.Add(time.Duration(rev) * time.Second)
		if err := w.svc.ApplyMirrorEvent(context.Background(), &e); err != nil {
			t.Fatal(err)
		}
	}
	local := w.svc.cfg.Nebula.PublicURL
	apply(1, local+first)
	apply(2, local+first)
	apply(1, "")
	w.svc.events = missingMirrorEvent{w.ev}
	apply(3, local+second)
	w.svc.events = w.ev
	check()
	apply(3, local+second)
	apply(3, local+second)
	apply(4, "https://other.example"+first)
	apply(5, "")
	check(first, second)

	// Two events can name the same local object through different base URLs.
	shared := path + "banner-1234567890abcdef.webp"
	apply(6, local+shared)
	base.ID = 8
	apply(1, neb.URL+shared)
	apply(2, "")
	check(first, second)
	base.ID = 7
	apply(7, "")
	check(first, second, shared)
}
