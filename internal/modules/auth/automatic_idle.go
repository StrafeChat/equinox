package auth

import (
	"context"
	"sync"
)

// Automatic idle is a live overlay, never a saved status or a profile-cache entry.
// The binaries install the same Redis reader; lists are enriched in a batch so opening
// a large space does not make one extra round trip per member.
type AutomaticIdleReader func(context.Context, []int64) (map[int64]bool, error)

var automaticIdle struct {
	sync.RWMutex
	read AutomaticIdleReader
}

func SetAutomaticIdleReader(read AutomaticIdleReader) {
	automaticIdle.Lock()
	automaticIdle.read = read
	automaticIdle.Unlock()
}

func refreshAutomaticIdle(ctx context.Context, users []*User) {
	automaticIdle.RLock()
	read := automaticIdle.read
	automaticIdle.RUnlock()
	if read == nil {
		return
	}
	ids := make([]int64, 0, len(users))
	for _, u := range users {
		if u != nil {
			u.Presence.AutomaticIdle = false
			if !u.IsRemote() && !u.Bot && u.Presence.Online && (u.Presence.Status == "online" || u.Presence.Status == "" || u.Presence.Status == "offline") {
				ids = append(ids, u.ID)
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	idle, err := read(ctx, ids)
	if err != nil {
		return
	} // A presence hint cannot fail a profile or authentication read.
	for _, u := range users {
		if u != nil {
			u.Presence.AutomaticIdle = idle[u.ID]
		}
	}
}

func withAutomaticIdle(ctx context.Context, u *User) *User {
	refreshAutomaticIdle(ctx, []*User{u})
	return u
}

// CurrentPublicPresence refreshes a user held across a live-state transition (notably
// authentication before registering a new socket). It never mutates that user's snapshot.
func CurrentPublicPresence(ctx context.Context, user *User, forOthers bool) PublicPresence {
	if user == nil {
		return PublicPresence{Status: "offline"}
	}
	copy := *user
	withAutomaticIdle(ctx, &copy)
	return ToPublicPresence(copy.Presence, forOthers)
}
