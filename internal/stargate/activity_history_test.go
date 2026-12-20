package stargate

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type recordedPlay struct {
	name  string
	start bool
}

type fakeHistory struct {
	mu  sync.Mutex
	got []recordedPlay
	ch  chan struct{}
}

func (f *fakeHistory) Record(_ context.Context, _ int64, a auth.Activity, start bool) {
	f.mu.Lock()
	f.got = append(f.got, recordedPlay{a.Name, start})
	f.mu.Unlock()
	f.ch <- struct{}{}
}

func (f *fakeHistory) wait(t *testing.T, n int) []recordedPlay {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-f.ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("got %d of %d records", i, n)
		}
	}
	select {
	case <-f.ch:
		t.Fatal("more records than expected")
	case <-time.After(50 * time.Millisecond):
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]recordedPlay(nil), f.got...)
	f.got = nil
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func TestNoteActivityChange(t *testing.T) {
	f := &fakeHistory{ch: make(chan struct{}, 16)}
	SetActivityHistory(f)
	defer SetActivityHistory(nil)
	a := &auth.Activity{Type: auth.ActivityTypePlaying, Name: "A", StartedAt: 1}
	b := &auth.Activity{Type: auth.ActivityTypePlaying, Name: "B", StartedAt: 2}

	noteActivityChange(1, nil, a)
	if got := f.wait(t, 1); got[0] != (recordedPlay{"A", true}) {
		t.Fatalf("start: %+v", got)
	}
	noteActivityChange(1, a, b)
	if got := f.wait(t, 2); got[0] != (recordedPlay{"A", false}) || got[1] != (recordedPlay{"B", true}) {
		t.Fatalf("switch: %+v", got)
	}
	noteActivityChange(1, b, nil)
	if got := f.wait(t, 1); got[0] != (recordedPlay{"B", false}) {
		t.Fatalf("stop: %+v", got)
	}
	noteActivityChange(1, a, a)
	f.wait(t, 0)
	restarted := &auth.Activity{Type: a.Type, Name: "A", StartedAt: 99}
	noteActivityChange(1, a, restarted)
	if got := f.wait(t, 1); got[0] != (recordedPlay{"A", false}) {
		t.Fatalf("restart: %+v", got)
	}
}
