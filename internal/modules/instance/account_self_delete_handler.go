package instance

import (
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// ownDeletionCaller is the session's person, or nil after writing the refusal: only a
// person's own session deletes their account. RequireAuth already refuses OAuth2 tokens; a
// bot token has no session (a bot goes with its application), and the official account and
// federation shadows never sign in, but are refused here too rather than relied on.
func ownDeletionCaller(c fiber.Ctx) (*auth.User, error) {
	c.Set("Cache-Control", "no-store")
	user := auth.GetUser(c)
	if user == nil {
		return nil, c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if auth.GetSession(c) == nil || user.Bot || user.System || user.IsRemote() {
		return nil, c.Status(http.StatusForbidden).JSON(fiber.Map{"error": auth.ErrSessionRequired.Error(), "code": "session_required"})
	}
	return user, nil
}

// ownDeletionError maps the step-up's errors, then the self-service refusal, then the
// deletion errors an administrator's path shares.
func ownDeletionError(c fiber.Ctx, err error) error {
	if status, code := auth.StepUpErrorStatus(err); status != 0 {
		return c.Status(status).JSON(fiber.Map{"error": err.Error(), "code": code})
	}
	if errors.Is(err, ErrSelfDeleteAdmin) {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": RefusalAdmin})
	}
	return deletionError(c, err)
}

// OwnDeletionPreview GET /users/@me/deletion-preview: whether the account can be deleted
// (refusal), what stands in the way (blockers) and what would go (counts).
func (h *Handler) OwnDeletionPreview(c fiber.Ctx) error {
	user, done := ownDeletionCaller(c)
	if user == nil {
		return done
	}
	p, err := h.svc.PreviewOwnDeletion(c.Context(), user.ID)
	if err != nil {
		return ownDeletionError(c, err)
	}
	var refusal interface{}
	if p.Refusal != "" {
		refusal = p.Refusal
	}
	return c.JSON(fiber.Map{
		"user_id":  id.Format(p.User.ID),
		"username": p.User.Username,
		"refusal":  refusal,
		"blockers": blockersJSON(p.Blockers),
		"counts":   p.Counts,
	})
}

// DeleteOwnAccount POST /users/@me/delete: the account, now. Every session ends with it
// (SESSION_REVOKED reason self_deleted on each of them).
func (h *Handler) DeleteOwnAccount(c fiber.Ctx) error {
	user, done := ownDeletionCaller(c)
	if user == nil {
		return done
	}
	var in DeleteOwnAccountInput
	if !decodeBody(c, &in) {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	res, err := h.svc.DeleteOwnAccount(c.Context(), user.ID, in)
	if err != nil {
		return ownDeletionError(c, err)
	}
	spaces := make([]fiber.Map, 0, len(res.SpacesTakenDown))
	for _, sp := range res.SpacesTakenDown {
		spaces = append(spaces, fiber.Map{"id": id.Format(sp.ID), "name": sp.Name})
	}
	apps := make([]fiber.Map, 0, len(res.ApplicationsDeleted))
	for _, a := range res.ApplicationsDeleted {
		apps = append(apps, fiber.Map{"id": id.Format(a.ID), "name": a.Name})
	}
	return c.JSON(fiber.Map{
		"deleted":              true,
		"spaces_deleted":       spaces,
		"applications_deleted": apps,
	})
}
