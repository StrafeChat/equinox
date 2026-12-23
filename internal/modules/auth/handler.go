package auth

import (
	"context"
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/captcha"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
)

type Handler struct {
	svc Service
	// captcha is nil unless the instance enabled a registration challenge.
	captcha captcha.Verifier
	// challenger is set when the provider issues its own challenges (ALTCHA); the hosted
	// providers hand the browser a site key instead and leave this nil.
	challenger captcha.Challenger
	// ssoLinkTickets reports whether a link ticket from an SSO sign-in is live; nil when SSO
	// is off (SetSSOLinkTickets).
	ssoLinkTickets func(ctx context.Context, ticket string) (bool, error)
}

// SetSSOLinkTickets lets /auth/login take a password sign-in that links an SSO identity.
func (h *Handler) SetSSOLinkTickets(fn func(ctx context.Context, ticket string) (bool, error)) {
	h.ssoLinkTickets = fn
}

// NewHandlerWithCaptcha wires an optional registration challenge. Pass nil to disable.
func NewHandlerWithCaptcha(svc Service, v captcha.Verifier) *Handler {
	h := NewHandler(svc)
	h.captcha = v
	if ch, ok := v.(captcha.Challenger); ok {
		h.challenger = ch
	}
	return h
}

// CaptchaChallenge issues a fresh challenge for a self-hosted provider.
// GET /auth/captcha/challenge
func (h *Handler) CaptchaChallenge(c fiber.Ctx) error {
	if h.challenger == nil {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "this instance's captcha does not issue challenges"})
	}
	ch, err := h.challenger.Challenge(c.Context())
	if err != nil {
		logger.Err("auth", err, map[string]any{"stage": "captcha-challenge"})
		return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	// A challenge is single-use and short-lived; nothing between here and the browser may
	// hand a cached one to a second visitor.
	c.Set("Cache-Control", "no-store")
	return c.JSON(ch)
}

func NewHandler(svc Service) *Handler {
	return &Handler{svc: svc}
}

func (h *Handler) Login(c fiber.Ctx) error {
	var in LoginInput
	if errs := ParseLoginBody(c.Body(), &in); errs != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": formatValidationErrors(errs)})
	}

	ip := c.IP()
	userAgent := c.Get("User-Agent")

	var result *LoginResult
	var err error
	if in.SSOLinkTicket != "" {
		// Signing in with a password to link the SSO identity just proven: the one password
		// sign-in an SSO-only instance still takes from everyone. The link itself is made
		// afterwards, with the new session (POST /users/@me/sso/link).
		backend, ok := h.svc.(SSOBackend)
		if h.ssoLinkTickets == nil || !ok {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "single sign-on is not enabled", "code": "sso_disabled"})
		}
		valid, terr := h.ssoLinkTickets(c.Context(), in.SSOLinkTicket)
		if terr != nil {
			logger.Err("auth", terr, map[string]any{"stage": "sso_link_ticket"})
			return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
		}
		if !valid {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "the single sign-on link has expired, start again", "code": "sso_ticket_invalid"})
		}
		result, err = backend.LoginLinkingSSO(c.Context(), in.Email, in.Password, ip, userAgent)
	} else {
		result, err = h.svc.Login(c.Context(), in.Email, in.Password, ip, userAgent)
	}
	if err != nil {
		if err == ErrInvalidCredentials {
			logger.Info("auth", "login failed: invalid credentials")
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "invalid email or password"})
		}
		if errors.Is(err, ErrSSORequired) {
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "sso_required"})
		}
		var banned *BannedError
		if errors.As(err, &banned) {
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": banned.Error(), "code": "banned", "reason": banned.Reason})
		}
		// The password was right, so telling this caller the address is unverified
		// reveals nothing they do not own. verification_email_sent lets the client say
		// "we just sent you a new link" or "check the one you already have".
		var unverified *EmailUnverifiedError
		if errors.As(err, &unverified) {
			return c.Status(http.StatusForbidden).JSON(fiber.Map{
				"error":                   unverified.Error(),
				"code":                    "email_unverified",
				"verification_email_sent": unverified.Sent,
			})
		}
		logger.Err("auth", err, map[string]any{"stage": "login"})
		return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}

	// A second factor is required: no session yet, just the challenge the client resolves
	// against POST /auth/2fa/*.
	if result.MFA != nil {
		c.Set("Cache-Control", "no-store")
		return c.Status(http.StatusOK).JSON(fiber.Map{
			"mfa_required": true,
			"mfa_token":    result.MFA.Token,
			"methods":      result.MFA.Methods,
		})
	}

	return c.Status(http.StatusOK).JSON(fiber.Map{
		"token": result.Token,
		"user":  loginUserJSON(result.User),
	})
}

func loginUserJSON(user *User) fiber.Map {
	return fiber.Map{
		"id":           id.Format(user.ID),
		"email":        user.Email,
		"username":     user.Username,
		"display_name": user.DisplayName,
	}
}

func (h *Handler) Logout(c fiber.Ctx) error {
	user := GetUser(c)
	session := GetSession(c)
	if user == nil || session == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}

	if err := h.svc.Logout(c.Context(), user.ID, session.SessionID); err != nil {
		logger.Err("auth", err, map[string]any{"user_id": user.ID})
		return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	return c.Status(http.StatusOK).JSON(fiber.Map{"ok": true})
}

func (h *Handler) LogoutAll(c fiber.Ctx) error {
	user := GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}

	if err := h.svc.LogoutAll(c.Context(), user.ID); err != nil {
		logger.Err("auth", err, map[string]any{"user_id": user.ID})
		return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	return c.Status(http.StatusOK).JSON(fiber.Map{"ok": true})
}

func (h *Handler) Register(c fiber.Ctx) error {
	var in RegisterInput
	if errs := ParseRegisterBody(c.Body(), &in); errs != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": formatValidationErrors(errs)})
	}

	// Before anything is written: a bot that can't answer the challenge should cost this
	// instance one HTTP round trip, not a user row and a claimed username.
	if h.captcha != nil {
		switch err := h.captcha.Verify(c.Context(), in.CaptchaToken, c.IP()); err {
		case nil:
		case captcha.ErrMissingToken:
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "captcha is required"})
		case captcha.ErrFailed:
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "captcha verification failed"})
		default:
			logger.Err("auth", err, map[string]any{"stage": "captcha"})
			return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "captcha provider unavailable, try again"})
		}
	}

	user, err := h.svc.Register(c.Context(), in)
	if err != nil {
		switch err {
		case ErrSSORequired:
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "sso_required"})
		case ErrInviteOnly:
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "invite-only mode enabled"})
		case ErrInviteRequired:
			// 403 with a distinct code so the client can reveal the invite field rather
			// than showing a dead end.
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "invite_required"})
		case ErrInviteInvalid:
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "invite_invalid"})
		case ErrEmailInUse:
			return c.Status(http.StatusConflict).JSON(fiber.Map{"error": "email already in use"})
		case ErrBirthdate:
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "invalid_date_of_birth"})
		case ErrInvalidEmail:
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "invalid_email"})
		case ErrDisposableEmail:
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "disposable_email"})
		case ErrUsernameTaken:
			return c.Status(http.StatusConflict).JSON(fiber.Map{"error": "username already taken"})
		case ErrWeakPassword, ErrPasswordTooLong, ErrInvalidUsername:
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		default:
			logger.Err("auth", err, map[string]any{"stage": "register"})
			return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
		}
	}

	// The verification link goes out before the response so that "check your inbox" is
	// true by the time the client shows it. A relay that is down costs the user a
	// "resend" (their next sign-in attempt sends again), never the account.
	_, verificationRequired := h.svc.EmailPolicy()
	if verificationRequired {
		if err := h.svc.SendVerificationEmail(c.Context(), user); err != nil {
			logger.Err("auth", err, map[string]any{"stage": "verification_email", "user_id": user.ID})
		}
	}

	return c.Status(http.StatusCreated).JSON(fiber.Map{
		"id":                          id.Format(user.ID),
		"email":                       user.Email,
		"username":                    user.Username,
		"display_name":                user.DisplayName,
		"created_at":                  user.CreatedAt,
		"email_verification_required": verificationRequired,
	})
}

const (
	LocalsKeyUser    = "user"
	LocalsKeySession = "session"
)

// personalSession restricts account security settings to a signed-in
// person. RequireAuth also accepts bot tokens, which have no user session.
func personalSession(c fiber.Ctx, message string) (*User, error) {
	c.Set("Cache-Control", "no-store")
	user := GetUser(c)
	if user == nil {
		return nil, c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	session := GetSession(c)
	if session == nil || session.UserID != user.ID || user.Bot || user.System || user.IsRemote() {
		return nil, c.Status(http.StatusForbidden).JSON(fiber.Map{"error": message, "code": "session_required"})
	}
	return user, nil
}

func GetUser(c fiber.Ctx) *User {
	v := c.Locals(LocalsKeyUser)
	if u, ok := v.(*User); ok {
		return u
	}
	return nil
}

func GetSession(c fiber.Ctx) *Session {
	v := c.Locals(LocalsKeySession)
	if s, ok := v.(*Session); ok {
		return s
	}
	return nil
}
