package users

import (
	"context"
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// SpaceLister is the spaces an account is in, from the spaces module's own index (not the
// users row's cached list).
type SpaceLister interface {
	SpaceIDsOf(ctx context.Context, userID int64) ([]int64, error)
}

// UserGetter loads an account.
type UserGetter interface {
	GetByID(ctx context.Context, id int64) (*auth.User, error)
}

// Mutuals is what two accounts have in common, as ids: the caller's friends who are also the
// other account's friends, and the spaces both are in. Ids only, because both lists are by
// definition already the caller's own (their friend list, their spaces); the client names them.
type Mutuals struct {
	Friends []string `json:"friends"`
	Spaces  []string `json:"spaces"`
}

func contains(ids []int64, v int64) bool {
	for _, x := range ids {
		if x == v {
			return true
		}
	}
	return false
}

// ComputeMutuals is what viewer and the account targetID have in common. Nothing, for
// oneself, an unknown or deleted account, or a block either way (the caller learns no more
// about someone they blocked, or who blocked them, than the profile already shows).
func ComputeMutuals(ctx context.Context, users UserGetter, spaces SpaceLister, viewer *auth.User, targetID int64) (*Mutuals, error) {
	out := &Mutuals{Friends: []string{}, Spaces: []string{}}
	if viewer == nil || viewer.ID == targetID {
		return out, nil
	}
	target, err := users.GetByID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.IsDeleted() || contains(viewer.Blocks, target.ID) || contains(target.Blocks, viewer.ID) {
		return out, nil
	}
	// The caller's own row fresh: the session's copy can be older than a friendship.
	if fresh, err := users.GetByID(ctx, viewer.ID); err == nil && fresh != nil {
		viewer = fresh
	}
	for _, f := range viewer.Relationships {
		if f != target.ID && contains(target.Relationships, f) {
			out.Friends = append(out.Friends, id.Format(f))
		}
	}
	if spaces != nil {
		mine, err := spaces.SpaceIDsOf(ctx, viewer.ID)
		if err != nil {
			return nil, err
		}
		theirs, err := spaces.SpaceIDsOf(ctx, target.ID)
		if err != nil {
			return nil, err
		}
		for _, s := range mine {
			if contains(theirs, s) {
				out.Spaces = append(out.Spaces, id.Format(s))
			}
		}
	}
	return out, nil
}

// SetSpaceLister wires the spaces index the mutuals endpoint reads.
func (h *Handler) SetSpaceLister(s SpaceLister) { h.spaces = s }

// Mutuals GET /users/:id/mutuals: the friends and spaces the caller and that account share.
func (h *Handler) Mutuals(c fiber.Ctx) error {
	viewer, _ := c.Locals(auth.LocalsKeyUser).(*auth.User)
	targetID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid user id"})
	}
	m, err := ComputeMutuals(c.Context(), h.userRepo, h.spaces, viewer, targetID)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			logger.Err("users", err, map[string]any{"step": "mutuals"})
		}
		return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	return c.JSON(m)
}
