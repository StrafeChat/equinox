// Package permissions defines space/room permission bitmasks (Discord-style OR combine).
//
// Bit positions are permanent once shipped: role.permissions is a stored int64, so an
// existing space's roles would silently change meaning if a bit were renumbered. Only
// append new bits at the next free position; never reuse or reorder one.
package permissions

// Text/room-relevant bits used in space_roles.permissions and per-room overrides
// (SPACE_ROLE_PERM_ROWS / ROOM_OVERRIDE_PERM_ROWS on the frontend).
const (
	PermViewRoom           int64 = 1 << 0
	PermSendMessages       int64 = 1 << 1
	PermReadMessageHistory int64 = 1 << 2
	PermAddReactions       int64 = 1 << 3
	PermUseExternalEmojis  int64 = 1 << 4
	PermMentionEveryone    int64 = 1 << 5
	PermManageMessages     int64 = 1 << 6
)

// General/membership bits: space-wide only, not applicable to a single room override.
const (
	PermManageRoles   int64 = 1 << 7
	PermManageRooms   int64 = 1 << 8 // "Manage Channels" in Discord's naming
	PermKickMembers   int64 = 1 << 9
	PermBanMembers    int64 = 1 << 10
	PermAdministrator int64 = 1 << 11
	PermManageSpace   int64 = 1 << 12 // "Manage Server" in Discord's naming
	PermCreateInvite  int64 = 1 << 13
	PermManageEmojis  int64 = 1 << 14 // upload, rename, delete the space's custom emoji
)

// Voice bits. Room-scoped (a voice room can override each of them), same meaning as
// Discord's: Connect gates joining at all, Speak gates the microphone, Video gates the
// camera and screen sharing, the three *Members bits are moderator actions on people in
// the room, UseVAD lets a member use voice activity instead of push-to-talk, and
// PrioritySpeaker lowers everyone else while they talk.
const (
	PermConnect         int64 = 1 << 15
	PermSpeak           int64 = 1 << 16
	PermVideo           int64 = 1 << 17 // camera and screen share ("Video" + "Stream" in Discord)
	PermMuteMembers     int64 = 1 << 18
	PermDeafenMembers   int64 = 1 << 19
	PermMoveMembers     int64 = 1 << 20 // also disconnect
	PermUseVAD          int64 = 1 << 21
	PermPrioritySpeaker int64 = 1 << 22
)

// Appended after voice shipped: bit positions are permanent, so a new bit goes at the end
// whatever its category. Room-scoped text bit.
const (
	// PermAttachFiles lets a member upload files and images with a message (Discord's
	// "Attach Files"). On by default for @everyone; without it a member can still post text.
	PermAttachFiles int64 = 1 << 23
)

// Threads (appended after Attach Files; room-scoped, Discord's four). Send Messages does not
// grant sending in a thread - Send Messages In Threads does; Manage Threads edits, archives,
// locks and deletes any thread and sees private ones. Threads otherwise inherit the parent
// channel's permissions and overrides.
const (
	PermCreatePublicThreads   int64 = 1 << 24
	PermCreatePrivateThreads  int64 = 1 << 25
	PermSendMessagesInThreads int64 = 1 << 26
	PermManageThreads         int64 = 1 << 27
)

// Nicknames (appended after threads; space-scoped, never a room override). Change Nickname: a
// member may set or clear their own nickname in the space (on for @everyone, as on Discord).
// Manage Nicknames: change or clear other members' nicknames and reset (clear, never set) the
// rest of their space profiles, subject to the role hierarchy; and set your own nickname.
// Only the owner may change the owner's nickname or profile.
const (
	PermChangeNickname  int64 = 1 << 28
	PermManageNicknames int64 = 1 << 29
)

// PermEmbedLinks (appended after nicknames; room-scoped) lets a sender put rich embeds on a
// message, on top of Send Messages (Discord's "Embed Links"; only bots send embeds). On by
// default for @everyone. Without Send Messages it is cleared (spaces.applyImplicitRoomRules).
//
// Bit 30 was the last one a client doing 32-bit bitwise maths can hold (bit 31 is its sign
// bit). Bits 31 and up exist since the clients moved to BigInt maths; writes of them come as
// decimal strings, and a JSON number is the legacy 31-bit form (see Input).
const PermEmbedLinks int64 = 1 << 30

// Past bit 30 (both room-scoped, both off for @everyone, so no data migration):
//
// PermManageWebhooks (Discord's MANAGE_WEBHOOKS) creates, edits, deletes and resets the
// tokens of a room's webhooks, and manages its bridges' settings. Executing a webhook needs
// only its token.
//
// PermMasquerade lets a bot run a bridge: post as people from another platform, each message
// tagged with that platform and its real sender. It exists only through bridges, never on an
// ordinary message send (decisions D-2/D-3: creating a bridge needs Manage Webhooks and
// Masquerade). Without Send Messages it is cleared (spaces.applyImplicitRoomRules).
const (
	PermManageWebhooks int64 = 1 << 31
	PermMasquerade     int64 = 1 << 32
)

// PermManageEvents (space-scoped, off for @everyone, so no data migration) creates, edits and
// deletes the space's events. Answering one needs only seeing it.
const PermManageEvents int64 = 1 << 33

// PermTimeoutMembers (space-scoped, off for @everyone, so no data migration) holds a member
// ranked below to reading for a while (spaces/service_timeouts.go).
const PermTimeoutMembers int64 = 1 << 34

// AllThreads is every thread bit; DefaultThreads is what @everyone gets: start public
// threads and talk in threads.
const (
	AllThreads     = PermCreatePublicThreads | PermCreatePrivateThreads | PermSendMessagesInThreads | PermManageThreads
	DefaultThreads = PermCreatePublicThreads | PermSendMessagesInThreads
)

// AllVoice is every voice bit.
const AllVoice = PermConnect | PermSpeak | PermVideo | PermMuteMembers | PermDeafenMembers |
	PermMoveMembers | PermUseVAD | PermPrioritySpeaker

// DefaultVoice is what @everyone gets in voice: join, talk, share video, use voice
// activity. The moderator bits and priority speaker are off.
const DefaultVoice = PermConnect | PermSpeak | PermVideo | PermUseVAD

// DefaultEveryone is @everyone for new spaces: Discord's defaults for a member with no
// roles - can view/talk/react/invite, use voice and set their own nickname, cannot manage
// anything or mass-mention.
const DefaultEveryone = PermViewRoom | PermSendMessages | PermReadMessageHistory |
	PermAddReactions | PermUseExternalEmojis | PermCreateInvite | PermAttachFiles | DefaultThreads | DefaultVoice |
	PermChangeNickname | PermEmbedLinks

// AllRoom is every room-scoped bit: space owner's implicit permissions in any room, and
// what Administrator resolves to for EffectiveChannelPermissions.
const AllRoom = PermViewRoom | PermSendMessages | PermReadMessageHistory |
	PermAddReactions | PermUseExternalEmojis | PermMentionEveryone | PermManageMessages |
	PermAttachFiles | AllThreads | AllVoice | PermEmbedLinks | PermManageWebhooks | PermMasquerade

// AllSpace is every space-scoped bit: space owner's implicit permissions, and what
// Administrator resolves to for SpacePermissionBase.
const AllSpace = AllRoom | PermManageRoles | PermManageRooms | PermKickMembers |
	PermBanMembers | PermAdministrator | PermManageSpace | PermCreateInvite | PermManageEmojis |
	PermChangeNickname | PermManageNicknames | PermManageEvents | PermTimeoutMembers

// ApplyOverwrites applies Discord-style allow/deny overwrites in order (each step: clear deny, then set allow).
func ApplyOverwrites(base int64, overwrites []struct{ Allow, Deny int64 }) int64 {
	p := base
	for _, o := range overwrites {
		p = (p &^ o.Deny) | o.Allow
	}
	return p
}

func Has(perm, bit int64) bool {
	return perm&bit == bit
}
