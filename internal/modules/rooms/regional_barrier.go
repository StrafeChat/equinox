//go:build !regionalfault

package rooms

// Fault injection is absent from ordinary API builds.
func regionalReadBarrier(roomID, messageID int64) {}
