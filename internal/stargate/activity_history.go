package stargate

import (
	"context"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/safego"
)

// Recent activity (internal/modules/games): what a connection reports is also handed to an
// ActivityHistory, which keeps it only for accounts that turned recent activity on. The
// gateway says when a game started on a connection, that it is still running (the hourly
// keepalive), and when it stopped (a clear, another game, or the socket gone); the history
// decides whether to keep anything. It runs off the connection's worker and never holds it up.

// ActivityHistory is told what a connection's user is playing.
type ActivityHistory interface {
	// Record: a is being played (start: it just started on this connection), or was until
	// just now.
	Record(ctx context.Context, userID int64, a auth.Activity, start bool)
}

const activityHistoryTimeout = 5 * time.Second

var (
	historyMu       sync.RWMutex
	activityHistory ActivityHistory
)

// SetActivityHistory installs the recent-activity recorder (nil: none).
func SetActivityHistory(h ActivityHistory) {
	historyMu.Lock()
	activityHistory = h
	historyMu.Unlock()
}

func currentActivityHistory() ActivityHistory {
	historyMu.RLock()
	defer historyMu.RUnlock()
	return activityHistory
}

// recordActivity hands one observation to the recorder in the background.
func recordActivity(userID int64, a auth.Activity, start bool) {
	h := currentActivityHistory()
	if h == nil {
		return
	}
	safego.Go("stargate", func() {
		ctx, cancel := context.WithTimeout(context.Background(), activityHistoryTimeout)
		defer cancel()
		h.Record(ctx, userID, a, start)
	})
}

// noteActivityChange tells the recorder about a connection going from prev to next: the
// game that stopped was played until now, the one that started has just started (the same
// game restarted counts as a new start time).
func noteActivityChange(userID int64, prev, next *auth.Activity) {
	switch {
	case prev != nil && next != nil && prev.Type == next.Type && prev.Name == next.Name:
		if prev.StartedAt != next.StartedAt {
			recordActivity(userID, *next, false)
		}
	default:
		if prev != nil {
			recordActivity(userID, *prev, false)
		}
		if next != nil {
			recordActivity(userID, *next, true)
		}
	}
}
