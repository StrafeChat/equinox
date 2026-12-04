package timing

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Phases are named, repeated names add up, and the header ends with the total; outside a
// recorded request marking does nothing.
func TestPhases(t *testing.T) {
	Mark(context.Background(), "nothing") // no recorder: no panic
	r := New()
	ctx := With(context.Background(), r)
	time.Sleep(2 * time.Millisecond)
	Mark(ctx, "db")
	Time(ctx, "peer", func() { time.Sleep(time.Millisecond) })
	Time(ctx, "peer", func() { time.Sleep(time.Millisecond) })
	spans := r.Spans()
	if len(spans) != 2 || spans[0].Name != "db" || spans[0].Dur < 2*time.Millisecond || spans[1].Name != "peer" || spans[1].Dur < 2*time.Millisecond {
		t.Fatalf("spans %+v", spans)
	}
	h := r.Header()
	if !strings.HasPrefix(h, "db;dur=") || !strings.Contains(h, ", peer;dur=") || !strings.Contains(h, ", total;dur=") {
		t.Fatalf("header %q", h)
	}
	if s := r.Summary(); !strings.HasPrefix(s, "db=") || !strings.Contains(s, " peer=") {
		t.Fatalf("summary %q", s)
	}
}
