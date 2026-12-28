package sso

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type Handler struct{ svc *Service }

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// errorStatus maps the module's and auth's errors to a status and a stable code.
func errorStatus(err error) (int, string) {
	var banned *auth.BannedError
	switch {
	case errors.As(err, &banned):
		return http.StatusForbidden, "banned"
	case errors.Is(err, ErrDisabled):
		return http.StatusNotFound, "sso_disabled"
	case errors.Is(err, ErrUnavailable):
		return http.StatusServiceUnavailable, "sso_unavailable"
	case errors.Is(err, ErrBadRequest):
		return http.StatusBadRequest, "invalid_body"
	case errors.Is(err, ErrStateInvalid):
		return http.StatusBadRequest, "sso_state_invalid"
	case errors.Is(err, ErrTicketInvalid):
		return http.StatusBadRequest, "sso_ticket_invalid"
	case errors.Is(err, ErrWrongAccount):
		return http.StatusForbidden, "sso_wrong_account"
	case errors.Is(err, ErrProvider):
		return http.StatusBadGateway, "sso_provider_error"
	case errors.Is(err, ErrEmailMissing):
		return http.StatusForbidden, "sso_email_unverified"
	case errors.Is(err, ErrEmailDomain):
		return http.StatusForbidden, "sso_email_domain"
	case errors.Is(err, ErrNoAccount):
		return http.StatusForbidden, "sso_no_account"
	case errors.Is(err, ErrIdentityBlocked):
		return http.StatusForbidden, "sso_identity_blocked"
	case errors.Is(err, ErrIdentityTaken):
		return http.StatusConflict, "sso_identity_taken"
	case errors.Is(err, ErrRegistering):
		return http.StatusConflict, "sso_registering"
	case errors.Is(err, ErrAlreadyLinked):
		return http.StatusConflict, "sso_already_linked"
	case errors.Is(err, ErrNotLinked):
		return http.StatusNotFound, "sso_not_linked"
	case errors.Is(err, ErrIdentityMismatch):
		return http.StatusForbidden, "sso_identity_mismatch"
	case errors.Is(err, ErrUnlinkRequired):
		return http.StatusForbidden, "sso_required"
	case errors.Is(err, ErrUnlinkNoPassword):
		return http.StatusConflict, "sso_no_password"
	case errors.Is(err, ErrBirthdate):
		return http.StatusBadRequest, "invalid_date_of_birth"
	case errors.Is(err, auth.ErrUsernameTaken):
		return http.StatusConflict, "username_taken"
	case errors.Is(err, auth.ErrInvalidUsername):
		return http.StatusBadRequest, "invalid_username"
	case errors.Is(err, auth.ErrEmailInUse):
		return http.StatusConflict, "email_in_use"
	case errors.Is(err, auth.ErrDisposableEmail):
		return http.StatusBadRequest, "disposable_email"
	case errors.Is(err, auth.ErrInvalidEmail):
		return http.StatusBadRequest, "invalid_email"
	}
	return 0, ""
}

func (h *Handler) fail(c fiber.Ctx, err error) error {
	c.Set("Cache-Control", "no-store")
	if status, code := errorStatus(err); status != 0 {
		body := fiber.Map{"error": err.Error(), "code": code}
		var banned *auth.BannedError
		if errors.As(err, &banned) {
			body["reason"] = banned.Reason
		}
		return c.Status(status).JSON(body)
	}
	logger.Err("sso", err, map[string]any{"path": c.Path()})
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

func loginJSON(res *auth.LoginResult) fiber.Map {
	if res.MFA != nil {
		return fiber.Map{"mfa_required": true, "mfa_token": res.MFA.Token, "methods": res.MFA.Methods}
	}
	return fiber.Map{
		"token": res.Token,
		"user": fiber.Map{
			"id":           id.Format(res.User.ID),
			"email":        res.User.Email,
			"username":     res.User.Username,
			"display_name": res.User.DisplayName,
		},
	}
}

func userID(c fiber.Ctx) int64 {
	if u := auth.GetUser(c); u != nil {
		return u.ID
	}
	return 0
}

// Start handles POST /auth/sso/start (sign-in) and POST /users/@me/sso/start (link, reauth).
func (h *Handler) Start(c fiber.Ctx) error {
	var in StartInput
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return h.fail(c, ErrBadRequest)
	}
	uid := userID(c)
	if uid == 0 && in.Intent != "" && in.Intent != intentLogin {
		return h.fail(c, ErrBadRequest)
	}
	if uid != 0 && (in.Intent == "" || in.Intent == intentLogin) {
		return h.fail(c, ErrBadRequest)
	}
	res, err := h.svc.Start(c.Context(), in, uid)
	if err != nil {
		return h.fail(c, err)
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(res)
}

// Complete handles POST /auth/sso/complete and POST /users/@me/sso/complete.
func (h *Handler) Complete(c fiber.Ctx) error {
	var in CompleteInput
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return h.fail(c, ErrBadRequest)
	}
	out, err := h.svc.Complete(c.Context(), in, userID(c), c.IP(), c.Get("User-Agent"))
	if err != nil {
		return h.fail(c, err)
	}
	c.Set("Cache-Control", "no-store")
	switch out.Kind {
	case OutcomeSession, OutcomeMFA:
		return c.JSON(loginJSON(out.Login))
	case OutcomeRegister:
		return c.JSON(fiber.Map{
			"registration_required": true,
			"registration_ticket":   out.Ticket,
			"email":                 out.Email,
			"suggested_username":    out.SuggestedUsername,
			"expires_in":            int(ticketTTL / time.Second),
		})
	case OutcomeLink:
		// 409: the person has an account here and proves it with their password first.
		return c.Status(http.StatusConflict).JSON(fiber.Map{
			"error":       "an account with this email exists: sign in with its password once to link it",
			"code":        "sso_link_required",
			"link_ticket": out.Ticket,
			"email":       out.Email,
			"expires_in":  int(ticketTTL / time.Second),
		})
	case OutcomeLinked:
		return c.JSON(fiber.Map{"linked": true, "linked_at": out.LinkedAt})
	case OutcomeStepUp:
		return c.JSON(fiber.Map{"step_up_token": out.Ticket, "expires_in": int(stepUpTTL / time.Second)})
	}
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// Register handles POST /auth/sso/register, the finish-account step.
func (h *Handler) Register(c fiber.Ctx) error {
	var in RegisterInput
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return h.fail(c, ErrBadRequest)
	}
	res, err := h.svc.Register(c.Context(), in, c.IP(), c.Get("User-Agent"))
	if err != nil {
		return h.fail(c, err)
	}
	c.Set("Cache-Control", "no-store")
	return c.Status(http.StatusCreated).JSON(loginJSON(res))
}

// Link handles POST /users/@me/sso/link {link_ticket}: the second half of linking an existing
// account, after it signed in with its password.
func (h *Handler) Link(c fiber.Ctx) error {
	var in struct {
		Ticket string `json:"link_ticket"`
	}
	if err := json.Unmarshal(c.Body(), &in); err != nil || in.Ticket == "" {
		return h.fail(c, ErrBadRequest)
	}
	ident, err := h.svc.LinkWithTicket(c.Context(), userID(c), in.Ticket)
	if err != nil {
		return h.fail(c, err)
	}
	return c.JSON(fiber.Map{"linked": true, "linked_at": ident.LinkedAt})
}

// Status handles GET /users/@me/sso.
func (h *Handler) Status(c fiber.Ctx) error {
	u := auth.GetUser(c)
	if u == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	st, err := h.svc.Status(c.Context(), u)
	if err != nil {
		return h.fail(c, err)
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(st)
}

// Unlink handles DELETE /users/@me/sso.
func (h *Handler) Unlink(c fiber.Ctx) error {
	u := auth.GetUser(c)
	if u == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if err := h.svc.Unlink(c.Context(), u); err != nil {
		return h.fail(c, err)
	}
	return c.JSON(fiber.Map{"linked": false})
}
