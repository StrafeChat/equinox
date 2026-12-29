package spaces

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/discordtemplate"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Creating a space from a Discord server template: GET /spaces/templates/discord/:code
// previews one, POST /spaces with {"template": {"source": "discord", "code": ...}} builds the
// space from it. Both go through templatePlan, so what the preview shows is what gets made.
//
// A template brings the layout only - sections, rooms, roles, their permissions and
// overrides, and a few space settings. Discord permissions with no Strafe counterpart are
// dropped (discordtemplate.Permissions). Every room is created unencrypted, like any new
// space room, and can be switched to end-to-end encryption afterwards.

// ErrTemplatesOff: the operator turned template import off (DISCORD_TEMPLATES=false).
var ErrTemplatesOff = errors.New("this instance does not import Discord templates")

// TemplateFetcher fetches a Discord template. discordtemplate.Client in production.
type TemplateFetcher interface {
	Fetch(ctx context.Context, code string) (*discordtemplate.Template, error)
}

// discordTemplates is shared by every Service: its cache must outlive a request, and the
// many NewService call sites have no reason to know about it. Tests replace it.
var discordTemplates TemplateFetcher = discordtemplate.NewClient()

// TemplateInput names the template a new space starts from.
type TemplateInput struct {
	Source string `json:"source"` // "discord"
	Code   string `json:"code"`   // a code or a discord.new / discord.com/template link
}

type planRole struct {
	key         int64
	name        string
	perms       int64
	color       int
	hoist       bool
	mentionable bool
}

type planOverride struct {
	roleKey     int64 // 0 is @everyone
	allow, deny int64
}

type planRoom struct {
	key          int64
	typ          int
	name         string
	topic        string
	parent       int // index into templatePlan.rooms, -1 for none
	announcement bool
	stage        bool
	restricted   bool
	slowmode     int
	userLimit    int
	bitrate      int
	forum        *rooms.ForumSettings
	synced       bool
	overrides    []planOverride
}

// templatePlan is a template turned into Strafe's terms, before anything is written.
type templatePlan struct {
	code, name, description string
	usageCount              int
	everyonePerms           int64
	roles                   []planRole // lowest first, @everyone excluded
	rooms                   []planRoom // in display order
	verificationLevel       int
	defaultNotif            int
	afkRoom, systemRoom     int // index into rooms, -1 for none
	afkTimeout              int
	systemFlags             int
	skipped                 int // channels of a kind Strafe has no room for, or this instance does not allow
}

func (s *Service) fetchTemplate(ctx context.Context, in *TemplateInput) (*templatePlan, error) {
	if s.cfg != nil && !s.cfg.Flags.DiscordTemplates {
		return nil, ErrTemplatesOff
	}
	if in == nil || (in.Source != "" && in.Source != "discord") {
		return nil, discordtemplate.ErrInvalidCode
	}
	code, err := discordtemplate.ParseCode(in.Code)
	if err != nil {
		return nil, err
	}
	t, err := discordTemplates.Fetch(ctx, code)
	if err != nil {
		return nil, err
	}
	return buildTemplatePlan(t, s.ShowsAgeRestricted()), nil
}

func truncateRunes(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// roomTypeFor maps a Discord channel type; ok is false for kinds Strafe has no room for.
func roomTypeFor(t int) (typ int, announcement, ok bool) {
	switch t {
	case discordtemplate.ChannelText:
		return rooms.TypeSpaceText, false, true
	case discordtemplate.ChannelAnnouncement:
		return rooms.TypeSpaceText, true, true
	case discordtemplate.ChannelVoice, discordtemplate.ChannelStage:
		return rooms.TypeSpaceVoice, false, true
	case discordtemplate.ChannelForum, discordtemplate.ChannelMedia:
		return rooms.TypeForum, false, true
	case discordtemplate.ChannelCategory:
		return rooms.TypeRoomSection, false, true
	}
	return 0, false, false
}

// voiceLike channels list after the text-like ones in their section, as in Discord.
func voiceLike(t int) bool {
	return t == discordtemplate.ChannelVoice || t == discordtemplate.ChannelStage
}

func emojiName(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

// forumFromTemplate keeps a forum's tags, default reaction, sort order and layout. Custom
// emoji belong to the source server and are not in the template, so only Unicode ones stay;
// anything the forum validator refuses falls back to the defaults rather than failing the
// whole space.
func forumFromTemplate(c *discordtemplate.Channel) *rooms.ForumSettings {
	in := &rooms.ForumSettings{}
	if c.DefaultSortOrder != nil && *c.DefaultSortOrder == rooms.ForumSortCreation {
		in.SortOrder = rooms.ForumSortCreation
	}
	if c.DefaultForumLayout != nil && *c.DefaultForumLayout == rooms.ForumLayoutGallery {
		in.Layout = rooms.ForumLayoutGallery
	}
	if c.Type == discordtemplate.ChannelMedia {
		in.Layout = rooms.ForumLayoutGallery
	}
	in.RequireTag = c.Flags&(1<<4) != 0
	seen := map[string]bool{}
	for _, t := range c.AvailableTags {
		name := truncateRunes(t.Name, rooms.MaxTagNameRunes)
		if name == "" || seen[name] || len(in.Tags) >= rooms.MaxForumTags {
			continue
		}
		seen[name] = true
		tag := rooms.ForumTag{Name: name, Moderated: t.Moderated}
		if e := emojiName(t.EmojiName); e != "" && t.EmojiID == nil {
			tag.Emoji = &rooms.ForumEmoji{Name: e}
		}
		in.Tags = append(in.Tags, tag)
	}
	if r := c.DefaultReactionEmoji; r != nil && r.EmojiID == nil {
		if e := emojiName(r.EmojiName); e != "" {
			in.DefaultReaction = &rooms.ForumEmoji{Name: e}
		}
	}
	noCustom := func(int64) bool { return false }
	if f, err := rooms.NormalizeForumSettings(in, nil, noCustom); err == nil {
		return f
	}
	// One bad emoji should not cost the tags: try again without any.
	in.DefaultReaction = nil
	for i := range in.Tags {
		in.Tags[i].Emoji = nil
	}
	if f, err := rooms.NormalizeForumSettings(in, nil, noCustom); err == nil {
		return f
	}
	return rooms.DefaultForumSettings()
}

func overrideSet(c *discordtemplate.Channel, roles map[int64]bool) []planOverride {
	var out []planOverride
	for _, o := range c.PermissionOverwrites {
		if o.Type != discordtemplate.OverwriteRole || !roles[o.ID.Int()] {
			continue
		}
		allow, deny := discordtemplate.Permissions(o.Allow.Uint()), discordtemplate.Permissions(o.Deny.Uint())
		if allow == 0 && deny == 0 {
			continue
		}
		out = append(out, planOverride{roleKey: o.ID.Int(), allow: allow, deny: deny})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].roleKey < out[j].roleKey })
	return out
}

func sameOverrides(a, b []planOverride) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// buildTemplatePlan converts a Discord template, leaving its age-restricted channels out unless
// this instance has such rooms. Pure, so preview and create agree.
func buildTemplatePlan(t *discordtemplate.Template, ageRestricted bool) *templatePlan {
	g := &t.Guild
	p := &templatePlan{
		code:        t.Code,
		name:        truncateRunes(firstNonBlank(g.Name, t.Name), MaxSpaceNameRunes),
		description: truncateRunes(g.Description, MaxSpaceDescriptionRunes),
		usageCount:  t.UsageCount,
		afkRoom:     -1,
		systemRoom:  -1,
	}
	p.everyonePerms = permissions.DefaultEveryone

	// Roles arrive lowest first, @everyone (id 0) leading.
	known := map[int64]bool{}
	for _, r := range g.Roles {
		if r.ID.Int() == 0 {
			p.everyonePerms = discordtemplate.Permissions(r.Permissions.Uint())
			known[0] = true
			continue
		}
		if len(p.roles) >= MaxRolesPerSpace-1 {
			continue
		}
		name := truncateRunes(r.Name, MaxRoleNameRunes)
		if !validRoleName(name) {
			name = "role"
		}
		known[r.ID.Int()] = true
		p.roles = append(p.roles, planRole{
			key: r.ID.Int(), name: name, perms: discordtemplate.Permissions(r.Permissions.Uint()),
			color: r.Color & 0xFFFFFF, hoist: r.Hoist, mentionable: r.Mentionable,
		})
	}

	// Channels: unsectioned ones first, then each category followed by its channels -
	// text-like before voice-like, each by Discord position then id - Discord's own order.
	byKey := map[int64]*discordtemplate.Channel{}
	var top, cats []*discordtemplate.Channel
	children := map[int64][]*discordtemplate.Channel{}
	for i := range g.Channels {
		c := &g.Channels[i]
		byKey[c.ID.Int()] = c
	}
	for i := range g.Channels {
		c := &g.Channels[i]
		if _, _, ok := roomTypeFor(c.Type); !ok || (c.NSFW && !ageRestricted && c.Type != discordtemplate.ChannelCategory) {
			p.skipped++
			continue
		}
		switch {
		case c.Type == discordtemplate.ChannelCategory:
			cats = append(cats, c)
		case c.ParentID != nil && byKey[c.ParentID.Int()] != nil && byKey[c.ParentID.Int()].Type == discordtemplate.ChannelCategory:
			children[c.ParentID.Int()] = append(children[c.ParentID.Int()], c)
		default:
			top = append(top, c)
		}
	}
	order := func(list []*discordtemplate.Channel) {
		sort.SliceStable(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if va, vb := voiceLike(a.Type), voiceLike(b.Type); va != vb {
				return !va
			}
			if a.Position != b.Position {
				return a.Position < b.Position
			}
			return a.ID.Int() < b.ID.Int()
		})
	}
	order(top)
	order(cats)

	add := func(c *discordtemplate.Channel, parent int) {
		if len(p.rooms) >= MaxRoomsPerSpace {
			p.skipped++
			return
		}
		typ, announcement, _ := roomTypeFor(c.Type)
		name := truncateRunes(c.Name, MaxRoomNameRunes)
		if name == "" {
			name = "room"
		}
		r := planRoom{key: c.ID.Int(), typ: typ, name: name, parent: parent, announcement: announcement, stage: c.Type == discordtemplate.ChannelStage, restricted: c.NSFW && typ != rooms.TypeRoomSection,
			overrides: overrideSet(c, known)}
		switch typ {
		case rooms.TypeSpaceText:
			r.topic = truncateRunes(c.Topic, MaxTopicRunes)
			r.slowmode = clamp(c.RateLimitPerUser, 0, 21600)
		case rooms.TypeForum:
			r.topic = truncateRunes(c.Topic, MaxForumGuidelinesRunes)
			r.slowmode = clamp(c.RateLimitPerUser, 0, 21600)
			r.forum = forumFromTemplate(c)
		case rooms.TypeSpaceVoice:
			r.userLimit = clamp(c.UserLimit, 0, rooms.MaxVoiceUserLimit)
			if r.stage && c.UserLimit > rooms.MaxVoiceUserLimit {
				r.userLimit = 0 // a Discord stage's limit goes far past ours, and means "a large audience"
			}
			if c.Bitrate != 0 && c.Bitrate != rooms.DefaultVoiceBitrate {
				r.bitrate = clamp(c.Bitrate, rooms.MinVoiceBitrate, rooms.MaxVoiceBitrate)
			}
		}
		// Discord has no sync flag: a channel is synced when its overwrites are its
		// category's. Synced rooms read the section's overrides, so they need none of their own.
		if parent >= 0 && sameOverrides(r.overrides, p.rooms[parent].overrides) {
			r.synced = true
			r.overrides = nil
		}
		p.rooms = append(p.rooms, r)
	}
	for _, c := range top {
		add(c, -1)
	}
	for _, cat := range cats {
		if len(p.rooms) >= MaxRoomsPerSpace {
			p.skipped += 1 + len(children[cat.ID.Int()])
			continue
		}
		add(cat, -1)
		idx := len(p.rooms) - 1
		kids := children[cat.ID.Int()]
		order(kids)
		for _, c := range kids {
			add(c, idx)
		}
	}

	p.verificationLevel = clamp(g.VerificationLevel, VerificationNone, MaxVerificationLevel)
	if g.DefaultMessageNotifications == DefaultNotifOnlyMentions {
		p.defaultNotif = DefaultNotifOnlyMentions
	}
	if g.SystemChannelFlags&1 != 0 { // SUPPRESS_JOIN_NOTIFICATIONS
		p.systemFlags |= SystemRoomFlagSuppressJoin
	}
	for i, r := range p.rooms {
		if g.SystemChannelID != nil && r.key == g.SystemChannelID.Int() && r.typ == rooms.TypeSpaceText {
			p.systemRoom = i
		}
		if g.AFKChannelID != nil && r.key == g.AFKChannelID.Int() && r.typ == rooms.TypeSpaceVoice {
			p.afkRoom = i
		}
	}
	if p.afkRoom >= 0 && AFKTimeouts[g.AFKTimeout] {
		p.afkTimeout = g.AFKTimeout
	}
	return p
}

func firstNonBlank(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// PreviewTemplate is GET /spaces/templates/discord/:code: what a space made from it would hold.
func (s *Service) PreviewTemplate(ctx context.Context, in *TemplateInput) (map[string]interface{}, error) {
	p, err := s.fetchTemplate(ctx, in)
	if err != nil {
		return nil, err
	}
	roles := make([]map[string]interface{}, 0, len(p.roles))
	for i := len(p.roles) - 1; i >= 0; i-- { // highest first, as clients list roles
		r := p.roles[i]
		roles = append(roles, map[string]interface{}{"name": r.name, "color": r.color, "hoist": r.hoist})
	}
	list := make([]map[string]interface{}, 0, len(p.rooms))
	for _, r := range p.rooms {
		m := map[string]interface{}{"name": r.name, "type": r.typ}
		if r.parent >= 0 {
			m["parent"] = r.parent
		}
		if r.announcement {
			m["announcement"] = true
		}
		if r.stage {
			m["stage"] = true
		}
		if r.restricted {
			m["age_restricted"] = true
		}
		if roomPrivate(p, r) {
			m["private"] = true
		}
		list = append(list, m)
	}
	return map[string]interface{}{
		"source":      "discord",
		"code":        p.code,
		"name":        p.name,
		"description": p.description,
		"usage_count": p.usageCount,
		"roles":       roles,
		"rooms":       list,
		"skipped":     p.skipped,
	}, nil
}

// roomPrivate: @everyone cannot view the room (directly or through its section) - the
// preview marks it with a lock, as the room list will.
func roomPrivate(p *templatePlan, r planRoom) bool {
	if r.synced && r.parent >= 0 {
		r = p.rooms[r.parent]
	}
	view := p.everyonePerms&permissions.PermViewRoom != 0 || p.everyonePerms&permissions.PermAdministrator != 0
	for _, o := range r.overrides {
		if o.roleKey == 0 {
			if o.deny&permissions.PermViewRoom != 0 {
				view = false
			}
			if o.allow&permissions.PermViewRoom != 0 {
				view = true
			}
		}
	}
	return !view
}

// applyTemplate writes a planned space's roles, rooms and overrides. The space is brand new
// and only its owner is in it, so nothing is announced here: CreateSpace's SPACE_CREATE
// carries all of it. The AFK and system rooms are set on sp as well as stored.
func (s *Service) applyTemplate(ctx context.Context, sp *Space, p *templatePlan) error {
	now := time.Now().UTC()
	roleIDs := map[int64]int64{0: sp.EveryoneRoleID}
	for i, r := range p.roles {
		role := &SpaceRole{
			SpaceID: sp.ID, ID: id.Next(), Name: r.name, Permissions: r.perms,
			Position: i + 1, Color: r.color, Hoist: r.hoist, Mentionable: r.mentionable,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := s.repo.InsertSpaceRole(ctx, role); err != nil {
			return err
		}
		roleIDs[r.key] = role.ID
	}
	roomIDs := make([]int64, len(p.rooms))
	for i, r := range p.rooms {
		roomIDs[i] = id.Next()
		room := &rooms.Room{
			ID: roomIDs[i], Type: r.typ, SpaceID: &sp.ID, Name: r.name, Topic: r.topic,
			SlowmodeSeconds: r.slowmode, Position: i, CreatorID: sp.OwnerID,
			UserLimit: r.userLimit, Bitrate: r.bitrate, Forum: r.forum,
		}
		if r.parent >= 0 {
			parent := roomIDs[r.parent]
			room.ParentID = &parent
			synced := r.synced
			room.PermissionsSynced = &synced
		}
		if r.typ == rooms.TypeSpaceText || r.typ == rooms.TypeSpaceVoice {
			off := false
			room.E2EEEnabled = &off
		}
		if r.announcement {
			on := true
			room.Announcement = &on
		}
		if r.stage {
			on := true
			room.Stage = &on
		}
		if r.restricted {
			on := true
			room.AgeRestricted = &on
		}
		if err := s.roomRepo.CreateSpaceRoom(ctx, room); err != nil {
			return err
		}
		for _, o := range r.overrides {
			roleID, ok := roleIDs[o.roleKey]
			if !ok {
				continue
			}
			if err := s.repo.UpsertRoomRoleOverride(ctx, &SpaceRoomRoleOverride{
				SpaceID: sp.ID, RoomID: room.ID, RoleID: roleID, Allow: o.allow, Deny: o.deny,
				CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
		}
	}
	set := map[string]interface{}{}
	if p.systemRoom >= 0 {
		v := roomIDs[p.systemRoom]
		sp.SystemRoomID = &v
		set["system_room_id"] = v
	}
	if p.afkRoom >= 0 {
		v := roomIDs[p.afkRoom]
		sp.AFKRoomID = &v
		set["afk_room_id"] = v
	}
	return s.repo.UpdateSpaceFields(ctx, sp.ID, set)
}
