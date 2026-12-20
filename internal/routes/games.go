package routes

import (
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/federation"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/games"
)

// newGamesLookup is the IGDB lookup, its covers signed by the instance's image proxy (none
// when the proxy is off).
func newGamesLookup(d Deps) *games.Lookup {
	var images games.ImageSigner
	if d.Media != nil {
		images = d.Media
	}
	return games.NewLookup(d.Config.Games, d.Redis, d.Config.Database.Redis.CachePrefix, images)
}

// SetupGamesRoutes mounts game details (IGDB, looked up by this server so clients never talk
// to it) and recent activity: the owner's switch and list, what others may see of an
// account's, and the signed federation question.
func SetupGamesRoutes(d Deps) {
	userRepo := auth.NewCachedUserRepository(auth.NewUserRepository(d.Scylla), d.Redis, d.Config)
	sessionRepo := auth.NewCachedSessionRepository(auth.NewSessionRepository(d.Scylla), d.Redis, d.Config)
	requireAuth := middleware.RequireAuth(sessionRepo, userRepo)

	// Whether IGDB is configured, never the credentials.
	logger.Info("games", "igdb=%s", setOrUnset(d.Config.Games.IGDBClientID+d.Config.Games.IGDBClientSecret))

	lookup := newGamesLookup(d)
	history := games.NewHistory(games.NewStore(d.Scylla), userRepo, lookup, d.Redis, d.Config.Database.Redis.CachePrefix)
	var requester func(fiber.Ctx) string
	if d.Federation != nil {
		history.SetFederation(d.Federation)
		requester = federation.RequesterDomain
	}
	h := games.NewHandler(lookup, history, requester)

	// Cached answers cost nothing; a miss costs one IGDB call, and a request causes at most six.
	d.App.Post("/games/lookup", requireAuth, perUserLimiter(60, time.Minute), h.Lookup)

	d.App.Get("/users/@me/recent-activity", requireAuth, perUserLimiter(60, time.Minute), h.Mine)
	d.App.Patch("/users/@me/recent-activity", requireAuth, perUserLimiter(20, time.Minute), h.Patch)
	d.App.Delete("/users/@me/recent-activity", requireAuth, perUserLimiter(30, time.Minute), h.Remove)
	d.App.Get("/users/:id/recent-activity", requireAuth, perUserLimiter(120, time.Minute), h.ForUser)

	if d.Federation != nil {
		d.App.Post(federation.BasePath+games.FederatedPath, d.Federation.RequireInstance(), perPeerLimiter(600, time.Minute), h.Federated)
	}
}
