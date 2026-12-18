//go:build !regionalfault

package messages

// Fault injection is absent from ordinary API builds.
func regionalMutationBarrier(operation string, roomID, messageID int64) {}
