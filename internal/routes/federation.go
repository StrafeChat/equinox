package routes

import (
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/federation"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// SetupFederationRoutes mounts the instance document and the signed server-to-server API.
// No-op when federation is off (FEDERATION_DOMAIN unset).
func SetupFederationRoutes(d Deps) {
	if d.Federation == nil {
		return
	}
	// Inbound key queries and claims are gated per requesting user exactly like the
	// client-facing ones (routes/devices.go): a shared room, or friends who do not block.
	keyUsers := auth.NewCachedUserRepository(auth.NewUserRepository(d.Scylla), d.Redis, d.Config)
	keyRooms := rooms.NewRepository(d.Scylla, rooms.WithMessagePreviewRecovery(d.Config.Stargate.RoomPreviewRecovery))
	keySpaces := spaces.NewService(spaces.NewRepository(d.Scylla), keyRooms, keyUsers, d.Redis, d.Config)
	keyGate := newRelationshipChecker(d, keyRooms, keySpaces, keyUsers)
	h := federation.NewHandler(d.Federation).WithKeyGate(keyGate)
	d.Federation.SetDeviceReachability(keyGate)

	// Discovery: peers and clients read this to find the API/gateway and the signing key.
	d.App.Get(federation.WellKnownPath, h.Instance)

	g := d.App.Group(federation.BasePath, federationLimiter())
	g.Get("/instance", h.Instance)

	s2s := d.Federation.RequireInstance()
	g.Get("/users/lookup", s2s, perPeerLimiter(600, time.Minute), h.LookupUser)
	g.Get("/users/:id", s2s, perPeerLimiter(600, time.Minute), h.GetUser)
	g.Post("/users/update", s2s, h.UserUpdated)
	g.Post("/users/delete", s2s, h.UserDeleted)
	g.Post("/users/presence", s2s, h.Presence)
	g.Post("/relationships", s2s, h.Relationship)
	g.Post("/rooms/reactions", s2s, h.ReactionAdd)
	g.Post("/rooms/reactions/delete", s2s, h.ReactionRemove)
	// Calls: the first six are asked of the room's origin, the last two are what the
	// origin pushes to everyone else.
	g.Post("/rooms/voice/join", s2s, h.VoiceJoin)
	g.Post("/rooms/voice/leave", s2s, h.VoiceLeave)
	g.Post("/rooms/voice/self", s2s, h.VoiceSelf)
	g.Post("/rooms/voice/ring", s2s, h.VoiceRing)
	g.Post("/rooms/voice/decline", s2s, h.VoiceDecline)
	g.Post("/rooms/voice/states", s2s, h.VoiceStates)
	g.Post("/rooms/voice/state", s2s, h.VoiceState)
	g.Post("/rooms/voice/call", s2s, h.VoiceCall)
	g.Post("/rooms", s2s, h.RoomCreate)
	g.Post("/rooms/bot_pm", s2s, perPeerLimiter(600, time.Minute), h.BotPMOpen)
	g.Put("/rooms/participants", s2s, h.RoomParticipants)
	g.Patch("/rooms", s2s, h.RoomPatch)
	g.Post("/rooms/typing", s2s, h.RoomTyping)
	g.Post("/rooms/messages", s2s, h.MessageCreate)
	g.Patch("/rooms/messages", s2s, h.MessageEdit)
	g.Post("/rooms/messages/delete", s2s, h.MessageDelete)
	g.Post("/rooms/pins", s2s, h.PinUpdate)
	// Spaces. Asked of the space's origin by an instance whose user is (joining as) a
	// member: invite preview, join, leave, invite, and writes/reads in its channels.
	g.Get("/spaces/invites/:code", s2s, perPeerLimiter(600, time.Minute), h.SpaceInvitePreview)
	g.Post("/spaces/join", s2s, h.SpaceJoin)
	g.Post("/spaces/leave", s2s, h.SpaceLeave)
	g.Post("/spaces/bans/own", s2s, h.SpaceOwnBan)
	g.Post("/spaces/bans/appeal", s2s, h.SpaceBanAppeal)
	g.Post("/spaces/invites", s2s, h.SpaceInviteCreate)
	g.Post("/spaces/messages", s2s, h.SpaceMessageCreate)
	g.Patch("/spaces/messages", s2s, h.SpaceMessageEdit)
	g.Post("/spaces/messages/delete", s2s, h.SpaceMessageDelete)
	g.Post("/spaces/messages/list", s2s, perPeerLimiter(600, time.Minute), h.SpaceMessagesList)
	g.Post("/spaces/messages/get", s2s, perPeerLimiter(600, time.Minute), h.SpaceMessageGet)
	g.Post("/spaces/messages/edits", s2s, perPeerLimiter(600, time.Minute), h.SpaceMessageEdits)
	g.Post("/spaces/messages/search", s2s, perPeerLimiter(120, time.Minute), h.SpaceMessagesSearch)
	g.Post("/spaces/reactions", s2s, h.SpaceReactionAdd)
	g.Post("/spaces/reactions/delete", s2s, h.SpaceReactionRemove)
	g.Post("/spaces/pins", s2s, h.SpacePin)
	g.Post("/spaces/pins/list", s2s, perPeerLimiter(600, time.Minute), h.SpacePinsList)
	// Announcement rooms: a mirror's member publishes; follower instances register their
	// follower webhooks and receive what the room publishes (announcements.go).
	g.Post("/spaces/crosspost", s2s, h.SpaceCrosspost)
	g.Post("/announcements/follow", s2s, h.AnnouncementFollowed)
	g.Post("/announcements/unfollow", s2s, h.AnnouncementUnfollowed)
	g.Post("/announcements/deliver", s2s, h.AnnouncementDelivered)
	// Management of a space hosted here by a member elsewhere, and a mirror's resync.
	g.Post("/spaces/manage", s2s, h.SpaceManage)
	g.Post("/spaces/sync", s2s, perPeerLimiter(120, time.Minute), h.SpaceSync)
	// Discover across instances: what this one lists, and joining one of those listings.
	g.Get("/discover", s2s, perPeerLimiter(60, time.Minute), h.Directory)
	g.Post("/spaces/join_listed", s2s, h.SpaceJoinListed)
	// Bots of this instance added to spaces elsewhere (federation/bots.go). Accepting is what
	// lets another instance make this one mirror a space, so it is the scarce one.
	g.Get("/bots/:id", s2s, perPeerLimiter(600, time.Minute), h.BotGet)
	g.Post("/bots/accept", s2s, perPeerLimiter(120, time.Hour), h.BotAccept)
	g.Post("/bots/installed", s2s, h.BotInstalled)
	g.Post("/bots/report", s2s, perPeerLimiter(60, time.Hour), h.BotReport)
	g.Post("/users/report", s2s, perPeerLimiter(60, time.Hour), h.UserReport)
	// Commands: a bot's here, used by people elsewhere, and what bots elsewhere answer people
	// here (federation/commands.go).
	g.Post("/bots/commands", s2s, perPeerLimiter(600, time.Minute), h.BotCommands)
	g.Post("/interactions", s2s, perPeerLimiter(1200, time.Minute), h.Interaction)
	g.Post("/interactions/reply", s2s, perPeerLimiter(1200, time.Minute), h.InteractionReply)
	// Pushed by the origin to every instance mirroring the space.
	g.Post("/spaces/update", s2s, h.SpaceUpdate)
	g.Post("/spaces/members", s2s, h.SpaceMembers)
	g.Post("/spaces/members/list", s2s, perPeerLimiter(600, time.Minute), h.SpaceMembersList)
	g.Post("/spaces/peers", s2s, h.SpacePeers)
	g.Post("/spaces/roles", s2s, h.SpaceRoles)
	g.Post("/spaces/rooms", s2s, h.SpaceRooms)
	g.Post("/spaces/emoji", s2s, h.SpaceEmoji)
	g.Post("/spaces/events", s2s, h.SpaceEvents)
	g.Post("/spaces/timeouts", s2s, h.SpaceTimeouts)
	g.Post("/spaces/threads/members", s2s, h.SpaceThreadMembers)
	g.Post("/spaces/commands", s2s, h.SpaceCommands)
	g.Post("/spaces/delete", s2s, h.SpaceDelete)
	// One peer speaks for many users, so these limits are per instance and generous; they
	// exist so a hostile peer cannot walk every account's device list or drain one-time-key
	// pools at line rate.
	g.Post("/keys/query", s2s, perPeerLimiter(600, time.Minute), h.KeysQuery)
	g.Post("/keys/claim", s2s, perPeerLimiter(300, time.Minute), h.KeysClaim)
	g.Post("/to_device", s2s, h.ToDevice)

	// Client-facing (session auth): which instances this one has federated with.
	userRepo := auth.NewCachedUserRepository(auth.NewUserRepository(d.Scylla), d.Redis, d.Config)
	sessionRepo := auth.NewCachedSessionRepository(auth.NewSessionRepository(d.Scylla), d.Redis, d.Config)
	requireAuth := middleware.RequireAuth(sessionRepo, userRepo)
	d.App.Get("/federation/peers", requireAuth, h.Peers)
}

func federationLimiter() fiber.Handler {
	// The signature check is not a rate limit: before it runs nothing is authenticated,
	// and a bad signature still costs a lookup. Per address, generous (one peer is one
	// address with many users behind it).
	return sharedLimiter("federation", 1200, time.Minute, clientKey)
}
