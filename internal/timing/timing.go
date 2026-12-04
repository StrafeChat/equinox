// Package timing records where a request spends its time, phase by phase, so a slow request
// can be explained from the outside: the API sends the phases as a Server-Timing header
// (browsers show it in the network panel's Timing tab) and logs any request slower than
// SlowRequest with them. Phase names say what was done ("db_insert", "keys_remote"), never
// whose data - the header goes to the caller, who already knows that.
package timing

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

type ctxKey struct{}

// Span is one phase and how long it took.
type Span struct {
	Name string
	Dur  time.Duration
}

// Recorder collects a request's phases. Safe for concurrent use.
type Recorder struct {
	mu    sync.Mutex
	start time.Time
	last  time.Time
	spans []Span
}

// New starts a recorder now.
func New() *Recorder {
	now := time.Now()
	return &Recorder{start: now, last: now}
}

// With returns ctx carrying r.
func With(ctx context.Context, r *Recorder) context.Context {
	return context.WithValue(ctx, ctxKey{}, r)
}

func from(ctx context.Context) *Recorder {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(ctxKey{}).(*Recorder)
	return r
}

// Mark ends the phase that ran since the previous mark (or the start) and names it. A no-op
// outside a recorded request (background work, tests).
func Mark(ctx context.Context, name string) {
	r := from(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.add(name, now.Sub(r.last))
	r.last = now
}

// Time runs fn as its own named phase, for work that runs alongside others.
func Time(ctx context.Context, name string, fn func()) {
	r := from(ctx)
	if r == nil {
		fn()
		return
	}
	start := time.Now()
	fn()
	r.mu.Lock()
	r.add(name, time.Since(start))
	r.mu.Unlock()
}

// add sums a repeated name (a phase run per item) into one span. Callers hold mu.
func (r *Recorder) add(name string, d time.Duration) {
	for i := range r.spans {
		if r.spans[i].Name == name {
			r.spans[i].Dur += d
			return
		}
	}
	if len(r.spans) < 32 {
		r.spans = append(r.spans, Span{Name: name, Dur: d})
	}
}

// Elapsed is the time since the request started.
func (r *Recorder) Elapsed() time.Duration { return time.Since(r.start) }

// Spans is a copy of the phases so far.
func (r *Recorder) Spans() []Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Span(nil), r.spans...)
}

// Header is the Server-Timing value: each phase, then the total.
func (r *Recorder) Header() string {
	var b strings.Builder
	for _, s := range r.Spans() {
		fmt.Fprintf(&b, "%s;dur=%.1f, ", s.Name, float64(s.Dur.Microseconds())/1000)
	}
	fmt.Fprintf(&b, "total;dur=%.1f", float64(r.Elapsed().Microseconds())/1000)
	return b.String()
}

// Summary is the phases in a log line's form: "db_insert=12ms keys_remote=2.4s".
func (r *Recorder) Summary() string {
	parts := make([]string, 0, 8)
	for _, s := range r.Spans() {
		parts = append(parts, s.Name+"="+s.Dur.Round(100*time.Microsecond).String())
	}
	return strings.Join(parts, " ")
}
