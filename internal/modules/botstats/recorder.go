// Package botstats counts what a bot's owner needs to run it: how often its commands are used
// and answered, which of its requests are refused, when it loses its connection, and how many
// spaces it is in. Totals per day and nothing else: no ids of people, spaces, rooms or messages
// are ever stored, and the totals go after 91 days.
package botstats

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

// What is counted, and what name says there.
const (
	KindCommand    = "command"    // a command given to the bot; its name
	KindAnswered   = "answered"   // of those, the ones it answered; the command's name
	KindMissed     = "missed"     // a command nobody got to use because the bot was offline; its name
	KindPress      = "press"      // a button, menu or form
	KindFrom       = "from"       // where commands and presses were made; the space's instance, "" for this one
	KindRequest    = "request"    // a request to the API; "ok", or the status that refused it
	KindConnect    = "connect"    // a gateway connection
	KindDisconnect = "disconnect" // one that ended; stargate.End*

	kindSpaces  = "spaces"  // spaces it is in, by instance
	kindMembers = "members" // people in those, by instance
)

const (
	flushEvery = 30 * time.Second
	// maxNames bounds what one bot can make the instance keep about a day. Past it a name is
	// counted under "".
	maxNames = 300
)

type key struct {
	bot  int64
	day  string
	kind string
	name string
}

type total struct {
	n     int64
	dirty bool
}

type botDay struct {
	bot int64
	day string
}

// Recorder adds up in memory and writes the totals now and then: a process that dies loses at
// most the last half minute. The nil Recorder counts nothing.
type Recorder struct {
	store  Store
	writer string
	now    func() time.Time

	mu     sync.Mutex
	totals map[key]*total
	names  map[botDay]int
}

func NewRecorder(store Store) *Recorder {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return &Recorder{store: store, writer: hex.EncodeToString(b), now: time.Now, totals: map[key]*total{}, names: map[botDay]int{}}
}

func dayOf(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func (r *Recorder) Add(botID int64, kind, name string) {
	if r != nil {
		r.AddOn(r.now(), botID, kind, name)
	}
}

// AddOn counts something on the day of at: an answer belongs to the day its command was used.
// A day before yesterday is over; its totals are no longer in memory to add to.
func (r *Recorder) AddOn(at time.Time, botID int64, kind, name string) {
	if r == nil {
		return
	}
	day := dayOf(at)
	if day < dayOf(r.now().Add(-24*time.Hour)) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k := key{botID, day, kind, name}
	t := r.totals[k]
	if t == nil {
		bd := botDay{botID, day}
		if r.names[bd] >= maxNames && name != "" {
			k.name = ""
			t = r.totals[k]
		}
		if t == nil {
			t = &total{}
			r.totals[k] = t
			r.names[bd]++
		}
	}
	t.n++
	t.dirty = true
}

// Request counts one request a bot made, by the status it got.
func (r *Recorder) Request(botID int64, status int) {
	name := "ok"
	if status >= 400 {
		name = strconv.Itoa(status)
	}
	r.Add(botID, KindRequest, name)
}

// Connection counts a gateway connection that opened (ended is "") or ended.
func (r *Recorder) Connection(botID int64, ended string) {
	if ended == "" {
		r.Add(botID, KindConnect, "")
	} else {
		r.Add(botID, KindDisconnect, ended)
	}
}

// Start writes the totals until ctx ends. Flush once more after that.
func (r *Recorder) Start(ctx context.Context) {
	if r == nil {
		return
	}
	safego.Go("botstats", func() {
		t := time.NewTicker(flushEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.Flush(ctx)
			}
		}
	})
}

// Flush writes what changed since the last one. What cannot be written is tried again next time.
func (r *Recorder) Flush(ctx context.Context) {
	if r == nil {
		return
	}
	oldest := dayOf(r.now().Add(-24 * time.Hour))
	var rows []Row
	r.mu.Lock()
	for k, t := range r.totals {
		switch {
		case t.dirty:
			t.dirty = false
			rows = append(rows, Row{BotID: k.bot, Day: k.day, Kind: k.kind, Name: k.name, Writer: r.writer, Count: t.n})
		case k.day < oldest:
			delete(r.totals, k)
			delete(r.names, botDay{k.bot, k.day})
		}
	}
	r.mu.Unlock()
	for i, row := range rows {
		err := r.store.Put(ctx, &row)
		if err == nil {
			continue
		}
		logger.Err("botstats", err, map[string]any{"stage": "flush", "left": len(rows) - i})
		r.mu.Lock()
		for _, left := range rows[i:] {
			if t := r.totals[key{left.BotID, left.Day, left.Kind, left.Name}]; t != nil {
				t.dirty = true
			}
		}
		r.mu.Unlock()
		return
	}
}
