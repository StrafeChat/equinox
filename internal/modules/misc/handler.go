package misc

import (
	"strings"

	"github.com/StrafeChat/equinox/internal/buildinfo"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/gifs"
	"github.com/StrafeChat/equinox/internal/nebula"
	"github.com/gofiber/fiber/v3"
)

type Handler struct {
	cfg *config.Config
}

func NewHandler(cfg *config.Config) *Handler {
	return &Handler{cfg: cfg}
}

type Feature struct {
	Enabled bool `json:"enabled"`
}

// CaptchaFeature carries the public half of the challenge config. The secret key is
// never included - only the site key, which is meant to be in the page.
type CaptchaFeature struct {
	Enabled  bool   `json:"enabled"`
	Provider string `json:"provider,omitempty"`
	SiteKey  string `json:"site_key,omitempty"`
	// APIURL is where the widget fetches its challenge when the provider runs as its own
	// service the browser talks to directly (cap). Empty for every other provider.
	APIURL string `json:"api_url,omitempty"`
}

// EmailFeature says whether this instance can send email at all (so the client offers
// "forgot password" and shows an address's verification state) and whether a new account
// must verify its address before it can sign in.
type EmailFeature struct {
	Enabled              bool `json:"enabled"`
	VerificationRequired bool `json:"verification_required"`
}

// GifsFeature lists the GIF providers this instance searches for its clients (GET
// /gifs/search, /gifs/trending): those it has an API key for. The keys themselves never
// leave the server.
type GifsFeature struct {
	Enabled   bool     `json:"enabled"`
	Providers []string `json:"providers"`
}

type Features struct {
	Captcha    CaptchaFeature `json:"captcha"`
	Email      EmailFeature   `json:"email"`
	InviteOnly Feature        `json:"invite_only"`
	// Voice is on when a LiveKit server is configured; clients hide every call control
	// otherwise.
	Voice Feature     `json:"voice"`
	Gifs  GifsFeature `json:"gifs"`
	// Activities: the gateway takes op 9 (what the user is playing) and presence carries
	// it. Always on; a client only reports one when its user turned sharing on.
	Activities Feature `json:"activities"`
	// Listening: op 9 also takes a "listening" activity (a song) beside the game, and
	// presence carries it as "listening". A client sends one only when this is on - an
	// instance from before it refuses the whole report, game included.
	Listening Feature `json:"listening"`
	// GameDetails: GET /games/lookup answers with IGDB's details (cover, genres, year) for
	// the games people play - on when the operator set IGDB credentials. Clients show the
	// name alone otherwise.
	GameDetails Feature `json:"game_details"`
	// RecentActivity: accounts may keep the games they played in the last 14 days on their
	// profile (/users/@me/recent-activity, opt-in). Always on in this version.
	RecentActivity Feature `json:"recent_activity"`
	// SSO is sign-in through the operator's own identity provider: mode off, optional (a
	// button beside the password form) or required (the only way in).
	SSO SSOFeature `json:"sso"`
	// DiscordTemplates: a space can be created from a Discord server template, which this
	// instance fetches from discord.com (DISCORD_TEMPLATES).
	DiscordTemplates Feature `json:"discord_templates"`
	// AgeRestricted: this instance has rooms and spaces for people aged 18 and over
	// (AGE_RESTRICTED_ROOMS). Off, it shows none, wherever they are.
	AgeRestricted Feature `json:"age_restricted"`
	// DeviceIdleDays is how long an encryption device may go unused before this instance
	// removes it (DEVICE_IDLE_DAYS). Zero: never.
	DeviceIdleDays int `json:"device_idle_days"`
}

// SSOFeature is what a sign-in page needs to show single sign-on. Nothing about the provider
// beyond the button's text: the client is sent there by POST /auth/sso/start.
type SSOFeature struct {
	Mode        string `json:"mode"`
	ButtonLabel string `json:"button_label,omitempty"`
}

func ssoFeature(cfg *config.Config) SSOFeature {
	if !cfg.SSO.Enabled() {
		return SSOFeature{Mode: config.SSOModeOff}
	}
	return SSOFeature{Mode: cfg.SSO.Mode, ButtonLabel: cfg.SSO.ButtonLabel}
}

// Service is one component that makes up a running instance, advertised on GET / so clients
// and tooling can discover the instance's topology. Only browser-facing public URLs are
// exposed here - never an internal address, API key or upload secret.
type Service struct {
	// Enabled is emitted only for services the instance can run without (voice, the CDN),
	// so a client can tell "the operator turned this off" from "not reachable". Services
	// that always run when the instance is up (the gateway, the web client) omit it.
	Enabled *bool `json:"enabled,omitempty"`
	// URL is where a browser reaches the service. For required services it's only advertised
	// when configured; for optional ones it's present only while the service is enabled.
	URL string `json:"url,omitempty"`
	// Regions lists regional browser-facing endpoints (e.g. LiveKit SFUs by region name)
	// when the service runs across multiple regions.
	Regions map[string]string `json:"regions,omitempty"`
}

// Services is the instance's service map. The gateway and web client are core and carry
// just a URL (advertised when configured). The CDN and voice are optional and always
// appear with an enabled flag, plus their URL when on.
type Services struct {
	Stargate *Service `json:"stargate,omitempty"`
	Web      *Service `json:"web,omitempty"`
	CDN      Service  `json:"cdn"`
	Voice    Service  `json:"voice"`
}

type Response struct {
	CommunityInviteURL string     `json:"community_invite_url,omitempty"`
	Strafe             Strafe     `json:"strafe"`
	Features           Features   `json:"features"`
	Services           Services   `json:"services"`
	Federation         Federation `json:"federation"`
}

type Strafe struct {
	Version  string `json:"version"`
	Revision string `json:"revision"`
	Region   string `json:"region,omitempty"`
	// Regions are the places a client may choose to connect to instead of taking the
	// operator's routing. Omitted by an instance that runs in one place.
	Regions []config.Region `json:"regions,omitempty"`
}

// Federation tells clients whether this instance federates and, if so, its domain -
// which is the server part of every local user's E2EE identity (@id:domain).
type Federation struct {
	Enabled bool   `json:"enabled"`
	Domain  string `json:"domain,omitempty"`
}

func captchaFeature(cfg *config.Config) CaptchaFeature {
	if !cfg.Flags.Captcha {
		return CaptchaFeature{Enabled: false}
	}
	f := CaptchaFeature{Enabled: true, Provider: cfg.Captcha.Provider, SiteKey: cfg.Captcha.SiteKey}
	if cfg.Captcha.Provider == "cap" {
		f.APIURL = cfg.Captcha.CapPublicURL
	}
	return f
}

func emailFeature(cfg *config.Config) EmailFeature {
	return EmailFeature{
		Enabled:              cfg.Mail.Enabled,
		VerificationRequired: cfg.Mail.Enabled && cfg.Mail.VerificationRequired,
	}
}

func gifsFeature(cfg *config.Config) GifsFeature {
	p := gifs.ConfiguredProviders(cfg.Gifs)
	return GifsFeature{Enabled: len(p) > 0, Providers: p}
}

func boolPtr(b bool) *bool { return &b }

// services advertises the instance's components and their browser-facing URLs. Required
// services (gateway, web) are listed only when their public URL is configured; optional
// ones (CDN, voice) are always listed with an enabled flag so a client can tell off from
// missing.
func services(cfg *config.Config) Services {
	s := Services{}

	// Gateway (stargate): prefer an explicit public URL, else the federation gateway URL.
	// The gateway always runs; this only controls what URL is advertised to clients.
	gatewayURL := cfg.Stargate.PublicURL
	if gatewayURL == "" {
		gatewayURL = strings.TrimSpace(cfg.Federation.GatewayURL)
	}
	if gatewayURL != "" {
		s.Stargate = &Service{URL: gatewayURL}
	}

	// Web client.
	if cfg.App.WebURL != "" {
		s.Web = &Service{URL: cfg.App.WebURL}
	}

	// CDN (Nebula): on when uploads are wired up - the same rule the upload handlers use.
	// The URL is the browser-facing asset base, never the internal upload endpoint.
	cdnOn := strings.TrimSpace(cfg.Nebula.BaseURL) != "" && strings.TrimSpace(cfg.Nebula.UploadSecret) != ""
	s.CDN = Service{Enabled: boolPtr(cdnOn)}
	if cdnOn {
		s.CDN.URL = nebula.PublicBase(cfg.Nebula.BaseURL, cfg.Nebula.PublicURL)
	}

	// Voice (LiveKit): the wss:// URL browsers connect to when enabled - never the internal
	// URL, API key or secret.
	s.Voice = Service{Enabled: boolPtr(cfg.Voice.Enabled)}
	if cfg.Voice.Enabled {
		s.Voice.URL = cfg.Voice.PublicURL
		if len(cfg.Voice.Regions) > 0 {
			regions := make(map[string]string, len(cfg.Voice.Regions))
			for name, rc := range cfg.Voice.Regions {
				if rc.PublicURL != "" {
					regions[name] = rc.PublicURL
				}
			}
			if len(regions) > 0 {
				s.Voice.Regions = regions
			}
		}
	}

	return s
}

// activitiesFeature says this server understands activities. There is no operator switch:
// nothing is stored beyond the gateway's short-lived Redis entries, and sharing is each
// user's choice on their own device.
func activitiesFeature() Feature {
	return Feature{Enabled: true}
}

func (h *Handler) Index(c fiber.Ctx) error {
	return c.JSON(Response{
		CommunityInviteURL: h.cfg.App.CommunityInviteURL,
		Strafe: Strafe{
			Version:  h.cfg.App.Version,
			Revision: buildinfo.Commit(),
			Region:   strings.TrimSpace(h.cfg.Stargate.Region),
			Regions:  h.cfg.Regions,
		},
		Features: Features{
			Captcha:          captchaFeature(h.cfg),
			Email:            emailFeature(h.cfg),
			InviteOnly:       Feature{Enabled: h.cfg.Flags.InviteOnly},
			Voice:            Feature{Enabled: h.cfg.Voice.Enabled},
			Gifs:             gifsFeature(h.cfg),
			Activities:       activitiesFeature(),
			Listening:        Feature{Enabled: true},
			GameDetails:      Feature{Enabled: h.cfg.Games.IGDBEnabled()},
			RecentActivity:   Feature{Enabled: true},
			SSO:              ssoFeature(h.cfg),
			DiscordTemplates: Feature{Enabled: h.cfg.Flags.DiscordTemplates},
			AgeRestricted:    Feature{Enabled: h.cfg.Flags.AgeRestricted},
			DeviceIdleDays:   h.cfg.Flags.DeviceIdleDays,
		},
		Services: services(h.cfg),
		Federation: Federation{
			Enabled: h.cfg.Federation.Enabled,
			Domain:  h.cfg.Federation.Domain,
		},
	})
}
