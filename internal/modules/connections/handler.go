package connections

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Handler is the HTTP side of connections.
type Handler struct {
	svc *Service
	// isScoped reports whether the request came with an OAuth2 access token (the
	// `connections` scope), which sees only the connections visible to everyone.
	isScoped func(c fiber.Ctx) bool
	// requester is the signed peer of a federation request.
	requester func(c fiber.Ctx) string
}

// NewHandler wires the handler. isScoped and requester come from the middleware and the
// federation engine (routes/connections.go).
func NewHandler(svc *Service, isScoped func(fiber.Ctx) bool, requester func(fiber.Ctx) string) *Handler {
	return &Handler{svc: svc, isScoped: isScoped, requester: requester}
}

func caller(c fiber.Ctx) *auth.User {
	u, _ := c.Locals(auth.LocalsKeyUser).(*auth.User)
	return u
}

// fail maps an error to its status and stable code.
func fail(c fiber.Ctx, err error) error {
	var pe *ProofError
	switch {
	case errors.As(err, &pe):
		return c.Status(http.StatusUnprocessableEntity).JSON(fiber.Map{"error": pe.Error(), "code": "proof_not_found", "reason": pe.Reason})
	case errors.Is(err, ErrUnknownProvider):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error(), "code": "unknown_provider"})
	case errors.Is(err, ErrProviderDisabled):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error(), "code": "provider_disabled"})
	case errors.Is(err, ErrInvalidIdentifier):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "invalid_identifier"})
	case errors.Is(err, ErrClaimed):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error(), "code": "connection_claimed"})
	case errors.Is(err, ErrLimit):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error(), "code": "connection_limit", "max": MaxPerAccount})
	case errors.Is(err, ErrChallengeExpired):
		return c.Status(http.StatusGone).JSON(fiber.Map{"error": err.Error(), "code": "challenge_expired"})
	case errors.Is(err, ErrUnknownConnection):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error(), "code": "unknown_connection"})
	case errors.Is(err, ErrNotProofProvider):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "not_proof_provider"})
	case errors.Is(err, ErrPublicPageOff):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error(), "code": "not_found"})
	}
	logger.Err("connections", err, map[string]any{"path": c.Route().Path})
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// ownJSON is a connection as its owner sees it.
func ownJSON(conn Connection) fiber.Map {
	m := fiber.Map{
		"id":          conn.ExternalID,
		"provider":    conn.Provider,
		"name":        conn.Name,
		"url":         nil,
		"method":      conn.Method,
		"verified":    conn.Status == StatusVerified,
		"visibility":  conn.Visibility,
		"position":    conn.Position,
		"verified_at": conn.VerifiedAt.UTC().Format(time.RFC3339),
		"created_at":  conn.CreatedAt.UTC().Format(time.RFC3339),
	}
	if conn.URL != "" {
		m["url"] = conn.URL
	}
	if !conn.CheckedAt.IsZero() {
		m["checked_at"] = conn.CheckedAt.UTC().Format(time.RFC3339)
	}
	return m
}

// params reads :provider and :external_id; the latter is percent-encoded in the path (an
// actor URL, a DID) and Fiber leaves params escaped.
func params(c fiber.Ctx) (string, string, error) {
	ext, err := url.PathUnescape(c.Params("external_id"))
	if err != nil || ext == "" {
		return "", "", ErrUnknownConnection
	}
	return c.Params("provider"), ext, nil
}

// Providers GET /connections/providers.
func (h *Handler) Providers(c fiber.Ctx) error {
	return c.JSON(fiber.Map{"providers": h.svc.Providers()})
}

// Mine GET /users/@me/connections: everything, with the settings and the account's Strafe
// address; for an OAuth2 token (the `connections` scope) only what everyone may see.
func (h *Handler) Mine(c fiber.Ctx) error {
	u := caller(c)
	if h.isScoped != nil && h.isScoped(c) {
		list, err := h.svc.EveryoneVisible(c.Context(), u)
		if err != nil {
			return fail(c, err)
		}
		return c.JSON(fiber.Map{"connections": list})
	}
	list, err := h.svc.List(c.Context(), u)
	if err != nil {
		return fail(c, err)
	}
	settings, err := h.svc.Settings(c.Context(), u)
	if err != nil {
		return fail(c, err)
	}
	out := make([]fiber.Map, 0, len(list))
	for _, conn := range list {
		out = append(out, ownJSON(conn))
	}
	return c.JSON(fiber.Map{"connections": out, "settings": settings, "address": h.svc.Address(u), "providers": h.svc.Providers()})
}

// Start POST /users/@me/connections/:provider { identifier? }.
func (h *Handler) Start(c fiber.Ctx) error {
	var body struct {
		Identifier string `json:"identifier"`
	}
	if len(c.Body()) > 0 {
		if err := json.Unmarshal(c.Body(), &body); err != nil {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
		}
	}
	if len(body.Identifier) > 512 {
		return fail(c, ErrInvalidIdentifier)
	}
	started, err := h.svc.Start(c.Context(), caller(c), c.Params("provider"), body.Identifier)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(started)
}

// Verify POST /users/@me/connections/:provider/verify { challenge_id }.
func (h *Handler) Verify(c fiber.Ctx) error {
	var body struct {
		ChallengeID string `json:"challenge_id"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil || body.ChallengeID == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "challenge_id is required"})
	}
	conn, err := h.svc.Verify(c.Context(), caller(c), body.ChallengeID)
	if err != nil {
		return fail(c, err)
	}
	if conn.Provider != c.Params("provider") {
		return fail(c, ErrChallengeExpired)
	}
	return c.JSON(ownJSON(*conn))
}

// Callback GET /connections/:provider/callback: an OAuth round trip comes back here and goes
// on to the web client's settings.
func (h *Handler) Callback(c fiber.Ctx) error {
	q, err := url.ParseQuery(string(c.Request().URI().QueryString()))
	if err != nil {
		q = url.Values{}
	}
	c.Set("Cache-Control", "no-store")
	c.Set("Referrer-Policy", "no-referrer")
	return c.Redirect().Status(http.StatusFound).To(h.svc.Callback(c.Context(), c.Params("provider"), q))
}

// BlueskyClientMetadata GET /connections/bluesky/client-metadata.json.
func (h *Handler) BlueskyClientMetadata(c fiber.Ctx) error {
	doc := h.svc.BlueskyClientMetadata()
	if doc == nil {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "not found"})
	}
	c.Set("Cache-Control", "public, max-age=600")
	return c.JSON(doc)
}

// Update PATCH /users/@me/connections/:provider/:external_id { visibility?, position? }.
func (h *Handler) Update(c fiber.Ctx) error {
	provider, ext, err := params(c)
	if err != nil {
		return fail(c, err)
	}
	var body struct {
		Visibility *Visibility `json:"visibility"`
		Position   *int        `json:"position"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	conn, err := h.svc.Update(c.Context(), caller(c), provider, ext, Patch{Visibility: body.Visibility, Position: body.Position})
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(ownJSON(*conn))
}

// Recheck POST /users/@me/connections/:provider/:external_id/recheck.
func (h *Handler) Recheck(c fiber.Ctx) error {
	provider, ext, err := params(c)
	if err != nil {
		return fail(c, err)
	}
	conn, err := h.svc.Recheck(c.Context(), caller(c), provider, ext)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(ownJSON(*conn))
}

// Remove DELETE /users/@me/connections/:provider/:external_id.
func (h *Handler) Remove(c fiber.Ctx) error {
	provider, ext, err := params(c)
	if err != nil {
		return fail(c, err)
	}
	if err := h.svc.Remove(c.Context(), caller(c), provider, ext); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// PatchSettings PATCH /users/@me/connections/settings { public_page }.
func (h *Handler) PatchSettings(c fiber.Ctx) error {
	var body struct {
		PublicPage *bool `json:"public_page"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil || body.PublicPage == nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "public_page is required"})
	}
	settings, err := h.svc.SetPublicPage(c.Context(), caller(c), *body.PublicPage)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(settings)
}

// ForUser GET /users/:id/connections: what the caller may see of someone's connections.
func (h *Handler) ForUser(c fiber.Ctx) error {
	uid, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid user id"})
	}
	list, err := h.svc.ListFor(c.Context(), caller(c), uid)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(fiber.Map{"connections": list})
}

// Public GET /public/users/:username: the public page's data, when its owner turned it on.
func (h *Handler) Public(c fiber.Ctx) error {
	p, err := h.svc.Public(c.Context(), c.Params("username"))
	if err != nil {
		return fail(c, err)
	}
	c.Set("Cache-Control", "public, max-age=60")
	return c.JSON(p)
}

// Federated POST /federation/v1/users/connections (signed).
func (h *Handler) Federated(c fiber.Ctx) error {
	var body FederatedRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil || body.User == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := ""
	if h.requester != nil {
		requester = h.requester(c)
	}
	reply, err := h.svc.ForPeer(c.Context(), requester, body)
	if err != nil {
		if errors.Is(err, ErrUnknownConnection) {
			return c.JSON(FederatedReply{Connections: []Shown{}})
		}
		return fail(c, err)
	}
	return c.JSON(reply)
}
