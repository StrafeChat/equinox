package routes

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/scheduled"
)

func newScheduledService(d Deps, msgs *messages.Service) *scheduled.Service {
	return scheduled.NewService(scheduled.NewStore(d.Scylla), msgs, newBanChecker(d), d.Redis, d.Config.Database.Redis.CachePrefix, d.Config.Stargate.Region)
}

// registerScheduledRoutes mounts a person's scheduled messages and starts the worker that sends
// them. msgs is the service POST /rooms/:id/messages uses, federator and thread hooks included.
func registerScheduledRoutes(d Deps, requireAuth fiber.Handler, msgs *messages.Service) {
	svc := newScheduledService(d, msgs)
	svc.StartWorker(context.Background())
	h := scheduled.NewHandler(svc)
	const base = "/users/@me/scheduled-messages"
	d.App.Get(base, requireAuth, perUserLimiter(60, time.Minute), h.List)
	d.App.Post(base, requireAuth, perUserLimiter(20, time.Minute), h.Create)
	d.App.Patch(base+"/:id", requireAuth, perUserLimiter(60, time.Minute), h.Edit)
	d.App.Delete(base+"/:id", requireAuth, perUserLimiter(60, time.Minute), h.Cancel)
	// As many as POST /rooms/:id/messages.
	d.App.Post(base+"/:id/send", requireAuth, perUserLimiter(15, 10*time.Second), h.Send)
}
