package permissions

import "testing"

// The numbers here are also written into the developer docs (07-permissions.md) and the web
// client's mirror (lib/spacePermissions.ts); a change to any mask must move all three.
func TestNicknameBits(t *testing.T) {
	if PermChangeNickname != 268435456 {
		t.Errorf("PermChangeNickname = %d, want 268435456 (1<<28)", PermChangeNickname)
	}
	if PermManageNicknames != 536870912 {
		t.Errorf("PermManageNicknames = %d, want 536870912 (1<<29)", PermManageNicknames)
	}
	// Space-scoped: the owner and Administrators hold them (SpacePermissionBase returns
	// AllSpace), and they never reach a room override (overrides are masked with AllRoom).
	for name, bit := range map[string]int64{"ChangeNickname": PermChangeNickname, "ManageNicknames": PermManageNicknames} {
		if !Has(AllSpace, bit) {
			t.Errorf("AllSpace lacks %s", name)
		}
		if AllRoom&bit != 0 {
			t.Errorf("AllRoom has %s", name)
		}
	}
	if !Has(DefaultEveryone, PermChangeNickname) {
		t.Error("DefaultEveryone lacks Change Nickname")
	}
	if DefaultEveryone&PermManageNicknames != 0 {
		t.Error("DefaultEveryone has Manage Nicknames")
	}
}

func TestMaskValues(t *testing.T) {
	cases := []struct {
		name string
		got  int64
		want int64
	}{
		{"DefaultEveryone", DefaultEveryone, 1436786719},
		{"AllRoom", AllRoom, 1342144639 | 1<<31 | 1<<32},
		{"AllSpace", AllSpace, 1<<35 - 1},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
	// Every assigned bit, listed: 0-34, nothing above. A new bit is appended here, in bits.go,
	// in the developer docs and in the web client's mirror together.
	bits := []int64{
		PermViewRoom, PermSendMessages, PermReadMessageHistory, PermAddReactions, PermUseExternalEmojis,
		PermMentionEveryone, PermManageMessages, PermManageRoles, PermManageRooms, PermKickMembers,
		PermBanMembers, PermAdministrator, PermManageSpace, PermCreateInvite, PermManageEmojis,
		PermConnect, PermSpeak, PermVideo, PermMuteMembers, PermDeafenMembers, PermMoveMembers,
		PermUseVAD, PermPrioritySpeaker, PermAttachFiles, PermCreatePublicThreads,
		PermCreatePrivateThreads, PermSendMessagesInThreads, PermManageThreads, PermChangeNickname,
		PermManageNicknames, PermEmbedLinks, PermManageWebhooks, PermMasquerade, PermManageEvents,
		PermTimeoutMembers,
	}
	var all int64
	for i, b := range bits {
		if b != 1<<i {
			t.Errorf("bit %d = %d, want %d", i, b, int64(1)<<i)
		}
		all |= b
	}
	if AllSpace != all {
		t.Errorf("AllSpace = %d, want exactly the listed bits %d", AllSpace, all)
	}
	if AllSpace >= MaxWire {
		t.Error("a permission bit is at or above 2^53: JavaScript clients cannot read it exactly")
	}
}

func TestWebhookAndMasqueradeBits(t *testing.T) {
	if PermManageWebhooks != 2147483648 || PermMasquerade != 4294967296 {
		t.Fatalf("ManageWebhooks = %d, Masquerade = %d; want 1<<31, 1<<32", PermManageWebhooks, PermMasquerade)
	}
	for name, bit := range map[string]int64{"ManageWebhooks": PermManageWebhooks, "Masquerade": PermMasquerade} {
		// Room-scoped (overrides may allow or deny them), held by the owner and Administrators.
		if !Has(AllRoom, bit) || !Has(AllSpace, bit) {
			t.Errorf("%s missing from AllRoom / AllSpace", name)
		}
		// Off for @everyone, like Discord's Manage Webhooks.
		if DefaultEveryone&bit != 0 {
			t.Errorf("DefaultEveryone has %s", name)
		}
	}
}

func TestEmbedLinksBit(t *testing.T) {
	if PermEmbedLinks != 1073741824 {
		t.Errorf("PermEmbedLinks = %d, want 1073741824 (1<<30)", PermEmbedLinks)
	}
	// Room-scoped (an override may allow or deny it) and on for @everyone, as on Discord.
	if !Has(AllRoom, PermEmbedLinks) || !Has(AllSpace, PermEmbedLinks) {
		t.Error("Embed Links is missing from AllRoom / AllSpace")
	}
	if !Has(DefaultEveryone, PermEmbedLinks) {
		t.Error("DefaultEveryone lacks Embed Links")
	}
}
