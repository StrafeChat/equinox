package routes

import (
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/announcements"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/webhooks"
)

// newAnnouncements builds the announcements module over a messages and a webhooks service.
// Several of each exist (one per wiring site); the module itself is stateless over Scylla and
// Redis, so each site gets its own.
func newAnnouncements(d Deps, roomRepo rooms.Repository, msgSvc *messages.Service, hooks *webhooks.Service, spaceSvc *spaces.Service) *announcements.Service {
	prefix := ""
	if d.Config != nil {
		prefix = d.Config.Database.Redis.CachePrefix
	}
	svc := announcements.NewService(announcements.NewRepository(d.Scylla), roomRepo, msgSvc, hooks, spaceSvc, d.Redis, prefix)
	if d.Federation != nil {
		svc.SetFederator(d.Federation)
	}
	return svc
}

// wireAnnouncements hooks the module into one set of services: the webhooks service tells it
// when a follow ends, the messages service when a published message is edited or deleted, the
// spaces service when a room stops being an announcement room or goes.
func wireAnnouncements(ann *announcements.Service, hooks *webhooks.Service, msgSvc *messages.Service, spaceSvc *spaces.Service) {
	hooks.SetFollowerHooks(ann)
	msgSvc.SetAnnouncementHooks(ann)
	msgSvc.SetRoleNamer(spaceSvc)
	spaceSvc.SetAnnouncementHooks(ann)
}

// registerAnnouncementRoutes mounts follow and publish (and the federation engine's end).
func registerAnnouncementRoutes(d Deps, requireAuth fiber.Handler, ann *announcements.Service, msgSvc *messages.Service, spaceSvc *spaces.Service) {
	if d.Federation != nil {
		d.Federation.SetAnnouncements(ann)
		d.Federation.SetRoleNamer(spaceSvc)
	}
	h := announcements.NewHandler(ann, func(c fiber.Ctx, m *messages.Message) error {
		return c.JSON(msgSvc.MessageJSON(c.Context(), m, nil))
	})
	d.App.Post("/rooms/:id/followers", requireAuth, perUserLimiter(10, time.Minute), h.Follow)
	d.App.Post("/rooms/:id/messages/:message_id/crosspost", requireAuth, perUserLimiter(30, time.Minute), h.Publish)
}
