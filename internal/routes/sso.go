package routes

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/sso"
	"github.com/StrafeChat/equinox/internal/safego"
)

// setupSSORoutes is single sign-on (SSO_MODE): the sign-in half on the /auth group (behind the
// same IP-ban gate as every other way in) and the account half under /users/@me. Nothing is
// registered while SSO is off, so every route is a 404 and /auth/login takes no link tickets.
func setupSSORoutes(d Deps, authGroup fiber.Router, svc auth.Service, h *auth.Handler, userRepo auth.UserRepository, requireAuth fiber.Handler) {
	if !d.Config.SSO.Enabled() {
		return
	}
	backend, ok := svc.(auth.SSOBackend)
	if !ok {
		return
	}
	var store sso.Store = sso.NewMemoryStore()
	if authState := cluster.ScyllaAuthStateAuthority(); authState != nil {
		store = sso.NewScyllaStore(authState)
	} else if d.Redis != nil {
		store = sso.NewRedisStore(d.Redis, auth.RedisKeyPrefix(d.Config))
	}
	s := sso.NewService(d.Config, sso.NewRepository(d.Scylla), store, userRepo, backend, nil)
	sh := sso.NewHandler(s)

	// The token an SSO re-authentication hands out works wherever a password confirms
	// something, and /auth/login takes a password to link an identity on an SSO-only instance.
	auth.SetSSOStepUpVerifier(s.VerifyStepUp)
	h.SetSSOLinkTickets(s.LinkTicketValid)

	ipLimiter := func(max int) fiber.Handler {
		return limiter.New(limiter.Config{KeyGenerator: clientKey, Max: max, Expiration: time.Minute, LimitReached: rateLimited})
	}
	startLimiter, finishLimiter := ipLimiter(20), ipLimiter(10)
	authGroup.Post("/sso/start", startLimiter, sh.Start)
	authGroup.Post("/sso/complete", finishLimiter, sh.Complete)
	authGroup.Post("/sso/register", finishLimiter, sh.Register)

	me := d.App.Group("/users/@me/sso", requireAuth)
	me.Get("", sh.Status)
	me.Post("/start", perUserLimiter(10, time.Minute), sh.Start)
	me.Post("/complete", perUserLimiter(10, time.Minute), sh.Complete)
	me.Post("/link", perUserLimiter(10, time.Minute), sh.Link)
	me.Delete("", perUserLimiter(5, time.Minute), sh.Unlink)

	// Discovery now, so a misconfigured provider shows up in the log at startup rather than at
	// the first person's sign-in. Failure is not fatal: each sign-in retries.
	safego.Go("sso", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = s.Discover(ctx)
	})
}
