package routes

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"

	"github.com/StrafeChat/equinox/internal/federation"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/connections"
	"github.com/StrafeChat/equinox/internal/modules/oauth"
)

// newConnectionsService builds the connections service from the configuration (routes and the
// account-deletion pipeline both use it).
func newConnectionsService(d Deps, userRepo auth.UserRepository) *connections.Service {
	c := d.Config.Connections
	svc := connections.NewService(connections.NewRepository(d.Scylla), userRepo, d.Redis, connections.Config{
		WebURL:              d.Config.App.WebURL,
		APIBase:             c.APIBase,
		InstanceName:        d.Config.Mail.InstanceName,
		PLCDirectory:        c.PLCDirectory,
		GitHubClientID:      c.GitHubClientID,
		GitHubClientSecret:  c.GitHubClientSecret,
		DiscordClientID:     c.DiscordClientID,
		DiscordClientSecret: c.DiscordClientSecret,
		AllowPrivate:        c.AllowPrivate,
		RedisPrefix:         d.Config.Database.Redis.CachePrefix,
		Region:              d.Config.Stargate.Region,
	})
	if d.Federation != nil {
		svc.SetFederation(d.Federation)
	}
	return svc
}

func connectionsHandler(d Deps, svc *connections.Service) *connections.Handler {
	isScoped := func(c fiber.Ctx) bool { return c.Locals(middleware.LocalsKeyScopes) != nil }
	var requester func(fiber.Ctx) string
	if d.Federation != nil {
		requester = federation.RequesterDomain
	}
	return connections.NewHandler(svc, isScoped, requester)
}

// mountMyConnections is GET /users/@me/connections, which an OAuth2 token with the
// `connections` scope may call too. SetupUsersRoutes mounts it before its /users/@me group,
// whose session-only auth would refuse such a token first (Fiber runs a group's handlers for
// every route under its prefix registered after it).
func mountMyConnections(d Deps, sessionRepo auth.SessionRepository, userRepo auth.UserRepository) {
	scoped := middleware.RequireAuthScoped(sessionRepo, userRepo, oauth.ScopeConnections)
	h := connectionsHandler(d, newConnectionsService(d, userRepo))
	d.App.Get("/users/@me/connections", scoped, h.Mine)
}

// SetupConnectionsRoutes mounts profile connections (internal/modules/connections): the
// owner's management routes, what others may see of an account's, the OAuth callbacks, the AT
// Protocol client document, the public page's data and the signed federation question.
func SetupConnectionsRoutes(d Deps) {
	userRepo := auth.NewCachedUserRepository(auth.NewUserRepository(d.Scylla), d.Redis, d.Config)
	sessionRepo := auth.NewCachedSessionRepository(auth.NewSessionRepository(d.Scylla), d.Redis, d.Config)
	requireAuth := middleware.RequireAuth(sessionRepo, userRepo)

	svc := newConnectionsService(d, userRepo)
	svc.StartRecheckWorker(context.Background())
	h := connectionsHandler(d, svc)
	ipLimiter := func(max int, per time.Duration) fiber.Handler {
		return limiter.New(limiter.Config{KeyGenerator: clientKey, Max: max, Expiration: per, LimitReached: rateLimited})
	}

	d.App.Get("/connections/providers", ipLimiter(60, time.Minute), h.Providers)
	d.App.Get("/connections/bluesky/client-metadata.json", ipLimiter(120, time.Minute), h.BlueskyClientMetadata)
	d.App.Get("/connections/:provider/callback", ipLimiter(30, time.Minute), h.Callback)
	d.App.Get("/public/users/:username", ipLimiter(60, time.Minute), h.Public)

	d.App.Patch("/users/@me/connections/settings", requireAuth, perUserLimiter(20, time.Minute), h.PatchSettings)
	d.App.Post("/users/@me/connections/:provider", requireAuth, perUserLimiter(20, time.Minute), h.Start)
	// Each verify fetches from somewhere else: at most one every 10 s, 20 an hour.
	d.App.Post("/users/@me/connections/:provider/verify", requireAuth, perUserLimiter(6, time.Minute), perUserLimiter(20, time.Hour), h.Verify)
	d.App.Patch("/users/@me/connections/:provider/:external_id", requireAuth, perUserLimiter(30, time.Minute), h.Update)
	d.App.Post("/users/@me/connections/:provider/:external_id/recheck", requireAuth, perUserLimiter(6, time.Minute), perUserLimiter(20, time.Hour), h.Recheck)
	d.App.Delete("/users/@me/connections/:provider/:external_id", requireAuth, perUserLimiter(30, time.Minute), h.Remove)
	d.App.Get("/users/:id/connections", requireAuth, perUserLimiter(120, time.Minute), h.ForUser)

	if d.Federation != nil {
		d.App.Post(federation.BasePath+"/users/connections", d.Federation.RequireInstance(), perPeerLimiter(600, time.Minute), h.Federated)
	}
}
