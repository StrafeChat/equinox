package unfurl

import (
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/media"
)

type Handler struct {
	svc   *Service
	proxy *media.Service
}

func NewHandler(svc *Service, proxy *media.Service) *Handler {
	return &Handler{svc: svc, proxy: proxy}
}

// Get handles GET /unfurl?url=<url>: the link's preview metadata, or an empty object when the
// link can't be previewed - never an error the client has to special-case, so a dead link just
// renders no card.
func (h *Handler) Get(c fiber.Ctx) error {
	u, ok := ParseURL(c.Query("url"))
	if !ok {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid url"})
	}
	meta, err := h.svc.Unfurl(c.Context(), u.String())
	if err != nil {
		return c.JSON(Metadata{})
	}
	// Sign at the response boundary, including for cached metadata written
	// before proxying was enabled or before a key rotation.
	meta.Icon = h.proxy.ProxyURL(meta.Icon)
	if meta.Image != nil {
		meta.Image.URL = h.proxy.ProxyURL(meta.Image.URL)
		if meta.Image.URL == "" {
			meta.Image = nil
			meta.ImageLarge = false
		}
	}
	// The proxy serves images only. A poster can link to the page without
	// exposing readers to a third-party video request.
	hasVideo := meta.Video != nil
	meta.Video, meta.VideoType = nil, ""
	return c.JSON(struct {
		Metadata
		MediaProxied bool `json:"media_proxied,omitempty"`
		HasVideo     bool `json:"has_video,omitempty"`
	}{meta, meta.Image != nil || meta.Icon != "", hasVideo})
}
