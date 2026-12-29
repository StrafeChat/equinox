package rooms

import (
	"github.com/gocql/gocql"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// RoomType discriminator for polymorphic rooms.
const (
	TypePM          = 1
	TypeGroupPM     = 2
	TypeSpaceText   = 3
	TypeSpaceVoice  = 4
	TypeRoomSection = 5
	TypeThread      = 6
	// TypeForum is a space room of posts (Discord's forum channel): each post is a public
	// thread (TypeThread) whose parent is the forum, and the forum has no messages of its own.
	// Its settings are Room.Forum; a post's own are Room.Post. See forum.go.
	TypeForum = 7
	// TypeLink is a space room whose only content is a URL (Fluxer's link channel): it sits in
	// the room list like any other room, opens LinkURL when clicked, and has no messages.
	TypeLink = 8
)

// IsSpaceChannel reports whether a room type is one of a space's channels - what a section
// can hold, the room list orders and moves, and what can follow its section's permissions.
func IsSpaceChannel(t int) bool {
	return t == TypeSpaceText || t == TypeSpaceVoice || t == TypeForum || t == TypeLink
}

// NotifyMode is a per-user, per-room override of the client's global notification
// default for that room type - mirrors Discord's per-channel notification setting.
const (
	NotifyModeDefault  = 0
	NotifyModeAll      = 1
	NotifyModeMentions = 2
	NotifyModeNone     = 3
)

// ValidNotifyMode reports whether v is one of the NotifyMode constants.
func ValidNotifyMode(v int) bool {
	return v >= NotifyModeDefault && v <= NotifyModeNone
}

// Room is a polymorphic container: PM, Group PM, Space text/voice, room section, or thread.
// For TypeGroupPM, CreatorID is the user who created the group (only they can remove members or rename).
// E2EEEnabled: when false, messages are stored as plaintext. For PM/GroupPM nil/true = E2EE on (default).
// For space rooms (TypeSpaceText, TypeSpaceVoice), E2EE is off by default (scale; a future space-scale
// E2EE protocol, e.g. MLS or sender-keys-style for thousands of members, could be added later).
type Room struct {
	LastMessageRevision *gocql.UUID `db:"last_message_revision" json:"-"`
	ID                  int64       `db:"id" json:"id"`
	Type                int         `db:"type" json:"type"`
	SpaceID             *int64      `db:"space_id" json:"space_id,omitempty"`
	ParentID            *int64      `db:"parent_id" json:"parent_id,omitempty"`
	Name                string      `db:"name" json:"name,omitempty"`
	Topic               string      `db:"topic" json:"topic,omitempty"`
	SlowmodeSeconds     int         `db:"slowmode_seconds" json:"slowmode_seconds,omitempty"`
	Position            int         `db:"position" json:"position"`
	CreatorID           int64       `db:"creator_id" json:"creator_id,omitempty"`
	E2EEEnabled         *bool       `db:"e2ee_enabled" json:"e2ee_enabled,omitempty"`
	// PermissionsSynced: a space text/voice channel follows its parent section's permission
	// overrides (Discord category sync) instead of its own. Resolved at read time, so editing
	// the section updates every synced channel without copying. Nil/false = not synced.
	PermissionsSynced *bool  `db:"permissions_synced" json:"permissions_synced,omitempty"`
	LastMessageID     *int64 `db:"last_message_id" json:"last_message_id,omitempty"`
	// Voice rooms only. UserLimit caps how many people can be connected at once (0 =
	// unlimited; members with Move Members bypass it, as on Discord). Bitrate is the
	// audio bitrate clients publish at, in bits per second (0 = DefaultVoiceBitrate).
	UserLimit int `db:"user_limit" json:"user_limit,omitempty"`
	Bitrate   int `db:"bitrate" json:"bitrate,omitempty"`
	// Stage marks a space voice room as a stage room (Discord's stage channel): only the people
	// a moderator brought on stage may speak or share video, everyone else listens and can
	// raise a hand. Set when the room is created and never changed. See voice/stage.go.
	Stage *bool `db:"stage" json:"stage,omitempty"`
	// AgeRestricted marks a space's room as for adults only; a thread is as its room is, and a
	// space can be so as a whole. spaces/age.go keeps younger people out.
	AgeRestricted *bool `db:"age_restricted" json:"age_restricted,omitempty"`
	// Spoiler: clients say what the room is about and ask before opening it. It keeps nobody out.
	Spoiler *bool `db:"spoiler" json:"spoiler,omitempty"`
	// RetentionDays: messages older than this are deleted (retention.go); 0 follows the space,
	// RetentionKeep keeps everything. RetentionAt is when it was last changed.
	RetentionDays int        `db:"retention_days" json:"retention_days,omitempty"`
	RetentionAt   *time.Time `db:"retention_at" json:"-"`
	// Thread state (TypeThread only; see the threads module). A thread is a room inside a
	// space text channel: ParentID is that channel and CreatorID its owner. A public thread
	// is visible to whoever can view the channel, a private one to its members
	// (thread_members) and Manage Threads holders. An archived thread leaves the active list
	// and takes no writes but a plain message, which unarchives it; a locked one takes nothing
	// from members without Manage Threads. ThreadStarterMessageID is set when the thread was
	// started from a message - it is also the thread's own id, as on Discord.
	ThreadArchived         *bool      `db:"thread_archived" json:"thread_archived,omitempty"`
	ThreadArchivedAt       *time.Time `db:"thread_archived_at" json:"thread_archived_at,omitempty"`
	ThreadAutoArchiveMin   int        `db:"thread_auto_archive_minutes" json:"thread_auto_archive_minutes,omitempty"`
	ThreadLocked           *bool      `db:"thread_locked" json:"thread_locked,omitempty"`
	ThreadPrivate          *bool      `db:"thread_private" json:"thread_private,omitempty"`
	ThreadInvitable        *bool      `db:"thread_invitable" json:"thread_invitable,omitempty"`
	ThreadLastActiveAt     *time.Time `db:"thread_last_active_at" json:"thread_last_active_at,omitempty"`
	ThreadStarterMessageID *int64     `db:"thread_starter_message_id" json:"thread_starter_message_id,omitempty"`
	// Announcement marks a space text room as an announcement room (Discord's announcement
	// channel): other spaces follow it, and a message reaches them only when someone publishes
	// it. Plaintext only - it and E2EE refuse each other. See internal/modules/announcements.
	Announcement *bool `db:"announcement" json:"announcement,omitempty"`
	// LinkURL is a link room's destination (TypeLink only).
	LinkURL string `db:"link_url" json:"link_url,omitempty"`
	// Forum is a forum room's settings (TypeForum only); Post a forum post's own data (a
	// thread whose parent is a forum). Both are stored as JSON text (forum.go).
	Forum     *ForumSettings `db:"forum" json:"forum,omitempty"`
	Post      *PostInfo      `db:"post" json:"post,omitempty"`
	CreatedAt time.Time      `db:"created_at" json:"created_at"`
	UpdatedAt time.Time      `db:"updated_at" json:"updated_at"`
}

// IsAnnouncement reports whether the room is an announcement room.
func (r *Room) IsAnnouncement() bool {
	return r != nil && r.Type == TypeSpaceText && r.Announcement != nil && *r.Announcement
}

// IsAgeRestricted reports whether the room itself is marked, which its space or a thread's room may
// be instead.
func (r *Room) IsAgeRestricted() bool {
	return r != nil && r.AgeRestricted != nil && *r.AgeRestricted
}

// IsSpoiler reports whether the room itself is a spoiler room; a thread is one when its room is.
func (r *Room) IsSpoiler() bool {
	return r != nil && r.Spoiler != nil && *r.Spoiler
}

// IsStage reports whether the room is a stage room.
func (r *Room) IsStage() bool {
	return r != nil && r.Type == TypeSpaceVoice && r.Stage != nil && *r.Stage
}

// Voice room setting bounds. Bitrates are Opus-sensible: 8 kbps is barely intelligible,
// 384 kbps is beyond what Opus voice benefits from (Discord's ceiling is the same).
const (
	DefaultVoiceBitrate = 64_000
	MinVoiceBitrate     = 8_000
	MaxVoiceBitrate     = 384_000
	MaxVoiceUserLimit   = 99
)

// IsVoice reports whether the room carries voice/video (space voice rooms, and PMs and
// group PMs, which can run a call).
func (r *Room) IsVoice() bool {
	return r != nil && (r.Type == TypeSpaceVoice || r.Type == TypePM || r.Type == TypeGroupPM)
}

// E2EEOn reports whether the room's content is end-to-end encrypted, resolving a null
// e2ee_enabled column to the default for its kind: PMs and group PMs are encrypted unless
// turned off, and a space's rooms (text, voice, threads) are plaintext unless turned on.
// Every wire form of e2ee_enabled goes through here so READY, GET /rooms and the room
// events cannot disagree with messages.roomE2EEOff about which column a send must fill.
func (r *Room) E2EEOn() bool {
	if r == nil {
		return false
	}
	if r.E2EEEnabled != nil {
		return *r.E2EEEnabled
	}
	return r.SpaceID == nil
}

// Participant is a minimal user for room display.
type Participant struct {
	ID          string              `json:"id"`
	Username    string              `json:"username"`
	DisplayName string              `json:"display_name"`
	Avatar      string              `json:"avatar,omitempty"`
	Banner      string              `json:"banner,omitempty"`
	Bio         string              `json:"bio,omitempty"`
	AboutMe     string              `json:"about_me,omitempty"`
	PublicFlags int                 `json:"public_flags"`
	Bot         bool                `json:"bot,omitempty"`
	System      bool                `json:"system,omitempty"`
	Presence    auth.PublicPresence `json:"presence"`
	// Federation (only when this instance has a domain): the user's home instance and the
	// id it knows them by. Clients build the E2EE identity @origin_id:home_domain from these.
	HomeDomain string `json:"home_domain,omitempty"`
	OriginID   string `json:"origin_id,omitempty"`
	// Deleted marks the placeholder of an account that no longer exists (deleted by an
	// instance administrator here, or by its home instance for a shadow): every profile
	// field is empty. A 1:1 PM keeps its deleted participant on purpose - without it the
	// other side's client would see a one-person PM and take it for their Notes room.
	Deleted bool `json:"deleted,omitempty"`
}

// Federation is a room's global identity: the (domain, id) of the instance that created
// it. Present on rooms that span instances so clients key Megolm sessions consistently.
type Federation struct {
	OriginDomain string `json:"origin_domain"`
	OriginID     string `json:"origin_id"`
}

// RoomWithParticipants extends Room with participant IDs and optional details.
type RoomWithParticipants struct {
	Room
	ParticipantIDs    []int64       `json:"recipients,omitempty"`
	Participants      []Participant `json:"participants,omitempty"`
	LastReadMessageID *int64        `json:"last_read_message_id,omitempty"`
	MentionCount      int           `json:"mention_count,omitempty"`
	Federation        *Federation   `json:"federation,omitempty"`
	// Muted/MutedUntil/NotifyMode are this user's own per-room notification settings -
	// see RoomRow.
	Muted      bool       `json:"muted,omitempty"`
	MutedUntil *time.Time `json:"muted_until,omitempty"`
	NotifyMode int        `json:"notify_mode,omitempty"`
}

// RoomRow is rooms_by_user row. MentionCount is the dead pre-counter-table column (see
// migrations/006_read_state.cql / 017_mentions.cql) - unused going forward, kept only so
// existing rows don't need a destructive migration. MentionCountBaseline is the real
// counter's value as of the last ack; the displayed count is GetMentionCount(...) minus this.
type RoomRow struct {
	UserID               int64      `db:"user_id"`
	RoomID               int64      `db:"room_id"`
	LastMessageID        *int64     `db:"last_message_id"`
	LastReadMessageID    *int64     `db:"last_read_message_id"`
	MentionCount         int        `db:"mention_count"`
	MentionCountBaseline *int64     `db:"mention_count_baseline"`
	JoinedAt             time.Time  `db:"joined_at"`
	Muted                bool       `db:"muted"`
	MutedUntil           *time.Time `db:"muted_until"`
	NotifyMode           int        `db:"notify_mode"`
}

// IsMuted reports whether the room is currently muted for this user - either indefinitely
// (Muted) or under a timed mute that hasn't expired yet (MutedUntil in the future). A timed
// mute past its expiry is treated as unmuted without any cleanup: this is checked lazily on
// every read, never written back.
func (r *RoomRow) IsMuted(now time.Time) bool {
	if r == nil {
		return false
	}
	if r.Muted {
		return true
	}
	return r.MutedUntil != nil && now.Before(*r.MutedUntil)
}

// DisplayMentionCount computes the user-facing mention count: the counter's raw total
// (from room_mention_counts) minus whatever it was at the last ack. Never negative.
func (r *RoomRow) DisplayMentionCount(rawTotal int) int {
	baseline := int64(0)
	if r != nil && r.MentionCountBaseline != nil {
		baseline = *r.MentionCountBaseline
	}
	count := int64(rawTotal) - baseline
	if count < 0 {
		return 0
	}
	return int(count)
}

// PMRoomsRow is pm_rooms lookup row.
type PMRoomsRow struct {
	UserAID   int64     `db:"user_a_id"`
	UserBID   int64     `db:"user_b_id"`
	RoomID    int64     `db:"room_id"`
	CreatedAt time.Time `db:"created_at"`
}

// RoomBySpaceRow is rooms_by_space row.
type RoomBySpaceRow struct {
	SpaceID   int64     `db:"space_id"`
	RoomID    int64     `db:"room_id"`
	Position  int       `db:"position"`
	CreatedAt time.Time `db:"created_at"`
}

// IsThread reports whether the room is a thread (see the threads module).
func (r *Room) IsThread() bool { return r != nil && r.Type == TypeThread }

// IsForumPost reports whether the room is a post in a forum room.
func (r *Room) IsForumPost() bool { return r != nil && r.Type == TypeThread && r.Post != nil }

// HasNoMessages reports whether the room never carries messages of its own: a section, a
// forum (its posts do) or a link room.
func (r *Room) HasNoMessages() bool {
	return r != nil && (r.Type == TypeRoomSection || r.Type == TypeForum || r.Type == TypeLink)
}

func (r *Room) ThreadIsArchived() bool {
	return r != nil && r.ThreadArchived != nil && *r.ThreadArchived
}
func (r *Room) ThreadIsLocked() bool  { return r != nil && r.ThreadLocked != nil && *r.ThreadLocked }
func (r *Room) ThreadIsPrivate() bool { return r != nil && r.ThreadPrivate != nil && *r.ThreadPrivate }

// ThreadIsInvitable reports whether members may add others to a private thread (default yes).
func (r *Room) ThreadIsInvitable() bool {
	return r != nil && (r.ThreadInvitable == nil || *r.ThreadInvitable)
}

// ThreadMember is a thread_members row.
type ThreadMember struct {
	RoomID   int64     `db:"room_id"`
	UserID   int64     `db:"user_id"`
	JoinedAt time.Time `db:"joined_at"`
}

// ThreadArchiveDue is a thread_archive_queue row: when a thread would auto-archive.
type ThreadArchiveDue struct {
	Bucket string
	DueAt  time.Time
	RoomID int64
}

// ThreadPatch is a partial update of a thread's settings; nil fields are left alone.
type ThreadPatch struct {
	Name               *string
	Archived           *bool
	Locked             *bool
	Invitable          *bool
	AutoArchiveMinutes *int
	SlowmodeSeconds    *int
	LastActiveAt       *time.Time
}
