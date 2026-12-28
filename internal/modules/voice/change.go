package voice

// ChangeReason describes why a VOICE_STATE_UPDATE was published, not whether the
// media connection is up. Only Joined and the destination half of Moved are entries.
type ChangeReason string

const (
	Joined  ChangeReason = "joined"
	Left    ChangeReason = "left"
	Moved   ChangeReason = "moved"
	Updated ChangeReason = "updated"
	Synced  ChangeReason = "synced" // snapshot or legacy peer; never assume a new join
)

// StateChange is transient event metadata, never written into a cached voice state.
// PreviousRoomID is local to this instance and must be visibility-filtered before delivery.
type StateChange struct {
	Reason         ChangeReason
	ChangedFields  []string
	PreviousRoomID int64
}

func updateBetween(old, next *State) StateChange {
	c := StateChange{Reason: Updated}
	add := func(changed bool, field string) {
		if changed {
			c.ChangedFields = append(c.ChangedFields, field)
		}
	}
	add(old.SelfMute != next.SelfMute, "self_mute")
	add(old.SelfDeaf != next.SelfDeaf, "self_deaf")
	add(old.Mute != next.Mute, "mute")
	add(old.Deaf != next.Deaf, "deaf")
	add(old.SelfVideo != next.SelfVideo, "self_video")
	add(old.SelfStream != next.SelfStream, "self_stream")
	add(old.Connected != next.Connected, "connected")
	add(old.Suppress != next.Suppress, "suppress")
	add(old.Priority != next.Priority, "priority_speaker")
	add(old.Speaker != next.Speaker, "speaker")
	add(old.Invited != next.Invited, "invited_to_speak")
	add(!sameTime(old.HandRaisedAt, next.HandRaisedAt), "hand_raised_at")
	add(old.SessionID != next.SessionID, "session_id")
	return c
}
