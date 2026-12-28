package discordtemplate

import "github.com/StrafeChat/equinox/internal/modules/permissions"

// discordToStrafe maps each Discord permission bit that has a Strafe counterpart. Discord
// permissions with no counterpart (audit log, insights, TTS, stickers, activities,
// slash commands, soundboard, polls...) are dropped; Strafe's own Masquerade is
// never granted by a template, since Discord has nothing it could come from.
var discordToStrafe = []struct {
	discord uint64
	strafe  int64
}{
	{1 << 0, permissions.PermCreateInvite},
	{1 << 1, permissions.PermKickMembers},
	{1 << 2, permissions.PermBanMembers},
	{1 << 3, permissions.PermAdministrator},
	{1 << 4, permissions.PermManageRooms},
	{1 << 5, permissions.PermManageSpace},
	{1 << 6, permissions.PermAddReactions},
	{1 << 8, permissions.PermPrioritySpeaker},
	{1 << 9, permissions.PermVideo}, // Stream (Discord's camera and screen share)
	{1 << 10, permissions.PermViewRoom},
	{1 << 11, permissions.PermSendMessages},
	{1 << 13, permissions.PermManageMessages},
	{1 << 14, permissions.PermEmbedLinks},
	{1 << 15, permissions.PermAttachFiles},
	{1 << 16, permissions.PermReadMessageHistory},
	{1 << 17, permissions.PermMentionEveryone},
	{1 << 18, permissions.PermUseExternalEmojis},
	{1 << 20, permissions.PermConnect},
	{1 << 21, permissions.PermSpeak},
	{1 << 22, permissions.PermMuteMembers},
	{1 << 23, permissions.PermDeafenMembers},
	{1 << 24, permissions.PermMoveMembers},
	{1 << 25, permissions.PermUseVAD},
	{1 << 26, permissions.PermChangeNickname},
	{1 << 27, permissions.PermManageNicknames},
	{1 << 28, permissions.PermManageRoles},
	{1 << 29, permissions.PermManageWebhooks},
	{1 << 30, permissions.PermManageEmojis}, // Manage Expressions
	{1 << 33, permissions.PermManageEvents},
	{1 << 34, permissions.PermManageThreads},
	{1 << 35, permissions.PermCreatePublicThreads},
	{1 << 36, permissions.PermCreatePrivateThreads},
	{1 << 38, permissions.PermSendMessagesInThreads},
	{1 << 40, permissions.PermTimeoutMembers},
}

// Permissions converts a Discord permission bitfield into Strafe's.
func Permissions(discord uint64) int64 {
	var out int64
	for _, m := range discordToStrafe {
		if discord&m.discord != 0 {
			out |= m.strafe
		}
	}
	return out
}
