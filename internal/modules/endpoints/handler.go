package endpoints

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type Handler struct{ svc *Service }

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

func fail(c fiber.Ctx, err error) error {
	var e *Error
	switch {
	case errors.As(err, &e):
		return c.Status(e.Status).JSON(fiber.Map{"error": e.Message, "code": e.Code})
	case errors.Is(err, applications.ErrNotOwner):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, applications.ErrNotFound), errors.Is(err, applications.ErrNoBot):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error()})
	}
	logger.Err("endpoints", err, map[string]any{"path": c.Path()})
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// owned runs do for the caller and the application in the path.
func owned(c fiber.Ctx, do func(ownerID, appID int64) (any, error)) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	appID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid application id"})
	}
	out, err := do(user.ID, appID)
	if err != nil {
		return fail(c, err)
	}
	if out == nil {
		return c.SendStatus(http.StatusNoContent)
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(out)
}

// Get GET /applications/:id/endpoint
func (h *Handler) Get(c fiber.Ctx) error {
	return owned(c, func(ownerID, appID int64) (any, error) { return h.svc.Get(c.Context(), ownerID, appID) })
}

// Put PUT /applications/:id/endpoint {"url", "events"}
func (h *Handler) Put(c fiber.Ctx) error {
	var in struct {
		URL    string   `json:"url"`
		Events []string `json:"events"`
	}
	if json.Unmarshal(c.Body(), &in) != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	return owned(c, func(ownerID, appID int64) (any, error) {
		return h.svc.Put(c.Context(), ownerID, appID, in.URL, in.Events)
	})
}

// Delete DELETE /applications/:id/endpoint
func (h *Handler) Delete(c fiber.Ctx) error {
	return owned(c, func(ownerID, appID int64) (any, error) { return nil, h.svc.Delete(c.Context(), ownerID, appID) })
}

// Deliveries GET /applications/:id/endpoint/deliveries
func (h *Handler) Deliveries(c fiber.Ctx) error {
	return owned(c, func(ownerID, appID int64) (any, error) {
		list, err := h.svc.Last(c.Context(), ownerID, appID)
		if err != nil {
			return nil, err
		}
		out := make([]fiber.Map, len(list))
		for i, d := range list {
			out[i] = fiber.Map{
				"id": id.Format(d.ID), "kind": d.Kind, "name": d.Name, "attempt": d.Attempt, "status": d.Status,
				"error": d.Error, "detail": d.Detail, "ms": d.Took.Milliseconds(), "at": d.At, "retry_at": d.RetryAt,
			}
			if d.DeliveryID != 0 {
				out[i]["delivery_id"] = id.Format(d.DeliveryID)
			}
		}
		return out, nil
	})
}
