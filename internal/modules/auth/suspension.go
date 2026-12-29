package auth

import (
	"context"
	"sync/atomic"
)

// SuspensionCheck reports whether this instance's administrators blocked an account of another
// instance here.
type SuspensionCheck func(ctx context.Context, u *User) bool

var suspensions atomic.Pointer[SuspensionCheck]

// SetSuspensions wires the check at startup; it stays unset without federation.
func SetSuspensions(f SuspensionCheck) {
	if f == nil {
		suspensions.Store(nil)
		return
	}
	suspensions.Store(&f)
}

// Suspended reports whether u, an account of another instance, is blocked on this one. An account
// of this instance never is: a ban ends its sessions instead.
func Suspended(ctx context.Context, u *User) bool {
	if u == nil || !u.IsRemote() {
		return false
	}
	f := suspensions.Load()
	return f != nil && (*f)(ctx, u)
}
