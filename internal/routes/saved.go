package routes

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/saved"
)

// registerSavedRoutes mounts a person's saved messages and starts the worker that delivers
// their reminders. RequireAuth refuses OAuth2 tokens and the handler refuses bots: the list
// is the person's own.
func registerSavedRoutes(d Deps, requireAuth fiber.Handler, msgs *messages.Service) {
	svc := saved.NewService(saved.NewStore(d.Scylla), msgs, d.Redis, d.Config.Database.Redis.CachePrefix, d.Config.Stargate.Region)
	svc.StartWorker(context.Background())
	h := saved.NewHandler(svc, messages.ReadError)
	d.App.Get("/users/@me/saved-messages", requireAuth, perUserLimiter(60, time.Minute), h.List)
	d.App.Put("/users/@me/saved-messages/:room_id/:message_id", requireAuth, perUserLimiter(60, time.Minute), h.Put)
	d.App.Delete("/users/@me/saved-messages/:message_id", requireAuth, perUserLimiter(120, time.Minute), h.Delete)
}
