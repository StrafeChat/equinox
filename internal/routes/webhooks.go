package routes

import (
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/webhooks"
)

// newWebhookHooks is the part of the webhooks module a spaces service calls when a room's
// encryption changes, its audience narrows or it goes, and when a member leaves
// (spaces.WebhookHooks). Its messages service is only for the notice a bridge leaves when its
// bot leaves the space.
func newWebhookHooks(d Deps, roomRepo rooms.Repository, spaceSvc *spaces.Service, userRepo auth.UserRepository) spaces.WebhookHooks {
	msgSvc := messages.NewService(messages.NewRepository(d.Scylla), roomRepo, userRepo, d.Redis, d.Config, spaceSvc)
	withMedia(d, msgSvc)
	if d.Federation != nil {
		msgSvc.SetFederator(d.Federation)
	}
	svc := webhooks.NewService(webhooks.NewRepository(d.Scylla), roomRepo, spaceSvc, msgSvc, userRepo, d.Redis, d.Config)
	svc.SetBridgeStore(webhooks.NewBridgeStore(d.Scylla))
	// A room going (or turning announcements off) ends follows of it and into it.
	wireAnnouncements(newAnnouncements(d, roomRepo, msgSvc, svc, spaceSvc), svc, msgSvc, spaceSvc)
	return svc
}

// registerWebhookRoutes mounts room webhooks (internal/modules/webhooks). msgSvc is the
// messages service of the messages routes, with its federator and thread hooks, which a
// webhook's message goes through.
//
// The execute and token routes take no session: the token is the credential (in the path, as
// Discord has it, or `Authorization: Webhook <token>`, which keeps it out of URLs and logs).
// Their budgets are the module's own Redis counters (per webhook, per room, failed tokens per
// address), not the in-process per-user limiter: the caller is not an account.
func registerWebhookRoutes(d Deps, requireAuth fiber.Handler, msgSvc *messages.Service, roomRepo rooms.Repository, spaceSvc *spaces.Service, userRepo auth.UserRepository) {
	svc := webhooks.NewService(webhooks.NewRepository(d.Scylla), roomRepo, spaceSvc, msgSvc, userRepo, d.Redis, d.Config)
	svc.SetBridgeStore(webhooks.NewBridgeStore(d.Scylla))
	h := webhooks.NewHandler(svc, msgSvc)
	// Bridges: every message event in a space text room reaches its bridges' feeds, reactor
	// lists name bridged people, and room objects everywhere say what a room is bridged with.
	msgSvc.SetBridgeFeed(svc)
	msgSvc.SetPuppetDirectory(svc)
	if d.Federation != nil {
		d.Federation.SetBridgeFeed(svc)
	}
	spaces.SetBridgeDirectory(svc)
	// Announcement rooms: follows are follower webhooks of this service.
	ann := newAnnouncements(d, roomRepo, msgSvc, svc, spaceSvc)
	wireAnnouncements(ann, svc, msgSvc, spaceSvc)
	registerAnnouncementRoutes(d, requireAuth, ann, msgSvc, spaceSvc)

	d.App.Post("/rooms/:id/webhooks", requireAuth, perUserLimiter(10, time.Minute), h.Create)
	d.App.Get("/rooms/:id/webhooks", requireAuth, perUserLimiter(60, time.Minute), h.ListRoom)
	d.App.Get("/spaces/:id/webhooks", requireAuth, perUserLimiter(60, time.Minute), h.ListSpace)

	// Static segments before the token parameter: /webhooks/:id/token is the reset.
	d.App.Post("/webhooks/:id/token", requireAuth, perUserLimiter(10, time.Minute), h.ResetToken)
	d.App.Get("/webhooks/:id/messages/:message_id", h.GetMessage)
	d.App.Patch("/webhooks/:id/messages/:message_id", h.EditMessage)
	d.App.Delete("/webhooks/:id/messages/:message_id", h.DeleteMessage)

	// /webhooks/:id: a manager's routes, or the token's when the header says Webhook.
	d.App.Get("/webhooks/:id", webhooks.TokenOr(h.GetWithToken), requireAuth, h.Get)
	d.App.Patch("/webhooks/:id", webhooks.TokenOr(h.PatchWithToken), requireAuth, perUserLimiter(30, time.Minute), h.Patch)
	d.App.Delete("/webhooks/:id", webhooks.TokenOr(h.DeleteWithToken), requireAuth, perUserLimiter(30, time.Minute), h.Delete)
	d.App.Post("/webhooks/:id", h.Execute)

	d.App.Get("/webhooks/:id/:token", h.GetWithToken)
	d.App.Patch("/webhooks/:id/:token", h.PatchWithToken)
	d.App.Delete("/webhooks/:id/:token", h.DeleteWithToken)
	d.App.Post("/webhooks/:id/:token", h.Execute)
	d.App.Post("/webhooks/:id/:token/github", h.GitHub)
	d.App.Get("/webhooks/:id/:token/messages/:message_id", h.GetMessage)
	d.App.Patch("/webhooks/:id/:token/messages/:message_id", h.EditMessage)
	d.App.Delete("/webhooks/:id/:token/messages/:message_id", h.DeleteMessage)

	registerBridgeRoutes(d, requireAuth, h)
}

// registerBridgeRoutes mounts bridges (masquerade): management by the room's managers (Manage
// Webhooks) and the driving bot, the driver's routes (`Authorization: Bot` of the bot that
// created the bridge, budgeted by the module's Redis counters per bridge, per puppet and per
// room), moderators' blocks, and each person's consent. Routes with a static segment come
// before the ones with a parameter in its place.
func registerBridgeRoutes(d Deps, requireAuth fiber.Handler, h *webhooks.Handler) {
	d.App.Post("/rooms/:id/bridges", requireAuth, perUserLimiter(10, time.Minute), h.CreateBridge)
	d.App.Get("/rooms/:id/bridges", requireAuth, perUserLimiter(60, time.Minute), h.ListRoomBridges)

	b := d.App.Group("/bridges", requireAuth)
	b.Put("/:id/messages/external/:ext/reactions/:emoji/:external_user_id", h.React)
	b.Delete("/:id/messages/external/:ext/reactions/:emoji/:external_user_id", h.Unreact)
	b.Get("/:id/messages/external/:ext", h.ExternalLookup)
	b.Patch("/:id/messages/external/:ext", h.EditBridged)
	b.Delete("/:id/messages/external/:ext", h.DeleteBridged)
	b.Put("/:id/messages/:message_id/reactions/:emoji/:external_user_id", h.React)
	b.Delete("/:id/messages/:message_id/reactions/:emoji/:external_user_id", h.Unreact)
	b.Get("/:id/messages/:message_id/external", h.MessageLookup)
	b.Put("/:id/messages/:message_id/external", h.LinkCopy)
	b.Patch("/:id/messages/:message_id", h.EditBridged)
	b.Delete("/:id/messages/:message_id", h.DeleteBridged)
	b.Get("/:id/messages", h.Backlog)
	b.Post("/:id/messages", h.Send)
	b.Get("/:id/puppets/:external_user_id", h.GetPuppet)
	b.Patch("/:id/puppets/:external_user_id", h.PatchPuppet)
	b.Delete("/:id/puppets/:external_user_id", h.ForgetPuppet)
	b.Get("/:id/blocks", perUserLimiter(60, time.Minute), h.ListBlocks)
	b.Put("/:id/blocks/:puppet_id", perUserLimiter(30, time.Minute), h.BlockPuppet)
	b.Delete("/:id/blocks/:puppet_id", perUserLimiter(30, time.Minute), h.UnblockPuppet)
	b.Get("/:id", perUserLimiter(60, time.Minute), h.GetBridge)
	b.Patch("/:id", perUserLimiter(30, time.Minute), h.PatchBridge)
	b.Delete("/:id", perUserLimiter(30, time.Minute), h.DeleteBridge)

	// Consent: the account default, a member's own choice per space, a space's mode.
	d.App.Get("/users/@me/bridge-consent", requireAuth, h.GetAccountConsent)
	d.App.Put("/users/@me/bridge-consent", requireAuth, perUserLimiter(20, time.Minute), h.PutAccountConsent)
	d.App.Get("/spaces/:id/members/@me/bridge-consent", requireAuth, h.GetMySpaceConsent)
	d.App.Put("/spaces/:id/members/@me/bridge-consent", requireAuth, perUserLimiter(20, time.Minute), h.PutMySpaceConsent)
	d.App.Get("/spaces/:id/bridge-consent", requireAuth, h.GetSpaceMode)
	d.App.Put("/spaces/:id/bridge-consent", requireAuth, perUserLimiter(10, time.Minute), h.PutSpaceMode)
}
