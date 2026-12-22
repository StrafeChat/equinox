package spaces

import (
	"html"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
)

// linkPreviewDescriptionMax keeps a long space description from filling the card.
const linkPreviewDescriptionMax = 200

// InviteLinkPreview answers GET /link-preview/invite/:code with the <meta> tags that make an
// invite link show a card in other apps. The web client's nginx includes them in the page it
// serves at /invite/:code (web.strafe.chat docker/nginx.conf), because the crawlers that
// build those cards run no JavaScript.
//
// It says no more than the public InvitePreview does, and leaves the inviter out: other
// services keep these cards. An unknown code is an empty 200, not an error, so that the page
// falls back to its own tags.
func (h *Handler) InviteLinkPreview(c fiber.Ctx) error {
	c.Set(fiber.HeaderContentType, "text/html; charset=utf-8")
	c.Set(fiber.HeaderCacheControl, "no-store")
	preview, err := h.svc.GetInvitePreview(c.Context(), inviteCodeParam(c))
	if err != nil {
		return c.SendString("")
	}
	return c.SendString(inviteLinkPreviewTags(h.cfg, preview, c.Params("code")))
}

// inviteLinkPreviewTags builds the tags. rawCode is the code as it stood in the URL, still
// percent-encoded.
func inviteLinkPreviewTags(cfg *config.Config, p *InvitePreview, rawCode string) string {
	var b strings.Builder
	tag := func(attr, name, value string) {
		if value != "" {
			b.WriteString(`<meta ` + attr + `="` + name + `" content="` + html.EscapeString(value) + `" />` + "\n")
		}
	}

	site, web := "", ""
	if cfg != nil {
		site, web = cfg.Mail.InstanceName, strings.TrimRight(cfg.App.WebURL, "/")
	}
	title := "Join " + p.Space.Name
	description := inviteLinkPreviewDescription(p)
	image := ""
	for _, u := range []string{p.Space.Icon, p.Space.Banner} {
		if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
			image = u
			break
		}
	}
	if image == "" && web != "" {
		image = web + "/icons/icon-512.png"
	}

	tag("name", "description", description)
	// An invite is for whoever was given it, not for search results.
	tag("name", "robots", "noindex")
	tag("property", "og:type", "website")
	tag("property", "og:site_name", site)
	tag("property", "og:title", title)
	tag("property", "og:description", description)
	if web != "" {
		tag("property", "og:url", web+"/invite/"+rawCode)
	}
	tag("property", "og:image", image)
	tag("name", "twitter:card", "summary")
	return b.String()
}

func inviteLinkPreviewDescription(p *InvitePreview) string {
	members := formatCount(p.MemberCount) + " members"
	if p.MemberCount == 1 {
		members = "1 member"
	}
	about := []rune(strings.Join(strings.Fields(p.Space.Description), " "))
	if len(about) == 0 {
		return "You're invited to this space. It has " + members + "."
	}
	if len(about) > linkPreviewDescriptionMax {
		about = append([]rune(strings.TrimSpace(string(about[:linkPreviewDescriptionMax-1]))), '…')
	}
	return members + ". " + string(about)
}

// formatCount writes 12345 as 12,345.
func formatCount(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
