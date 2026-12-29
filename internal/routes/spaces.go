package routes

import (
	"context"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func SetupSpacesRoutes(d Deps) {
	userRepo := auth.NewCachedUserRepository(auth.NewUserRepository(d.Scylla), d.Redis, d.Config)
	sessionRepo := auth.NewCachedSessionRepository(auth.NewSessionRepository(d.Scylla), d.Redis, d.Config)
	requireAuth := middleware.RequireAuth(sessionRepo, userRepo)

	spaceRepo := spaces.NewRepository(d.Scylla)
	roomRepo := rooms.NewRepository(d.Scylla, rooms.WithMessagePreviewRecovery(d.Config.Stargate.RoomPreviewRecovery))
	spaceSvc := spaces.NewService(spaceRepo, roomRepo, userRepo, d.Redis, d.Config)
	// Join/leave notices in a space's system room go through the same path as group
	// "X added Y" messages.
	spaceSvc.SetBotDirectory(newBotDirectory(d, userRepo))
	spaceSvc.SetSystemMessenger(spaces.SystemMessenger(newSystemMessenger(d, roomRepo, messages.NewRepository(d.Scylla))))
	// A kick, ban or leave also ends the member's voice connection in the space, a room being
	// deleted ends its call, and losing View of a room ends a call in it.
	evictRooms := rooms.NewService(roomRepo, userRepo, d.Redis, d.Config, nil, spaceSvc)
	if d.Federation != nil {
		evictRooms.SetFederationInfo(d.Federation)
	}
	if ev := newVoiceEvictor(d, evictRooms, spaceSvc, userRepo, nil); ev != nil {
		spaceSvc.SetMemberRemovedHook(ev.OnSpaceMemberRemoved)
		spaceSvc.SetRoomRemovedHook(ev.OnSpaceRoomRemoved)
		spaceSvc.SetRoomAccessLostHook(ev.OnRoomAccessLost)
		spaceSvc.SetPermissionsChangedHook(ev.OnSpacePermissionsChanged)
	}
	// A room's webhooks stop while it is end-to-end encrypted and go when it is deleted.
	spaceSvc.SetWebhookHooks(newWebhookHooks(d, roomRepo, spaceSvc, userRepo))
	// Daily birthday greetings for opted-in members in spaces that set a birthday channel.
	spaceSvc.StartBirthdayWorker(context.Background())
	// Attach Files is a newer bit: grant it wherever Send Messages already was so members of
	// spaces created before it existed keep being able to upload (runs once per keyspace).
	if err := spaceSvc.BackfillAttachFilesPermission(context.Background()); err != nil {
		logger.Err("spaces", err, map[string]any{"step": "backfill attach-files permission"})
	}
	// Threads are newer still: roles that can send can start and talk in threads, roles that
	// can manage messages can manage threads (runs once per keyspace).
	if err := spaceSvc.BackfillThreadPermissions(context.Background()); err != nil {
		logger.Err("spaces", err, map[string]any{"step": "backfill thread permissions"})
	}
	// Embed Links is newer again: wherever Send Messages is granted (or denied), so is Embed
	// Links, so bots keep posting where they could (runs once per keyspace).
	if err := spaceSvc.BackfillEmbedLinksPermission(context.Background()); err != nil {
		logger.Err("spaces", err, map[string]any{"step": "backfill embed-links permission"})
	}
	if d.Federation != nil {
		// Changes to a space hosted here reach the instances mirroring it; a member's
		// join/leave/invite in a space hosted elsewhere goes to that instance. The engine
		// serves remote members through this instance so their joins post the notice too.
		spaceSvc.SetFederator(d.Federation)
		d.Federation.SetSpaces(spaceSvc)
	}
	// Nicknames: @everyone may change their own, roles that can kick or ban may manage others'
	// (runs once per keyspace). After the federator is wired, not before like the two above:
	// it skips spaces this instance only mirrors and relays the roles it changes, and both
	// need the federator to know which spaces those are.
	if err := spaceSvc.BackfillNicknamePermissions(context.Background()); err != nil {
		logger.Err("spaces", err, map[string]any{"step": "backfill nickname permissions"})
	}
	// Role positions: unique and >= 1 in every space hosted here, legacy ties settled with the
	// newer role below (runs once per keyspace). After the federator, for the same reasons.
	if err := spaceSvc.BackfillRolePositions(context.Background()); err != nil {
		logger.Err("spaces", err, map[string]any{"step": "backfill role positions"})
	}
	// Event reminders arrive as a PM from the instance's official account, so they reach every
	// app a person has, phones included. After the federator, which says what is a mirror.
	inst := newInstanceService(d, userRepo, sessionRepo)
	if err := inst.ProvisionSystemAccount(context.Background()); err != nil {
		logger.Err("spaces", err, map[string]any{"step": "official account for event reminders"})
	}
	spaceSvc.StartEventWorker(context.Background(), inst.Notify)
	spaceHandler := spaces.NewHandler(spaceSvc, d.Config)

	// Both public invite formats do the same lookup. Share one address limit.
	preview := sharedLimiter("invite_preview", 60, time.Minute, clientKey)
	d.App.Get("/spaces/invites/:code", preview, spaceHandler.InvitePreview)
	// The same, as <meta> tags the web client's nginx puts in the /invite/:code page.
	d.App.Get("/link-preview/invite/:code", preview, spaceHandler.InviteLinkPreview)
	d.App.Get("/spaces/:id/widget.json", ipLimiter(60, time.Minute), spaceHandler.Widget)

	r := d.App.Group("/spaces", requireAuth)
	// Previewing a Discord template makes the instance ask discord.com for it. Registered
	// first, ahead of the /:id routes.
	r.Get("/templates/discord/:code", perUserLimiter(10, time.Minute), spaceHandler.PreviewDiscordTemplate)
	r.Get("", spaceHandler.List)
	r.Get("/:id/invites", spaceHandler.ListInvites)
	r.Delete("/:id/invites/:code", spaceHandler.DeleteInvite)
	r.Patch("/:id/vanity-url", perUserLimiter(10, time.Minute), spaceHandler.SetVanityURL)
	r.Get("/:id/audit-log", spaceHandler.ListAuditLog)
	r.Get("/:id/emojis", spaceHandler.ListEmojis)
	r.Post("/:id/emojis", perUserLimiter(10, time.Minute), spaceHandler.PostEmoji)
	// Bulk upload: up to spaces.MaxEmojiBulkFiles images a request on a budget of its own,
	// so filling a space's 50 slots takes one minute rather than five, without loosening the
	// single route.
	r.Post("/:id/emojis/bulk", perUserLimiter(5, time.Minute), spaceHandler.PostEmojisBulk)
	r.Patch("/:id/emojis/:emojiId", spaceHandler.PatchEmoji)
	r.Delete("/:id/emojis/:emojiId", spaceHandler.DeleteEmoji)

	// Custom emoji across every space the caller is in, plus by-id resolution for emoji
	// used outside their home space (a PM, another space).
	e := d.App.Group("/emojis", requireAuth)
	e.Get("", spaceHandler.ListMyEmojis)
	e.Get("/:emojiId", spaceHandler.GetEmojiByID)
	r.Get("/:id/members", perUserLimiter(30, time.Minute), spaceHandler.Members)
	// Space profiles: one member (":userId" may be "@me"), a profile edit, and the caller's
	// own space avatar and banner uploads.
	r.Get("/:id/members/:userId", perUserLimiter(60, time.Minute), spaceHandler.GetMember)
	r.Patch("/:id/members/:userId", perUserLimiter(20, time.Minute), spaceHandler.PatchMember)
	r.Post("/:id/members/@me/avatar", perUserLimiter(10, time.Minute), spaceHandler.PostMemberAvatar)
	r.Post("/:id/members/@me/banner", perUserLimiter(10, time.Minute), spaceHandler.PostMemberBanner)
	r.Delete("/:id/members/:userId", spaceHandler.KickMember)
	// A member's roles: the whole list, or one role added / removed (Discord's Add / Remove
	// Guild Member Role, what role bots call). One budget across the three, so alternating
	// between them buys nothing.
	memberRolesLimit := sharedLimiter("member_roles", 120, time.Minute, accountKey)
	r.Put("/:id/members/:userId/roles", memberRolesLimit, spaceHandler.PutMemberRoles)
	r.Put("/:id/members/:userId/roles/:roleId", memberRolesLimit, spaceHandler.PutMemberRole)
	r.Delete("/:id/members/:userId/roles/:roleId", memberRolesLimit, spaceHandler.DeleteMemberRole)
	// Moderators' private notes on a person, and how many each person has.
	r.Get("/:id/notes", perUserLimiter(60, time.Minute), spaceHandler.MemberNoteCounts)
	r.Get("/:id/members/:userId/notes", perUserLimiter(120, time.Minute), spaceHandler.ListMemberNotes)
	r.Post("/:id/members/:userId/notes", perUserLimiter(20, time.Minute), spaceHandler.AddMemberNote)
	r.Delete("/:id/members/:userId/notes/:noteId", perUserLimiter(60, time.Minute), spaceHandler.DeleteMemberNote)
	// Its bots, for those who manage it (bot_trust.go). Asks each bot's home what it asks for.
	r.Get("/:id/bots", perUserLimiter(30, time.Minute), spaceHandler.ListBots)
	r.Delete("/:id/bots/:botId/reports", perUserLimiter(30, time.Minute), spaceHandler.DismissBotReports)
	// Events: what is on in the space, and each member's answer.
	r.Get("/:id/events", perUserLimiter(60, time.Minute), spaceHandler.ListEvents)
	r.Post("/:id/events", perUserLimiter(10, time.Minute), spaceHandler.CreateEvent)
	r.Patch("/:id/events/:eventId", perUserLimiter(30, time.Minute), spaceHandler.PatchEvent)
	r.Delete("/:id/events/:eventId", perUserLimiter(30, time.Minute), spaceHandler.DeleteEvent)
	r.Post("/:id/events/:eventId/cover", perUserLimiter(10, time.Minute), spaceHandler.PostEventCover)
	r.Delete("/:id/events/:eventId/cover", perUserLimiter(10, time.Minute), spaceHandler.DeleteEventCover)
	r.Put("/:id/events/:eventId/rsvp", perUserLimiter(30, time.Minute), spaceHandler.PutEventRSVP)
	r.Delete("/:id/events/:eventId/rsvp", perUserLimiter(30, time.Minute), spaceHandler.DeleteEventRSVP)
	r.Get("/:id/events/:eventId/people", perUserLimiter(60, time.Minute), spaceHandler.EventPeople)
	d.App.Get("/users/@me/events", requireAuth, perUserLimiter(60, time.Minute), spaceHandler.MyEvents)
	// Timeouts: a member may only read for a while.
	r.Get("/:id/automod/rules", perUserLimiter(60, time.Minute), spaceHandler.ListAutomodRules)
	r.Post("/:id/automod/rules", perUserLimiter(20, time.Minute), spaceHandler.PutAutomodRule)
	r.Put("/:id/automod/rules/:ruleId", perUserLimiter(30, time.Minute), spaceHandler.PutAutomodRule)
	r.Delete("/:id/automod/rules/:ruleId", perUserLimiter(30, time.Minute), spaceHandler.DeleteAutomodRule)
	// How many members come from where, and removing those the space no longer lets in.
	r.Get("/:id/instances", perUserLimiter(30, time.Minute), spaceHandler.ListInstances)
	r.Post("/:id/instances/remove-outsiders", perUserLimiter(60, time.Minute), spaceHandler.RemoveOutsiders)
	r.Get("/:id/timeouts", perUserLimiter(60, time.Minute), spaceHandler.ListTimeouts)
	r.Put("/:id/members/:userId/timeout", perUserLimiter(30, time.Minute), spaceHandler.TimeOutMember)
	r.Delete("/:id/members/:userId/timeout", perUserLimiter(30, time.Minute), spaceHandler.EndTimeout)
	r.Post("/:id/bans/:userId", spaceHandler.BanMember)
	r.Delete("/:id/bans/:userId", spaceHandler.UnbanMember)
	r.Get("/:id/bans", spaceHandler.ListBans)
	// A banned person's own ban and their one appeal against it; :id may be id@domain.
	r.Get("/:id/bans/@me", perUserLimiter(30, time.Minute), spaceHandler.OwnBan)
	r.Post("/:id/bans/@me/appeal", perUserLimiter(5, time.Hour), spaceHandler.AppealBan)
	r.Post("/:id/bans/:userId/appeal/deny", spaceHandler.DenyBanAppeal)
	r.Post("/:id/leave", spaceHandler.Leave)
	r.Post("/:id/transfer-ownership", spaceHandler.TransferOwnership)
	r.Get("/:id/roles", spaceHandler.ListRoles)
	r.Post("/:id/roles", perUserLimiter(20, time.Minute), spaceHandler.CreateRole)
	// Role positions in one request (Discord's Modify Guild Role Positions).
	r.Patch("/:id/roles", spaceHandler.ReorderRoles)
	r.Patch("/:id/roles/:roleId", spaceHandler.UpdateRole)
	r.Delete("/:id/roles/:roleId", spaceHandler.DeleteRole)
	r.Get("/:id/rooms/:roomId/overrides", spaceHandler.ListRoomOverrides)
	r.Put("/:id/rooms/:roomId/overrides/:roleId", spaceHandler.PutRoomOverride)
	r.Delete("/:id/rooms/:roomId/overrides/:roleId", spaceHandler.DeleteRoomOverride)
	r.Patch("/:id/rooms/:roomId", spaceHandler.PatchRoom)
	r.Delete("/:id/rooms/:roomId", spaceHandler.DeleteRoom)
	r.Get("/:id/rooms/:roomId/overrides/users", spaceHandler.ListRoomUserOverrides)
	r.Put("/:id/rooms/:roomId/overrides/users/:userId", spaceHandler.PutRoomUserOverride)
	r.Delete("/:id/rooms/:roomId/overrides/users/:userId", spaceHandler.DeleteRoomUserOverride)
	// Anti-spam/raid: invite minting and invite joins per account.
	r.Post("/:id/invites", perUserLimiter(20, time.Minute), spaceHandler.CreateInvite)
	r.Post("/invites/:code/join", perUserLimiter(20, time.Minute), spaceHandler.JoinByInvite)
	r.Post("/:id/rooms/reorder", spaceHandler.ReorderRooms)
	r.Post("/:id/rooms/move", spaceHandler.MoveChannel)
	r.Post("/:id/rooms", perUserLimiter(20, time.Minute), spaceHandler.PostRoom)
	r.Get("/:id/rooms", spaceHandler.GetRooms)
	r.Post("/:id/ack-all", spaceHandler.AckAll)
	r.Post("/:id/resync", spaceHandler.Resync)
	r.Post("/:id/icon", perUserLimiter(10, time.Minute), spaceHandler.PostSpaceIcon)
	r.Post("/:id/banner", perUserLimiter(10, time.Minute), spaceHandler.PostSpaceBanner)
	r.Delete("/:id/banner", perUserLimiter(10, time.Minute), spaceHandler.DeleteSpaceBanner)
	r.Patch("/:id", spaceHandler.PatchSpace)
	r.Delete("/:id", spaceHandler.DeleteSpace)
	r.Get("/:id", spaceHandler.Get)
	// Creating a space is rare for a person and a favourite of spam farms: 5/min per account.
	r.Post("", perUserLimiter(5, time.Minute), spaceHandler.Create)
}
