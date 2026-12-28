package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/federation"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/oauth"
	"github.com/StrafeChat/equinox/internal/modules/relationships"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spacelayout"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/users"
	"github.com/StrafeChat/equinox/internal/profilemedia"
)

// relationshipResolver adapts federation's handle lookup to the relationships handler,
// which wants an HTTP status per failure but must not import the federation package
// (federation imports relationships for the inbound side).
type relationshipResolver struct {
	fed *federation.Service
}

func (r relationshipResolver) ResolveHandle(ctx context.Context, handle string) (*auth.User, error) {
	u, err := r.fed.ResolveHandle(ctx, handle)
	if err == nil {
		return u, nil
	}
	status, msg := http.StatusInternalServerError, "internal error"
	var peerReply *federation.StatusError
	switch {
	case errors.Is(err, federation.ErrInvalidHandle):
		status, msg = http.StatusBadRequest, err.Error()
	case errors.Is(err, federation.ErrRemoteUserNotFound):
		status, msg = http.StatusNotFound, err.Error()
		if !strings.Contains(handle, "@") {
			msg = "user not found"
		}
	case errors.Is(err, federation.ErrPeerNotAllowed):
		status, msg = http.StatusForbidden, err.Error()
	case errors.Is(err, federation.ErrRemoteUnavailable):
		status, msg = http.StatusBadGateway, federation.ErrRemoteUnavailable.Error()
	case errors.As(err, &peerReply):
		status, msg = http.StatusBadGateway, "the other instance refused the request"
		logger.Err("relationships", err, map[string]any{"handle": handle})
	default:
		logger.Err("relationships", err, map[string]any{"handle": handle})
	}
	return nil, &relationships.ResolveError{Status: status, Message: msg}
}

func SetupUsersRoutes(d Deps) {
	userRepo := auth.NewCachedUserRepository(auth.NewUserRepository(d.Scylla), d.Redis, d.Config)
	sessionRepo := auth.NewCachedSessionRepository(auth.NewSessionRepository(d.Scylla), d.Redis, d.Config)
	requireAuth := middleware.RequireAuth(sessionRepo, userRepo)

	twoFactorRepo := auth.NewTwoFactorRepository(d.Scylla)
	authSvc := auth.NewService(d.Config, userRepo, sessionRepo, twoFactorRepo, d.Redis)
	wireMail(d, authSvc)
	authHandler := auth.NewHandler(authSvc)

	relRepo := relationships.NewRepository(d.Scylla)
	relSvc := relationships.NewService(relRepo, userRepo, d.Redis, d.Config)
	relHandler := relationships.NewHandler(relSvc)
	if d.Federation != nil {
		relSvc.SetFederator(d.Federation)
		relHandler.SetHandleResolver(relationshipResolver{d.Federation})
	}

	roomsRepo := rooms.NewRepository(d.Scylla, rooms.WithMessagePreviewRecovery(d.Config.Stargate.RoomPreviewRecovery))
	usersHandler := users.NewHandler(userRepo, roomsRepo, d.Redis, d.Config)
	imageIndex := profilemedia.Manifest{DB: d.Scylla}
	usersHandler.SetImageIndex(imageIndex)
	profilemedia.Store{Config: d.Config.Nebula, Index: imageIndex}.StartRetries(context.Background(), imageIndex)
	if d.Federation != nil {
		usersHandler.SetFederator(d.Federation)
	}
	// A bot's profile is edited by its application's owner with the same machinery as a
	// person's own (limits, Nebula storage, USER_UPDATE fan-out).
	usersHandler.SetApplications(applications.NewRepository(d.Scylla))
	// Mutual friends and spaces on profiles, from the spaces module's own membership index.
	usersHandler.SetSpaceLister(spaceIndex{repo: spaces.NewRepository(d.Scylla)})
	d.App.Patch("/applications/:id/bot", requireAuth, usersHandler.PatchBotProfile)
	d.App.Post("/applications/:id/bot/avatar", requireAuth, perUserLimiter(10, time.Minute), usersHandler.PostBotAvatar)
	d.App.Post("/applications/:id/bot/banner", requireAuth, perUserLimiter(10, time.Minute), usersHandler.PostBotBanner)
	d.App.Post("/applications/:id/icon", requireAuth, perUserLimiter(10, time.Minute), usersHandler.PostApplicationIcon)

	// The two endpoints an OAuth2 access token may call about the account. They are
	// registered before the /users/@me group below so their scoped auth runs instead of
	// the group's session-or-bot-only auth (Fiber matches in registration order).
	d.App.Get("/users/@me", middleware.RequireAuthScoped(sessionRepo, userRepo, oauth.ScopeIdentify, oauth.ScopeEmail), usersHandler.Me)
	spaceHandler := spaces.NewHandler(spaces.NewService(spaces.NewRepository(d.Scylla), roomsRepo, userRepo, d.Redis, d.Config), d.Config)
	d.App.Get("/users/@me/spaces", middleware.RequireAuthScoped(sessionRepo, userRepo, oauth.ScopeSpaces), spaceHandler.MySpaces)
	mountMyConnections(d, sessionRepo, userRepo)
	d.App.Get("/users/:id/mutuals", requireAuth, perUserLimiter(120, time.Minute), usersHandler.Mutuals)

	// /users/@me - current user
	me := d.App.Group("/users/@me", requireAuth)
	me.Patch("", perUserLimiter(20, time.Minute), usersHandler.PatchMe)
	me.Post("/avatar", perUserLimiter(10, time.Minute), usersHandler.PostAvatar)
	me.Post("/banner", perUserLimiter(10, time.Minute), usersHandler.PostBanner)

	// How the person has arranged their spaces list (rail order, folders), shared by all
	// their clients; a save is pushed to their other sessions (spacelayout.EventUpdate).
	layoutHandler := spacelayout.NewHandler(d.Scylla, d.Redis, d.Config.Stargate.Region)
	me.Get("/space-layout", perUserLimiter(120, time.Minute), layoutHandler.Get)
	me.Put("/space-layout", perUserLimiter(60, time.Minute), layoutHandler.Put)

	// /users/@me/2fa - TOTP, passkeys, recovery codes.
	//
	// Every endpoint that starts a change takes the account password (set up an app, add or
	// remove a passkey, disable, regenerate codes) and re-verifies it with bcrypt, which makes
	// them an online password-guessing surface for anyone holding a stolen session -
	// requireAuth alone put no ceiling on that. Same budget as the login-time MFA routes;
	// enable gets it too, since it accepts a six-digit code. Wrong passwords also count
	// against the account itself (confirmPassword).
	twoFactorLimiter := securityLimiter("two_factor_settings", 10, time.Minute, clientKey)
	me.Get("/2fa", authHandler.TwoFactorStatus)
	me.Post("/2fa/totp/setup", twoFactorLimiter, authHandler.SetupTOTP)
	me.Post("/2fa/totp/enable", twoFactorLimiter, authHandler.EnableTOTP)
	me.Post("/2fa/totp/disable", twoFactorLimiter, authHandler.DisableTOTP)
	me.Post("/2fa/webauthn/register/begin", passkeyRegistrationLimiter("begin"), authHandler.BeginWebAuthnRegistration)
	me.Post("/2fa/webauthn/register/finish", passkeyRegistrationLimiter("finish"), authHandler.FinishWebAuthnRegistration)
	me.Post("/2fa/webauthn/verify/begin", securityLimiter("passkey_step_up", 10, time.Minute, accountKey), authHandler.BeginPasskeyStepUp)
	me.Delete("/2fa/webauthn/:credential_id", twoFactorLimiter, authHandler.DeleteWebAuthnCredential)
	me.Post("/2fa/recovery_codes/regenerate", twoFactorLimiter, authHandler.RegenerateRecoveryCodes)

	// Ask for the email verification link again. Each call is a delivery, so the same
	// budget as the unauthenticated forgot-password route, on top of the per-account
	// one-a-minute cooldown in the service.
	emailRequestLimiter := securityLimiter("email_verification", 5, 15*time.Minute, clientKey)
	me.Post("/email/verification", emailRequestLimiter, authHandler.SendVerificationEmail)

	// Changing the address (auth/handler_email_change.go). A person's session only: the
	// handlers refuse bot tokens, and requireAuth already refuses OAuth2 tokens. Every
	// route has its own limiters - never authLimiter, twoFactorLimiter or the request
	// limiter above, whose budgets other routes depend on - and the service adds a
	// per-user cooldown, a per-target cap and a failed-step-up budget in Redis.
	me.Get("/email", ipLimiter(60, time.Minute), perUserLimiter(30, time.Minute), authHandler.GetEmail)
	me.Post("/email", ipLimiter(10, time.Minute), perUserLimiter(5, 15*time.Minute), authHandler.RequestEmailChange)
	me.Post("/email/confirm", ipLimiter(10, time.Minute), perUserLimiter(10, 15*time.Minute), authHandler.ConfirmEmailChange)
	me.Post("/email/pending/resend", ipLimiter(10, time.Minute), perUserLimiter(5, 15*time.Minute), authHandler.ResendEmailChange)
	me.Delete("/email/pending", ipLimiter(30, time.Minute), perUserLimiter(10, 15*time.Minute), authHandler.CancelEmailChange)

	// /users/@me/relationships
	r := me.Group("/relationships")
	r.Get("", relHandler.Get)
	// Anti-spam: friend requests are the other mass-outreach path. 15/min per account.
	r.Post("", perUserLimiter(15, time.Minute), relHandler.Post)
	r.Put("/:user_id", perUserLimiter(15, time.Minute), relHandler.PutByID)
	r.Put("/:user_id/block", relHandler.PutBlock)
	r.Delete("/:user_id/block", relHandler.DeleteBlock)
	r.Put("/:user_id/ignore", relHandler.PutIgnore)
	r.Delete("/:user_id/ignore", relHandler.DeleteIgnore)
	r.Delete("/:user_id", relHandler.Delete)
	r.Delete("", relHandler.BulkDelete)
	r.Patch("/:user_id", relHandler.Patch)
}

// spaceIndex lists an account's spaces from space_members' per-user index (users.SpaceLister).
type spaceIndex struct{ repo spaces.Repository }

func (s spaceIndex) SpaceIDsOf(ctx context.Context, userID int64) ([]int64, error) {
	rows, err := s.repo.ListSpacesByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]int64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.SpaceID)
	}
	return out, nil
}
