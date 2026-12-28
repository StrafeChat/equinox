package federation

import (
	"encoding/json"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// Wire types for /federation/v1. Ids are strings (snowflakes exceed 2^53), users are FIDs
// (@id:domain), rooms and messages are referenced by their origin identity.

// Profile is a user as one instance describes them to another. Carrying the profile
// with every reference means a receiver can create the shadow row without a round trip.
type Profile struct {
	FID         string `json:"fid"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Avatar      string `json:"avatar,omitempty"`
	Banner      string `json:"banner,omitempty"`
	Bio         string `json:"bio,omitempty"`
	AboutMe     string `json:"about_me,omitempty"`
	Pronouns    string `json:"pronouns,omitempty"`
	Bot         bool   `json:"bot,omitempty"`
	// Deleted marks an account that no longer exists (its home deleted it): every other
	// field but FID is empty. A receiver keeps the messages that name it and turns its
	// shadow into a tombstone - but only on the word of the account's own home; from a
	// third instance it is a hint, checked against the home (account_delete.go).
	Deleted bool `json:"deleted,omitempty"`
}

// EmojiRef describes a custom emoji an event uses, so an instance that has never seen
// the emoji's space can still render it (see content.go). The id is the emoji's own.
type EmojiRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Animated bool   `json:"animated,omitempty"`
}

type RoomRef struct {
	OriginDomain string `json:"origin_domain"`
	OriginRoomID string `json:"origin_room_id"`
}

type MessageRef struct {
	OriginDomain    string `json:"origin_domain"`
	OriginMessageID string `json:"origin_message_id"`
}

// RoomAnnounce: POST /rooms - the origin instance tells a peer about a new room some of
// its users are in. Idempotent on (origin_domain, origin_room_id).
type RoomAnnounce struct {
	Room         RoomRef   `json:"room"`
	Type         int       `json:"type"`
	Name         string    `json:"name,omitempty"`
	E2EEEnabled  bool      `json:"e2ee_enabled"`
	Creator      string    `json:"creator,omitempty"`
	Participants []Profile `json:"participants"`
}

// RoomAnnounceReply returns the receiver's local room id (for diagnostics only).
type RoomAnnounceReply struct {
	RoomID string `json:"room_id"`
}

// ParticipantsUpdate: PUT /rooms/participants - the full current member set plus who left.
type ParticipantsUpdate struct {
	Room         RoomRef   `json:"room"`
	Participants []Profile `json:"participants"`
	Removed      []string  `json:"removed,omitempty"`
}

// RoomPatch: PATCH /rooms - name / E2EE setting changes.
type RoomPatch struct {
	Room        RoomRef `json:"room"`
	Name        *string `json:"name,omitempty"`
	E2EEEnabled *bool   `json:"e2ee_enabled,omitempty"`
}

// TypingEvent: POST /rooms/typing.
type TypingEvent struct {
	Room RoomRef `json:"room"`
	User string  `json:"user"`
}

// MessageEvent: POST /rooms/messages - a new message (including system messages, which
// have SystemType set and no sender).
type MessageEvent struct {
	Room            RoomRef               `json:"room"`
	Message         MessageRef            `json:"message"`
	Sender          *Profile              `json:"sender,omitempty"`
	SenderDeviceID  string                `json:"sender_device_id,omitempty"`
	Ciphertext      string                `json:"ciphertext,omitempty"`
	Plaintext       string                `json:"plaintext,omitempty"`
	ReplyTo         *MessageRef           `json:"reply_to,omitempty"`
	Mentions        []string              `json:"mentions,omitempty"`
	MentionRoles    []string              `json:"mention_roles,omitempty"` // space channels: the origin's role ids
	MentionEveryone bool                  `json:"mention_everyone,omitempty"`
	Attachments     []messages.Attachment `json:"attachments,omitempty"`
	// Embeds are a bot's rich embeds in their stored form, mentions in them <@FID> (embeds.go).
	Embeds []messages.Embed `json:"embeds,omitempty"`
	// Emojis describes the custom emoji the text uses; mentions in the text are <@FID>.
	Emojis        []EmojiRef `json:"emojis,omitempty"`
	SystemType    string     `json:"system_type,omitempty"`
	SystemPayload string     `json:"system_payload,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at,omitempty"`
	// Reactions is set on history read from a space's origin (as the asking user sees
	// them); never on relays.
	Reactions []messages.ReactionSummary `json:"reactions,omitempty"`
	// Pinned state, carried on history and pin lists read from a space's origin.
	PinnedAt *time.Time `json:"pinned_at,omitempty"`
	PinnedBy string     `json:"pinned_by,omitempty"` // FID
	// Webhook names the webhook that posted the message, in a space channel's origin; such a
	// message has no Sender (an older mirror refuses it: Mixed versions). Masquerade is the
	// identity it was posted as. A bot-driven bridge's message has both a Sender (the bot) and
	// a Masquerade of kind "bridge" (an older mirror shows it as the bot).
	Webhook    *WebhookRef     `json:"webhook,omitempty"`
	Masquerade *MasqueradeWire `json:"masquerade,omitempty"`
	// Flags are the message's flags (published, a published copy, a forward); Reference its
	// message_reference; Snapshot a forward's copy (announcements.go). An older instance
	// leaves them out, and an older receiver ignores them (a forward then reads empty).
	Flags     int                `json:"flags,omitempty"`
	Reference *ReferenceWire     `json:"reference,omitempty"`
	Snapshot  *messages.Snapshot `json:"snapshot,omitempty"`
	// AutomodWarning is only ever in the answer to the send or edit itself, for its sender.
	AutomodWarning *messages.AutomodWarning `json:"automod_warning,omitempty"`
	// Interaction is the command a bot's message answers (commands.go).
	Interaction *InteractionWire `json:"interaction,omitempty"`
	// Components are a bot's buttons and menus (messages/components.go), the same everywhere.
	Components []messages.Component `json:"components,omitempty"`
}

// WebhookRef is the origin's webhook behind a message: its id there and its name.
type WebhookRef struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// MasqueradeWire is a message's posted-as identity on the wire. Avatar is the source URL:
// each instance serves it through its own media proxy. Bridge is set for a bridged message
// (kind "bridge"): the origin's bridge and the puppet it posted as - never the bridged
// person's external user id.
type MasqueradeWire struct {
	Kind   string      `json:"kind"`
	Name   string      `json:"name"`
	Avatar string      `json:"avatar,omitempty"`
	Colour *int        `json:"colour,omitempty"`
	Bridge *BridgeWire `json:"bridge,omitempty"`
}

// BridgeWire is the bridge behind a bridged message, as the origin names it.
type BridgeWire struct {
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	Platform     string `json:"platform"`
	PlatformName string `json:"platform_name,omitempty"`
	PuppetID     string `json:"puppet_id"`
	ExternalBot  bool   `json:"external_bot,omitempty"`
	ProfileURL   string `json:"profile_url,omitempty"`
}

// PuppetWire is a bridged person reacting (ReactionEvent.Puppet): the origin's bridge and
// puppet ids, the name and avatar (source URL) they show with, and the platform.
type PuppetWire struct {
	BridgeID string `json:"bridge_id"`
	PuppetID string `json:"puppet_id"`
	Name     string `json:"name"`
	Avatar   string `json:"avatar,omitempty"`
	Platform string `json:"platform,omitempty"`
	// PlatformName names an "other" platform (newer origins; older ones leave it out).
	PlatformName string `json:"platform_name,omitempty"`
}

// MessageEdit: PATCH /rooms/messages.
type MessageEdit struct {
	Room       RoomRef    `json:"room"`
	Message    MessageRef `json:"message"`
	Ciphertext string     `json:"ciphertext,omitempty"`
	Plaintext  string     `json:"plaintext,omitempty"`
	// Embeds is the message's whole new list ([] for none) on a plaintext edit. An instance
	// from before embeds leaves it out, which keeps whatever the copy has.
	Embeds *[]messages.Embed `json:"embeds,omitempty"`
	// Components, by the same rule.
	Components *[]messages.Component `json:"components,omitempty"`
	Emojis     []EmojiRef            `json:"emojis,omitempty"`
	// Flags is the message's flags now (a message was published); absent from older origins.
	Flags *int `json:"flags,omitempty"`
	// Mentions is everyone the message names now, as FIDs, [] for nobody; the roles and
	// @everyone go with it, and whether that is an @here is in Flags. An instance from before
	// it leaves it out, and the copy goes on mentioning whom it did.
	Mentions        *[]string `json:"mentions,omitempty"`
	MentionRoles    []string  `json:"mention_roles,omitempty"`
	MentionEveryone bool      `json:"mention_everyone,omitempty"`
}

// MessageDelete: POST /rooms/messages/delete.
type MessageDelete struct {
	Room    RoomRef    `json:"room"`
	Message MessageRef `json:"message"`
}

// ReactionEvent: POST /rooms/reactions and POST /rooms/reactions/delete - a user on the
// sending instance reacted to (or withdrew a reaction from) a message in a shared room.
// A "custom:<id>" emoji is a custom emoji id; EmojiRef describes it so the receiving
// instance can render it even when it has never seen the emoji's space (content.go).
type ReactionEvent struct {
	Room     RoomRef    `json:"room"`
	Message  MessageRef `json:"message"`
	User     string     `json:"user"` // FID, must belong to the requesting instance
	Emoji    string     `json:"emoji"`
	EmojiRef *EmojiRef  `json:"emoji_ref,omitempty"`
	// Puppet replaces User for a bridged person's reaction, which only a space's origin (where
	// its bridges are) relays; User is empty then, so an older mirror refuses it.
	Puppet *PuppetWire `json:"puppet,omitempty"`
}

// PinEvent: POST /rooms/pins (to a PM's other instances and a channel's mirrors) and
// POST /spaces/pins (to a channel's origin, by a mirror): User pinned - or, with Remove,
// unpinned - Message in Room at PinnedAt. The origin answers /spaces/pins with the event as
// applied (its PinnedAt).
type PinEvent struct {
	Room     RoomRef    `json:"room"`
	Message  MessageRef `json:"message"`
	User     string     `json:"user"` // FID, must belong to the requesting instance
	PinnedAt time.Time  `json:"pinned_at"`
	Remove   bool       `json:"remove,omitempty"`
}

// PinsQuery / PinsReply: POST /spaces/pins/list - a hosted channel's pin list from its
// origin, as the asking member sees it, newest pin first.
type PinsQuery struct {
	Room RoomRef `json:"room"`
	User string  `json:"user"` // FID of the member asking
}

type PinItem struct {
	PinnedAt time.Time    `json:"pinned_at"`
	PinnedBy string       `json:"pinned_by,omitempty"` // FID
	Message  MessageEvent `json:"message"`
}

type PinsReply struct {
	Items []PinItem `json:"items"`
}

// UserDeletedNotice: POST /users/delete - an account on the sending instance was deleted by
// its administrators. The receiver forgets what its users had with it and tombstones its
// shadow (federation/account_delete.go). user is the account's FID at the sender's domain.
type UserDeletedNotice struct {
	User string `json:"user"`
}

// ProfileUpdate: POST /users/update - a user on the sending instance changed their profile.
type ProfileUpdate struct {
	User Profile `json:"user"`
}

// PresenceEvent: POST /users/presence - how a user on the sending instance now appears
// to others (invisible already reads as offline), sent to the home instances of their
// remote friends.
type PresenceEvent struct {
	User     string              `json:"user"` // FID, must belong to the requesting instance
	Presence auth.PublicPresence `json:"presence"`
}

// RelationshipEvent: POST /relationships - a user on the sending instance sent a friend
// request to, accepted one from, or dropped one of the receiver's users. "remove" covers
// every teardown (withdrawn, declined, unfriended, blocked): the receiver's own state says
// which it was, and a block itself is never announced.
type RelationshipEvent struct {
	Action string  `json:"action"` // request | accept | remove
	Actor  Profile `json:"actor"`
	Target string  `json:"target"` // FID of a user on the receiving instance
}

// KeysQuery / KeysClaim mirror the Matrix-shaped device endpoints, scoped to the
// receiver's own users.
type KeysQuery struct {
	// Requester is the FID of the user asking, one of the requesting instance's own. The
	// receiver admits each of its users only when the two share a room (or are friends and
	// neither blocks the other), the same gate its own clients go through - without it any
	// peer could list every account's devices.
	Requester  string              `json:"requester"`
	DeviceKeys map[string][]string `json:"device_keys"`
}

type KeysClaim struct {
	// Requester: see KeysQuery.
	Requester   string                       `json:"requester"`
	OneTimeKeys map[string]map[string]string `json:"one_time_keys"`
}

// ToDevice: POST /to_device - Olm/Megolm to-device traffic for the receiver's users.
type ToDevice struct {
	Sender         Profile                               `json:"sender"`
	SenderDeviceID string                                `json:"sender_device_id"`
	EventType      string                                `json:"event_type"`
	Messages       map[string]map[string]json.RawMessage `json:"messages"`
	// RelayID is the same each time the sender tries this relay, so one that arrives twice is
	// stored once. Empty from an older peer.
	RelayID string `json:"relay_id,omitempty"`
}
