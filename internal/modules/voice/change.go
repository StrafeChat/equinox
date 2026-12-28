package voice

// StateChange is event metadata, never part of a stored state or snapshot.
// Only joined and moved mean a new arrival. A fresh token for the same room
// changes session_id but does not count as a second arrival.
type StateChange struct {
	ArrivalID      string
	Reason         string
	PreviousRoomID int64
}

// Older origins send no reason. Treat snapshots and unknown values as updates,
// so backfilling an occupied room never triggers a join-to-create bot.
func (c StateChange) reason() string {
	switch c.Reason {
	case "joined", "moved", "reconnected", "self", "moderation", "permissions", "stage", "media":
		return c.Reason
	}
	return "updated"
}
