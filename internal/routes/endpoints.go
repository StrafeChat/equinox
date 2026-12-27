package routes

import (
	"context"
	"errors"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/commands"
	"github.com/StrafeChat/equinox/internal/modules/endpoints"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func newEndpoints(d Deps) *endpoints.Service {
	return endpoints.NewService(endpoints.NewStore(d.Scylla), d.Redis, d.Config.Database.Redis.CachePrefix, d.Config.BotEndpointsAllowPrivate, commands.NewStore(d.Scylla).SealKey)
}

// registerEndpointRoutes mounts a bot's endpoint under /applications.
func registerEndpointRoutes(d Deps, r fiber.Router, apps *applications.Service, notify func(ctx context.Context, userID int64, text string) error) {
	d.Endpoints.SetApplications(apps)
	d.Endpoints.SetNotify(notify)
	h := endpoints.NewHandler(d.Endpoints)
	read := sharedLimiter("endpoint_read", 60, time.Minute, accountKey)
	r.Get("/:id/endpoint", read, h.Get)
	r.Get("/:id/endpoint/deliveries", read, h.Deliveries)
	// Each makes this instance call an address of the caller's choosing, twice.
	r.Put("/:id/endpoint", perUserLimiter(10, time.Minute), h.Put)
	r.Delete("/:id/endpoint", perUserLimiter(10, time.Minute), h.Delete)
}

type endpointReader struct {
	spaces *spaces.Service
	rooms  rooms.Repository
	msgs   *messages.Service
}

func (r endpointReader) IsMember(ctx context.Context, spaceID, userID int64) (bool, error) {
	return r.spaces.IsMember(ctx, spaceID, userID)
}

func (r endpointReader) Participants(ctx context.Context, roomID int64) ([]int64, error) {
	return r.rooms.GetParticipants(ctx, roomID)
}

func (r endpointReader) Message(ctx context.Context, botID, roomID, messageID int64) (map[string]any, error) {
	m, reactions, err := r.msgs.Get(ctx, botID, roomID, messageID)
	if err != nil {
		if status, _ := commands.Refusal(err); status < 500 || errors.Is(err, messages.ErrMessageNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if m.Ciphertext != "" {
		return nil, nil
	}
	if room, err := r.rooms.GetByID(ctx, roomID); err != nil {
		return nil, err
	} else if messages.Encrypted(room) {
		return nil, nil
	}
	return r.msgs.MessageJSON(ctx, m, reactions), nil
}
