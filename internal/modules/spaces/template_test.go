package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/discordtemplate"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// A template with a bit of everything: roles, a private category with a synced and an unsynced
// channel, an announcement channel, a forum with tags, stage and voice channels, a channel kind
// Strafe has no room for, and system / AFK channels.
const richTemplate = `{
 "code": "rich123", "name": "Rich", "usage_count": 3,
 "serialized_source_guild": {
  "name": "Gaming Hub", "description": "A place to play",
  "verification_level": 4, "default_message_notifications": 1,
  "afk_channel_id": 9, "afk_timeout": 900, "system_channel_id": 2, "system_channel_flags": 1,
  "roles": [
   {"id": 0, "name": "@everyone", "permissions": "1071698660929", "color": 0},
   {"id": 1, "name": "Member", "permissions": "0", "color": 3447003, "hoist": true},
   {"id": 2, "name": "Moderator", "permissions": "1099780063238", "color": 15158332, "hoist": true, "mentionable": true},
   {"id": 3, "name": "Admin", "permissions": "8", "color": 0}
  ],
  "channels": [
   {"id": 2, "type": 0, "name": "welcome", "position": 0, "topic": "Say hi", "parent_id": null, "permission_overwrites": []},
   {"id": 4, "type": 4, "name": "Staff", "position": 2, "parent_id": null, "permission_overwrites": [
     {"id": 0, "type": 0, "allow": "0", "deny": "1024"},
     {"id": 2, "type": 0, "allow": "1024", "deny": "0"}]},
   {"id": 5, "type": 0, "name": "mod-chat", "position": 0, "parent_id": 4, "permission_overwrites": [
     {"id": 2, "type": 0, "allow": "1024", "deny": "0"},
     {"id": 0, "type": 0, "allow": "0", "deny": "1024"}]},
   {"id": 6, "type": 0, "name": "admin-only", "position": 1, "parent_id": 4, "rate_limit_per_user": 30, "permission_overwrites": [
     {"id": 0, "type": 0, "allow": "0", "deny": "1024"},
     {"id": 3, "type": 0, "allow": "1024", "deny": "0"},
     {"id": 77, "type": 1, "allow": "1024", "deny": "0"}]},
   {"id": 1, "type": 4, "name": "Community", "position": 1, "parent_id": null, "permission_overwrites": []},
   {"id": 9, "type": 2, "name": "AFK", "position": 0, "bitrate": 96000, "user_limit": 150, "parent_id": 1, "permission_overwrites": []},
   {"id": 7, "type": 5, "name": "news", "position": 1, "parent_id": 1, "permission_overwrites": [
     {"id": 0, "type": 0, "allow": "0", "deny": "2048"}]},
   {"id": 8, "type": 15, "name": "help", "position": 2, "topic": "Be kind", "parent_id": 1, "flags": 16,
    "available_tags": [{"name": "Solved", "moderated": true, "emoji_name": "✅"}, {"name": "Bug", "emoji_id": "123", "emoji_name": "bug"}],
    "default_reaction_emoji": {"emoji_id": null, "emoji_name": "👍"}, "default_sort_order": 1, "default_forum_layout": 2,
    "permission_overwrites": []},
   {"id": 10, "type": 13, "name": "Stage", "position": 1, "bitrate": 64000, "parent_id": 1, "permission_overwrites": []},
   {"id": 3, "type": 0, "name": "rules", "position": 1, "parent_id": null, "permission_overwrites": []},
   {"id": 11, "type": 14, "name": "directory", "position": 3, "parent_id": null, "permission_overwrites": []}
  ]
 }
}`

type fakeTemplates struct {
	t   *discordtemplate.Template
	err error
}

func (f fakeTemplates) Fetch(_ context.Context, code string) (*discordtemplate.Template, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.t, nil
}

func useTemplate(t *testing.T, raw string) {
	t.Helper()
	var tpl discordtemplate.Template
	if err := json.Unmarshal([]byte(raw), &tpl); err != nil {
		t.Fatal(err)
	}
	prev := discordTemplates
	discordTemplates = fakeTemplates{t: &tpl}
	t.Cleanup(func() { discordTemplates = prev })
}

func TestBuildTemplatePlan(t *testing.T) {
	var tpl discordtemplate.Template
	if err := json.Unmarshal([]byte(richTemplate), &tpl); err != nil {
		t.Fatal(err)
	}
	p := buildTemplatePlan(&tpl, true)
	if p.name != "Gaming Hub" || p.description != "A place to play" {
		t.Fatalf("name/description: %q %q", p.name, p.description)
	}
	// Unsectioned text first (by position), then categories by position, each followed by its
	// channels: text-like first, then voice-like.
	want := []string{"welcome", "rules", "Community", "news", "help", "AFK", "Stage", "Staff", "mod-chat", "admin-only"}
	if len(p.rooms) != len(want) {
		t.Fatalf("rooms: %d, want %d (%+v)", len(p.rooms), len(want), p.rooms)
	}
	byName := map[string]planRoom{}
	for i, r := range p.rooms {
		if r.name != want[i] {
			t.Fatalf("room %d is %q, want %q", i, r.name, want[i])
		}
		byName[r.name] = r
	}
	if p.skipped != 1 {
		t.Fatalf("skipped = %d, want 1 (the directory)", p.skipped)
	}
	if r := byName["news"]; r.typ != rooms.TypeSpaceText || !r.announcement || r.synced {
		t.Fatalf("news: %+v", r)
	}
	if r := byName["Stage"]; r.typ != rooms.TypeSpaceVoice || !r.stage || r.bitrate != 0 || !r.synced {
		t.Fatalf("stage: %+v", r)
	}
	if r := byName["AFK"]; r.userLimit != rooms.MaxVoiceUserLimit || r.bitrate != 96000 {
		t.Fatalf("afk: %+v", r)
	}
	if r := byName["mod-chat"]; !r.synced || r.overrides != nil {
		t.Fatalf("mod-chat has its category's overwrites, so it is synced: %+v", r)
	}
	if r := byName["admin-only"]; r.synced || len(r.overrides) != 2 || r.slowmode != 30 {
		t.Fatalf("admin-only keeps its own role overwrites (and drops the member one): %+v", r)
	}
	f := byName["help"].forum
	if f == nil || len(f.Tags) != 2 || f.Tags[0].Emoji == nil || f.Tags[1].Emoji != nil || !f.Tags[0].Moderated ||
		f.DefaultReaction == nil || f.DefaultReaction.Name != "👍" || f.SortOrder != rooms.ForumSortCreation ||
		f.Layout != rooms.ForumLayoutGallery || !f.RequireTag {
		t.Fatalf("forum: %+v", f)
	}
	if byName["help"].topic != "Be kind" || byName["welcome"].topic != "Say hi" {
		t.Fatal("topics lost")
	}
	if !roomPrivate(p, byName["mod-chat"]) || !roomPrivate(p, byName["Staff"]) || roomPrivate(p, byName["news"]) {
		t.Fatal("private flags wrong")
	}
	if len(p.roles) != 3 || p.roles[0].name != "Member" || p.roles[2].name != "Admin" {
		t.Fatalf("roles: %+v", p.roles)
	}
	if p.roles[2].perms != permissions.PermAdministrator || p.roles[0].color != 3447003 || !p.roles[1].mentionable {
		t.Fatalf("role details: %+v", p.roles)
	}
	if p.everyonePerms&permissions.PermViewRoom == 0 || p.everyonePerms&permissions.PermSendMessages == 0 {
		t.Fatalf("@everyone lost its basics: %b", p.everyonePerms)
	}
	if p.verificationLevel != MaxVerificationLevel || p.defaultNotif != DefaultNotifOnlyMentions ||
		p.afkTimeout != 900 || p.systemFlags != SystemRoomFlagSuppressJoin {
		t.Fatalf("settings: %+v", p)
	}
	if p.rooms[p.systemRoom].name != "welcome" || p.rooms[p.afkRoom].name != "AFK" {
		t.Fatal("system / AFK room")
	}
}

// templateRepo adds the space insert the fixture lacks.
type templateRepo struct{ *visRepo }

func (r *templateRepo) Create(_ context.Context, s *Space) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *s
	r.spaces[s.ID] = &cp
	return nil
}

func newTemplateService(on bool) (*Service, *templateRepo, *visRooms) {
	repo := &templateRepo{newVisRepo()}
	roomRepo := newVisRooms()
	cfg := &config.Config{}
	cfg.Flags.DiscordTemplates = on
	return NewService(repo, roomRepo, fixtureUsers(rfOwnerID), nil, cfg), repo, roomRepo
}

func TestCreateSpaceFromTemplate(t *testing.T) {
	useTemplate(t, richTemplate)
	svc, repo, roomRepo := newTemplateService(true)
	sp, err := svc.CreateSpace(context.Background(), rfOwnerID, &CreateSpaceInput{
		Template: &TemplateInput{Source: "discord", Code: "https://discord.new/rich123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sp.Name != "Gaming Hub" || sp.VerificationLevel != MaxVerificationLevel || sp.AFKTimeout != 900 ||
		sp.SystemRoomID == nil || sp.AFKRoomID == nil {
		t.Fatalf("space: %+v", sp)
	}
	roles := repo.roles[sp.ID]
	if len(roles) != 4 {
		t.Fatalf("roles: %d", len(roles))
	}
	positions := map[int]string{}
	var modID int64
	for _, r := range roles {
		if _, dup := positions[r.Position]; dup {
			t.Fatalf("two roles at position %d", r.Position)
		}
		positions[r.Position] = r.Name
		if r.Name == "Moderator" {
			modID = r.ID
		}
	}
	if positions[0] != EveryoneRoleName || positions[1] != "Member" || positions[3] != "Admin" {
		t.Fatalf("positions: %v", positions)
	}
	var staff, modChat, adminOnly *rooms.Room
	n := 0
	for _, r := range roomRepo.byID {
		if r.SpaceID == nil || *r.SpaceID != sp.ID {
			continue
		}
		n++
		switch r.Name {
		case "Staff":
			staff = r
		case "mod-chat":
			modChat = r
		case "admin-only":
			adminOnly = r
		case "news":
			if r.Announcement == nil || !*r.Announcement || r.E2EEOn() {
				t.Fatalf("news: %+v", r)
			}
		}
	}
	if n != 10 || staff == nil || modChat == nil || adminOnly == nil {
		t.Fatalf("rooms created: %d", n)
	}
	if modChat.ParentID == nil || *modChat.ParentID != staff.ID || modChat.PermissionsSynced == nil || !*modChat.PermissionsSynced {
		t.Fatalf("mod-chat: %+v", modChat)
	}
	if o := repo.roleOv[staff.ID][modID]; o.Allow != permissions.PermViewRoom {
		t.Fatalf("Staff override for Moderator: %+v", o)
	}
	if o := repo.roleOv[staff.ID][sp.EveryoneRoleID]; o.Deny != permissions.PermViewRoom {
		t.Fatalf("Staff override for @everyone: %+v", o)
	}
	if len(repo.roleOv[modChat.ID]) != 0 || len(repo.roleOv[adminOnly.ID]) != 2 {
		t.Fatal("synced room got its own overrides, or the unsynced one lost them")
	}
}

func TestCreateSpaceFromTemplateRefused(t *testing.T) {
	useTemplate(t, richTemplate)
	svc, repo, _ := newTemplateService(false)
	if _, err := svc.CreateSpace(context.Background(), rfOwnerID, &CreateSpaceInput{
		Template: &TemplateInput{Code: "rich123"},
	}); !errors.Is(err, ErrTemplatesOff) {
		t.Fatalf("templates off: %v", err)
	}
	svc, repo, _ = newTemplateService(true)
	before := len(repo.spaces)
	if _, err := svc.CreateSpace(context.Background(), rfOwnerID, &CreateSpaceInput{
		Template: &TemplateInput{Code: "https://evil.example/template/x"},
	}); !errors.Is(err, discordtemplate.ErrInvalidCode) {
		t.Fatalf("bad link: %v", err)
	}
	prev := discordTemplates
	discordTemplates = fakeTemplates{err: discordtemplate.ErrNotFound}
	defer func() { discordTemplates = prev }()
	if _, err := svc.CreateSpace(context.Background(), rfOwnerID, &CreateSpaceInput{
		Template: &TemplateInput{Code: "gone123"},
	}); !errors.Is(err, discordtemplate.ErrNotFound) {
		t.Fatalf("unknown code: %v", err)
	}
	if len(repo.spaces) != before {
		t.Fatal("a failed template left a space behind")
	}
}

func TestPreviewTemplate(t *testing.T) {
	useTemplate(t, richTemplate)
	svc, _, _ := newTemplateService(true)
	out, err := svc.PreviewTemplate(context.Background(), &TemplateInput{Code: "rich123"})
	if err != nil {
		t.Fatal(err)
	}
	roles := out["roles"].([]map[string]interface{})
	if roles[0]["name"] != "Admin" {
		t.Fatalf("roles should list highest first: %v", roles)
	}
	list := out["rooms"].([]map[string]interface{})
	if list[8]["name"] != "mod-chat" || list[8]["private"] != true || list[8]["parent"] != 7 {
		t.Fatalf("mod-chat in preview: %v", list[8])
	}
	if out["skipped"] != 1 {
		t.Fatalf("skipped: %v", out["skipped"])
	}
}
