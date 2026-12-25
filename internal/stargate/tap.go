package stargate

import "sync/atomic"

// Published is an event as this process sends it out: on UserID's own channel, or on that of the
// room or space in Scope when it is 0. Data is not to be changed.
type Published struct {
	Type   string
	UserID int64
	Scope  Scope
	Data   any
}

var tap atomic.Pointer[func(*Published)]

// SetTap has f hear every scoped event this process publishes to a room, a space or one user,
// once, before it goes out. f runs on the publisher's goroutine and must not wait for anything.
// It is how a bot without a connection is reached (modules/endpoints).
func SetTap(f func(*Published)) { tap.Store(&f) }
