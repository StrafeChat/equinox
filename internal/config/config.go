package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	netmail "net/mail"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"golang.org/x/net/idna"

	"github.com/StrafeChat/equinox/internal/buildinfo"
	"github.com/StrafeChat/equinox/internal/logger"
)

type Config struct {
	App        AppConfig
	HTTP       HTTPConfig
	Session    SessionConfig
	Stargate   StargateConfig
	Nebula     NebulaConfig
	Federation FederationConfig
	Flags      FeatureFlags
	Captcha    CaptchaConfig
	Voice      VoiceConfig
	TwoFactor  TwoFactorConfig
	Mail       MailConfig
	Push       PushConfig
	Gifs       GifsConfig
	Games      GamesConfig
	Music      MusicConfig
	Media      MediaProxyConfig
	Webhooks   WebhooksConfig
	// Connections is the profile connections (internal/modules/connections).
	Connections ConnectionsConfig
	// BotEndpointsAllowPrivate lets a bot be reached at http and non-public addresses
	// (internal/modules/endpoints): development only.
	BotEndpointsAllowPrivate bool
	// SSO is sign-in through the operator's own OpenID Connect provider
	// (internal/modules/sso). Off unless SSO_MODE says otherwise.
	SSO SSOConfig
	// Regions are the places people can choose to connect to (REGIONS_JSON); empty for an
	// instance that runs in one place.
	Regions    []Region
	regionsErr error
	Database   DatabaseConfig
	Log        LogConfig
}

// MediaProxyConfig is the image proxy (internal/modules/media) that serves the external
// pictures in bots' message embeds, so a viewer's browser only ever loads them from this
// instance and the site a bot pointed at never learns who is reading. On by default.
type MediaProxyConfig struct {
	// Enabled is MEDIA_PROXY (default true). Off: embeds carry no proxy URLs and clients
	// offer to load an external image themselves instead of loading it unasked.
	Enabled bool
	// Key signs proxy URLs (MEDIA_PROXY_KEY, 32+ characters; 64 hex characters are read as
	// the 32 bytes they spell). Empty = a random key kept in Redis, shared by every API
	// replica. Never logged, never sent anywhere.
	Key string
	// MaxBytes caps one proxied image (MEDIA_PROXY_MAX_MB, default 8).
	MaxBytes int
	// CacheTTL is how long a fetched image stays in Nebula's media-cache/ after it was last
	// viewed or used by a message, before it is fetched again (MEDIA_PROXY_CACHE_TTL: a Go
	// duration or "<n>d", default 30d).
	CacheTTL time.Duration
	// CacheMaxBytes caps what media-cache/ holds in all (MEDIA_PROXY_CACHE_MAX_GB, default
	// 5). Past it a fetched image is still served, just not kept, until the sweeper frees room.
	CacheMaxBytes int64
	// AllowPrivate lets the proxy reach loopback and private addresses - development only,
	// for instances on one machine (a.local / b.local) whose CDNs are on localhost.
	AllowPrivate bool
}

// WebhooksConfig holds room webhooks' limits (internal/modules/webhooks). Rates are
// "<count>/<window>" ("5/2s"), counted in Redis so every API replica shares them.
type WebhooksConfig struct {
	// PerRoom caps a room's webhooks (WEBHOOKS_PER_ROOM, default 15; Discord's 15) and
	// PerSpace a space's (WEBHOOKS_PER_SPACE, default 200).
	PerRoom  int
	PerSpace int
	// Rate is executes per webhook (WEBHOOK_RATE, default 5/2s, Discord's); RoomRate the
	// webhook messages one room takes, every webhook together (WEBHOOK_ROOM_RATE, 30/10s).
	Rate     Rate
	RoomRate Rate
	// ReservedNames are names no webhook may take or post as, on top of the built-in list
	// (strafe, system, official, everyone, admin, ...): RESERVED_NAMES, comma-separated, and
	// the official account's display name (the instance's name).
	ReservedNames []string

	// Bridges (type 4 webhooks, driven by a bot that holds Masquerade). BridgesPerRoom /
	// BridgesPerSpace cap them (BRIDGES_PER_ROOM 3, BRIDGES_PER_SPACE 20; they count towards
	// the webhook limits too). BridgeRate is sends per bridge (BRIDGE_RATE, 50/10s),
	// BridgeActionRate its edits, deletes and reactions (BRIDGE_ACTION_RATE, 100/10s),
	// PuppetRate sends per bridged person (BRIDGE_PUPPET_RATE, 5/5s); the room's shared
	// budget is RoomRate.
	BridgesPerRoom   int
	BridgesPerSpace  int
	BridgeRate       Rate
	BridgeActionRate Rate
	PuppetRate       Rate
	// MapTTL is how long the external <-> Strafe message id map keeps an entry
	// (BRIDGE_MAP_TTL_DAYS, 30); PuppetTTL how long an idle bridged person is remembered
	// (BRIDGE_PUPPET_TTL_DAYS, 90).
	MapTTL    time.Duration
	PuppetTTL time.Duration
}

// WithBridgeDefaults fills the bridge fields a zero config (tests) leaves empty.
func (w WebhooksConfig) WithBridgeDefaults() WebhooksConfig {
	if w.BridgesPerRoom <= 0 {
		w.BridgesPerRoom = 3
	}
	if w.BridgesPerSpace <= 0 {
		w.BridgesPerSpace = 20
	}
	if w.BridgeRate.Max <= 0 {
		w.BridgeRate = Rate{Max: 50, Per: 10 * time.Second}
	}
	if w.BridgeActionRate.Max <= 0 {
		w.BridgeActionRate = Rate{Max: 100, Per: 10 * time.Second}
	}
	if w.PuppetRate.Max <= 0 {
		w.PuppetRate = Rate{Max: 5, Per: 5 * time.Second}
	}
	if w.MapTTL <= 0 {
		w.MapTTL = 30 * 24 * time.Hour
	}
	if w.PuppetTTL <= 0 {
		w.PuppetTTL = 90 * 24 * time.Hour
	}
	return w
}

// Rate is a count per window.
type Rate struct {
	Max int
	Per time.Duration
}

// parseRate reads "<count>/<window>" (window a Go duration: "2s", "1m"); fallback on anything
// malformed or non-positive.
func parseRate(raw string, fallback Rate) Rate {
	n, per, ok := strings.Cut(strings.TrimSpace(raw), "/")
	if !ok {
		return fallback
	}
	max, err := strconv.Atoi(strings.TrimSpace(n))
	if err != nil || max <= 0 {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(per))
	if err != nil || d <= 0 {
		return fallback
	}
	return Rate{Max: max, Per: d}
}

// loadWebhooksConfig reads the webhooks' settings. instanceName is the official account's
// display name (MailConfig.InstanceName, instance/notices.go), reserved with RESERVED_NAMES so
// nothing masquerades as the instance itself.
func loadWebhooksConfig(instanceName string) WebhooksConfig {
	w := WebhooksConfig{
		PerRoom:       getEnvInt("WEBHOOKS_PER_ROOM", 15),
		PerSpace:      getEnvInt("WEBHOOKS_PER_SPACE", 200),
		Rate:          parseRate(getEnvString("WEBHOOK_RATE", ""), Rate{Max: 5, Per: 2 * time.Second}),
		RoomRate:      parseRate(getEnvString("WEBHOOK_ROOM_RATE", ""), Rate{Max: 30, Per: 10 * time.Second}),
		ReservedNames: getEnvArray("RESERVED_NAMES", nil),

		BridgesPerRoom:   getEnvInt("BRIDGES_PER_ROOM", 3),
		BridgesPerSpace:  getEnvInt("BRIDGES_PER_SPACE", 20),
		BridgeRate:       parseRate(getEnvString("BRIDGE_RATE", ""), Rate{Max: 50, Per: 10 * time.Second}),
		BridgeActionRate: parseRate(getEnvString("BRIDGE_ACTION_RATE", ""), Rate{Max: 100, Per: 10 * time.Second}),
		PuppetRate:       parseRate(getEnvString("BRIDGE_PUPPET_RATE", ""), Rate{Max: 5, Per: 5 * time.Second}),
		MapTTL:           time.Duration(getEnvInt("BRIDGE_MAP_TTL_DAYS", 30)) * 24 * time.Hour,
		PuppetTTL:        time.Duration(getEnvInt("BRIDGE_PUPPET_TTL_DAYS", 90)) * 24 * time.Hour,
	}
	if name := strings.TrimSpace(instanceName); name != "" {
		w.ReservedNames = append(w.ReservedNames, name)
	}
	w = w.WithBridgeDefaults()
	if w.PerRoom <= 0 {
		w.PerRoom = 15
	}
	if w.PerSpace <= 0 {
		w.PerSpace = 200
	}
	return w
}

// VoiceConfig points the API at a LiveKit server, which carries every voice/video call
// (PMs, group PMs, space voice rooms). The key pair turns it on: without LIVEKIT_API_KEY and
// LIVEKIT_API_SECRET voice is off whatever LIVEKIT_URL says (the compose file always sets
// the URL, and an operator turns voice off by leaving the keys empty); with them, all three
// must be valid, and half a pair is a startup error.
type VoiceConfig struct {
	Enabled bool
	// PublicURL is what browsers connect to (wss://chat.example.com/livekit in the
	// compose deployment, ws://localhost:7880 in development).
	PublicURL string
	// InternalURL is where the API reaches LiveKit's HTTP API for tokens, moderation and
	// participant listing (http://livekit:7880). Defaults to PublicURL with ws -> http.
	InternalURL string
	APIKey      string
	APISecret   string
	// Regions maps region name (matching STARGATE_REGION, e.g. "dallas", "germany") to
	// its LiveKit server config when LIVEKIT_REGIONS_JSON is configured.
	Regions        map[string]VoiceRegionConfig
	regionsJSONErr string
}

// VoiceRegionConfig describes one regional LiveKit SFU endpoint.
type VoiceRegionConfig struct {
	PublicURL   string `json:"public_url"`
	InternalURL string `json:"internal_url"`
	APIKey      string `json:"api_key"`
	APISecret   string `json:"api_secret"`
}

// ConnectionsConfig is profile connections. The proof providers (domain, fediverse, Bluesky)
// need nothing here; GitHub and Discord are offered only with the operator's own OAuth app
// (its callback is <APIBase>/connections/<provider>/callback). Never log the secrets.
type ConnectionsConfig struct {
	// APIBase is this API's public base URL, for OAuth callbacks and the AT Protocol client
	// document: CONNECTIONS_PUBLIC_URL, else FEDERATION_PUBLIC_URL, else WEB_URL + "/api".
	APIBase             string
	GitHubClientID      string
	GitHubClientSecret  string
	DiscordClientID     string
	DiscordClientSecret string
	// PLCDirectory resolves Bluesky's did:plc identifiers (CONNECTIONS_PLC_DIRECTORY).
	PLCDirectory string
	// AllowPrivate lets verification fetch non-public addresses: development only.
	AllowPrivate bool
}

func loadConnectionsConfig(webURL, federationURL string) ConnectionsConfig {
	env := func(k string) string { return strings.TrimSpace(getEnvString(k, "")) }
	base := firstNonEmpty(env("CONNECTIONS_PUBLIC_URL"), strings.TrimSpace(federationURL))
	if base == "" && webURL != "" {
		base = webURL + "/api"
	}
	return ConnectionsConfig{
		APIBase:             strings.TrimRight(base, "/"),
		GitHubClientID:      env("CONNECTIONS_GITHUB_CLIENT_ID"),
		GitHubClientSecret:  env("CONNECTIONS_GITHUB_CLIENT_SECRET"),
		DiscordClientID:     env("CONNECTIONS_DISCORD_CLIENT_ID"),
		DiscordClientSecret: env("CONNECTIONS_DISCORD_CLIENT_SECRET"),
		PLCDirectory:        firstNonEmpty(env("CONNECTIONS_PLC_DIRECTORY"), "https://plc.directory"),
		AllowPrivate:        getEnvBool("CONNECTIONS_ALLOW_PRIVATE", false),
	}
}

// GifsConfig holds the API keys of the GIF search providers the composer's picker offers.
// They are used only by this server: clients search through GET /gifs/search and
// /gifs/trending, so a key never appears in anything a browser loads, and the provider sees
// this server rather than each user's address. Never log the values.
type GifsConfig struct {
	GiphyAPIKey    string
	HeypsterAPIKey string
}

// GamesConfig is the game details shown beside "Playing X" and in recent activity
// (internal/modules/games): cover art, genres, release year and a summary from IGDB, which
// needs a Twitch application's client credentials (https://api-docs.igdb.com). Without them
// activities show the name alone. Only this server talks to IGDB - it sends a game's name,
// never who is playing it - and covers reach clients through the instance's image proxy.
// Never log the secret.
type GamesConfig struct {
	IGDBClientID     string
	IGDBClientSecret string
}

// IGDBEnabled reports whether both IGDB credentials are set.
func (g GamesConfig) IGDBEnabled() bool { return g.IGDBClientID != "" && g.IGDBClientSecret != "" }

// MusicConfig is the album art found for songs that arrive without any
// (internal/modules/music): a player that does not give an address for its art (Spotify on
// Windows hands over the picture itself) is looked up on MusicBrainz and the Cover Art
// Archive, by this server only - it sends a song's title, artist and album, never who is
// listening - and the art reaches clients through the instance's image proxy. MusicBrainzURL
// and CoverArtURL can point at a self-hosted mirror.
type MusicConfig struct {
	ArtLookup      bool
	MusicBrainzURL string
	CoverArtURL    string
}

// FederationConfig makes this instance addressable by other StrafeChat instances.
// Disabled unless FEDERATION_DOMAIN is set: then local users are `name#0001@Domain`,
// remote users can be messaged by handle, and every cross-instance request is signed with
// this instance's Ed25519 key and verified against the peer's published key.
type FederationConfig struct {
	Enabled bool
	// Domain is this instance's public name, e.g. "chat.example.com". It is the server part
	// of every local user's federated id (@<id>:<Domain>) and where peers look for
	// https://<Domain>/.well-known/strafe.
	Domain string
	// PublicURL is the browser/peer-facing base URL of this API (e.g. https://chat.example.com/api).
	// Peers call <PublicURL>/federation/v1/...; it's advertised in /.well-known/strafe.
	PublicURL string
	// GatewayURL is advertised in /.well-known/strafe for clients that discover an instance
	// (wss://chat.example.com/gateway/events).
	GatewayURL string
	// SigningKeySeed is a base64 32-byte Ed25519 seed. Empty = load/create KeyFile.
	SigningKeySeed string
	// KeyFile holds the auto-generated seed when SigningKeySeed is empty (default ./federation.key).
	KeyFile string
	// Allowlist, when non-empty, is the only set of domains this instance will talk to.
	Allowlist []string
	// Blocklist domains are refused both ways.
	Blocklist []string
	// Runtime holds the admin-managed allow/block lists (edited live from the dashboard and
	// persisted in federation_peer_policy), merged with the static env lists by IsAllowedPeer.
	// A shared pointer so every copy of this config value sees the same live lists; the
	// instance module loads it at boot and updates it on change. nil = env lists only.
	Runtime *RuntimePeerLists
	// StaticPeers overrides discovery: domain -> base URL where /.well-known/strafe lives.
	// For local development between instances that have no real DNS/TLS.
	StaticPeers map[string]string
	// AllowInsecure permits plain http:// peer URLs (development only).
	AllowInsecure bool
	// MemberPage is how many members of a hosted space go in one page when another
	// instance builds or resyncs its mirror (1-1000; default 1000). A tuning knob.
	MemberPage int
}

// FederationPolicyReloadChannel is the Redis pub/sub channel the admin dashboard publishes on
// after changing the runtime allow/block list, so every API node reloads it from the database.
const FederationPolicyReloadChannel = "equinox:fed:policy:reload"

// RuntimePeerLists is the admin-managed allow/block list, swapped atomically under a lock.
// Entries are lowercased exact domains. Reads hand back the live slices (never mutated in
// place - Set replaces them), so IsAllowedPeer can iterate without copying.
type RuntimePeerLists struct {
	mu    sync.RWMutex
	allow []string
	block []string
}

// NewRuntimePeerLists returns an empty list set (env-only until the instance module loads it).
func NewRuntimePeerLists() *RuntimePeerLists { return &RuntimePeerLists{} }

// Set replaces the runtime allow/block lists (domains are lowercased and blanks dropped).
func (r *RuntimePeerLists) Set(allow, block []string) {
	a, b := cleanDomains(allow), cleanDomains(block)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.allow, r.block = a, b
}

// Lists returns the current runtime allow and block lists.
func (r *RuntimePeerLists) Lists() (allow, block []string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.allow, r.block
}

func containsDomain(list []string, domain string) bool {
	for _, d := range list {
		if d == domain {
			return true
		}
	}
	return false
}

// IsAllowedPeer applies the allow/block lists - the static env lists unioned with the runtime
// (admin-managed) lists. Blocklist wins; a non-empty allowlist (from either source) switches
// this instance into allowlist-only mode.
func (f FederationConfig) IsAllowedPeer(domain string) bool {
	if !f.Enabled || domain == "" || domain == f.Domain {
		return false
	}
	var rtAllow, rtBlock []string
	if f.Runtime != nil {
		rtAllow, rtBlock = f.Runtime.Lists()
	}
	if containsDomain(f.Blocklist, domain) || containsDomain(rtBlock, domain) {
		return false
	}
	if len(f.Allowlist) == 0 && len(rtAllow) == 0 {
		return true
	}
	return containsDomain(f.Allowlist, domain) || containsDomain(rtAllow, domain)
}

// NebulaConfig is optional. When BaseURL and UploadSecret are set, POST /users/@me/avatar and /banner upload to Nebula.
type NebulaConfig struct {
	BaseURL        string // internal base URL (e.g. http://nebula:4010)
	PublicURL      string // browser-facing base for asset URLs (e.g. https://cdn.example.com); defaults to BaseURL
	UploadSecret   string // Bearer token for Nebula PUT
	AvatarMaxBytes int    // max multipart file size for avatars
	BannerMaxBytes int    // max multipart file size for profile banners (defaults to AvatarMaxBytes if 0)
	// AttachmentMaxBytes caps a single message attachment. HTTP.BodyLimitKB (and Nebula's
	// HTTP_BODY_LIMIT_MB) must be at least this large or uploads fail before reaching us.
	AttachmentMaxBytes int
	// EmojiMaxBytes caps a custom emoji image.
	EmojiMaxBytes int
}

type LogConfig struct {
	Level logger.Level
}

type AppConfig struct {
	Version       string
	SnowflakeNode int64 // node ID for snowflake generator (0-1023)
	// SnowflakeRange ("lo-hi", SNOWFLAKE_NODE_RANGE) lets each API replica lease its own
	// node id from the range instead of everyone using SnowflakeNode (internal/cluster).
	SnowflakeRange string
	// ScyllaIDAuthority (REGIONAL_SCYLLA_ID_AUTHORITY) opts into Scylla SERIAL CAS
	// snowflake node ownership and durable high-water reservation instead of Redis.
	ScyllaIDAuthority bool
	// ScyllaLeases (REGIONAL_SCYLLA_LEASES) opts into Scylla SERIAL CAS for periodic job
	// claims, federation outbox leases, and federation replay nonces instead of Redis.
	ScyllaLeases bool
	// ScyllaAuthState (REGIONAL_SCYLLA_AUTH_STATE) opts into Scylla SERIAL CAS for
	// single-use auth/security state (SSO state/tickets/step-up, Altcha replay guard,
	// MFA/WebAuthn ceremonies, TOTP replay guard, and email tokens/cooldowns).
	ScyllaAuthState bool
	// ScyllaLimits (REGIONAL_SCYLLA_LIMITS) opts into Scylla SERIAL CAS for globally
	// enforced security rate limits and cross-region gateway per-account connection caps.
	ScyllaLimits bool
	// ScyllaVoiceRouting (REGIONAL_SCYLLA_VOICE_ROUTING) opts into Scylla SERIAL CAS
	// regional LiveKit room placement authority (migration 074).
	ScyllaVoiceRouting bool
	// ScyllaEventBus (REGIONAL_SCYLLA_EVENT_BUS) opts into the durable Scylla cross-region
	// gateway event bus (migration 075) so each region can run its own independent Redis.
	ScyllaEventBus bool
	// WebURL is the browser-facing URL of the web client (e.g. https://web.strafe.chat),
	// advertised on GET / so clients/tools can discover it. Optional.
	WebURL string
	// CommunityInviteURL is this instance's official community invite, advertised to clients.
	// Empty hides the home-page community action.
	CommunityInviteURL string
}

type HTTPConfig struct {
	Port        string
	BodyLimitKB int      // max request body size in KB (default 1024 = 1MB)
	CORSOrigins []string // allowed origins; nil = allow all (dev)
	// TrustedProxies lists the reverse proxies whose X-Forwarded-For header is believed
	// (IPs, CIDRs, or the words "loopback", "linklocal", "private"). Empty = none: c.IP()
	// is the TCP peer, so behind a proxy every request would share the proxy's address and
	// the per-IP rate limits would throttle all users together.
	TrustedProxies []string
}

type StargateConfig struct {
	RoomPreviewRecovery bool   // staging room previews and private read-cursor CAS
	MessageRecovery     bool   // staging-only same-row message invalidation markers
	RecheckRooms        bool   // opt-in periodic room access reconciliation for staging
	Port                string // WebSocket server port (e.g. 4001)
	Region              string // instance region for multi-region (e.g. "us-east", "eu-west")
	// PublicURL is the browser-facing gateway URL advertised on GET / (e.g.
	// wss://chat.example.com/gateway/events). Optional; when empty the / route falls back
	// to Federation.GatewayURL. The gateway itself always runs - this only affects what is
	// advertised to clients.
	PublicURL       string
	AllowedOrigins  []string // allowed origins for CheckOrigin (e.g. https://web.strafe.chat)
	ReadBufferSize  int      // bytes (default 4096)
	WriteBufferSize int      // bytes (default 4096)
	MaxConnsPerUser int      // per-account simultaneous gateway socket cap (default 25)
}

type SessionConfig struct {
	TTLSeconds int
	TokenBytes int
}

type FeatureFlags struct {
	Captcha    bool
	InviteOnly bool
	// InstanceAdmins may mint and revoke instance invites regardless of what the database
	// says. The account that registers first is made an admin automatically, so this is
	// the escape hatch for an operator who has lost that account - never the usual route.
	InstanceAdmins []int64
	// PMPolicy decides who may START a direct message (or pull someone into a group DM):
	// "shared" (default) only friends and people who share a space with you; "open" anyone,
	// the pre-beta behaviour. Existing conversations are never re-checked, and blocks are
	// enforced in both modes.
	PMPolicy string
	// BlockDisposableEmail refuses registration with an address at a known throwaway-mail
	// provider (auth/disposable_domains.txt), on by default; BlockedEmailDomains is the
	// operator's own additions to that list (EMAIL_BLOCKED_DOMAINS, comma separated; a
	// domain covers its subdomains).
	BlockDisposableEmail bool
	BlockedEmailDomains  []string
	// DiscoverFederation lets this instance's Discover page show spaces listed on the
	// instances it federates with, and lets those instances read what is listed here.
	// A space's managers decide per listing (discover.Listing.FederateOptOut); this is the
	// operator's switch over the whole feature.
	DiscoverFederation bool
	// DiscordTemplates lets people create a space from a Discord server template: the API
	// fetches the template from discord.com (DISCORD_TEMPLATES, on by default). Off, the
	// instance never contacts Discord for it.
	DiscordTemplates bool
	// AgeRestricted lets this instance's spaces have rooms for people aged 18 and over, and shows
	// its adults those of other instances (AGE_RESTRICTED_ROOMS, off by default). Off, nobody here
	// sees such a room or joins such a space (spaces/age.go).
	AgeRestricted bool
	// DeviceIdleDays is how long an encryption device may go unused before it is removed
	// (DEVICE_IDLE_DAYS, 90 by default, at least 30; 0 keeps every device). See
	// devices.StartIdleDeviceSweeper.
	DeviceIdleDays int
}

// deviceIdleDays keeps a typo ("9") from removing the devices of people on a holiday.
func deviceIdleDays(n int) int {
	switch {
	case n <= 0:
		return 0
	case n < 30:
		return 30
	}
	return n
}

// CaptchaConfig configures the registration challenge. It only matters when
// Flags.Captcha is on; Load() refuses to start a half-configured instance rather than
// letting an operator believe registration is protected when it isn't.
type CaptchaConfig struct {
	// Provider is "turnstile", "friendly", "altcha" or "cap" (see internal/captcha).
	Provider string
	// SiteKey is public and is handed to clients so they can render the widget
	// (turnstile, friendly, cap). ALTCHA has none: the challenge comes from this server.
	SiteKey string
	// SecretKey verifies Turnstile and Cap tokens server-side. Never leaves the backend.
	SecretKey string
	// APIKey authenticates Friendly Captcha siteverify calls. Never leaves the backend.
	APIKey string
	// HMACKey signs ALTCHA challenges. Any random string of 32+ bytes; never leaves the
	// backend.
	HMACKey string
	// CapPublicURL is the Cap instance as a *browser* must reach it (the widget fetches
	// its challenge straight from Cap, not through this API), so it is public and goes
	// out in GET /. CapInternalURL is how this server reaches it - inside compose that is
	// http://cap:3000, which never leaves the private network - and defaults to
	// CapPublicURL when unset, which is right for a single-host deployment.
	CapPublicURL   string
	CapInternalURL string
}

// TwoFactorConfig is account 2FA: TOTP authenticator codes (always available - the secret
// never leaves this server, so there is nothing to configure) and WebAuthn passkeys/security
// keys (available only once the instance knows its own browser-facing origin, because a
// WebAuthn ceremony is bound to it by the browser itself).
type TwoFactorConfig struct {
	// TOTPEncryptionKey wraps every TOTP secret at rest (32 bytes, hex). Unlike a password
	// hash this must be reversible - the server computes the code to compare - so it is
	// AES-256-GCM'd under this key rather than hashed. Required unconditionally: a key that
	// could vary across restarts would make every enrolled account's codes stop working
	// (or, worse, silently re-derive the wrong ones) the next time the process starts.
	TOTPEncryptionKey string
	// WebAuthnEnabled mirrors WebAuthnRPID != "": derived from App.WebURL, since a passkey
	// is bound to the exact origin it was created on and cannot be configured separately
	// from "what origin does this instance's web client run on".
	WebAuthnEnabled bool
	WebAuthnRPID    string
	WebAuthnRPName  string
	WebAuthnOrigins []string
}

// MailConfig is outbound email: the verification link a new account gets and the
// password-reset link anyone can ask for. Off unless SMTP_HOST is set; everything else has
// a default. The compose deployment points this at its bundled send-only relay
// (deploy/mail, a maddy instance on the private network); any other SMTP server - an
// existing mail server, a provider's submission endpoint - works the same way.
type MailConfig struct {
	Enabled  bool
	Host     string
	Port     int
	Username string
	Password string
	// TLS is how the connection to Host is protected: "starttls" (the default; STARTTLS
	// is required and a server that will not upgrade is refused), "tls" (implicit TLS
	// from the first byte, usually port 465) or "none" (plaintext - only for a relay on
	// the same private network, which is what the bundled one is).
	TLS string
	// From is the sender address; its domain is what SPF/DKIM/DMARC are checked against,
	// so it must be a domain whose DNS you control. Defaults to noreply@<FEDERATION_DOMAIN>
	// (or the WEB_URL host).
	From     string
	FromName string
	// VerificationRequired gates sign-in on a verified address: a new account is sent a
	// link at registration and cannot log in until it is clicked. Accounts that predate
	// the switch are asked to verify once at their next sign-in. Needs Enabled.
	VerificationRequired bool
	// LinkBase is the web client's URL (App.WebURL); every link in an email is under it.
	LinkBase string
	// InstanceName is how the instance introduces itself in subjects and bodies: the
	// INSTANCE_NAME, else the federation domain, WEB_URL host, or "StrafeChat".
	InstanceName string
}

// PushConfig is Web Push delivery to signed-in devices (internal/modules/push). The
// instance speaks plain RFC 8030/8291/8292 Web Push to whatever endpoint a device
// registered - a push gateway for an app build, a UnifiedPush distributor, a browser's push
// service - so it needs no Google or Apple credentials of its own. Every body is encrypted
// to the device's key; nobody in the middle sees content.
type PushConfig struct {
	// Enabled is the master switch (PUSH_ENABLED, default on). Off: the push routes answer
	// 404 and nothing is queued or sent.
	Enabled bool
	// VAPIDPrivateKey is the instance's RFC 8292 application-server key: base64url of the
	// raw 32-byte P-256 scalar. Empty = generate one on first start and keep it in the
	// database, where every API replica finds the same one.
	VAPIDPrivateKey string
	// VAPIDSubject is the contact URI push services may use to reach the operator
	// (mailto: or https:). Defaults to https://<federation domain or WEB_URL host>.
	VAPIDSubject string
	// AllowedHosts, when non-empty, limits push endpoints to these hosts and their
	// subdomains (e.g. push.strafe.chat, ntfy.sh). Empty = any public HTTPS host.
	AllowedHosts []string
	// AllowInsecure admits http:// endpoints and private/loopback addresses - development
	// only, for a gateway or distributor running on the same machine.
	AllowInsecure bool
	// Workers is how many delivery goroutines each API process runs.
	Workers int
	// LocalGateways are push gateways that run beside this instance (deploy's pushgateway
	// profile): pushes to an endpoint under Public go to Internal over the local network
	// instead of out to the instance's own public address, which a server often cannot reach
	// from inside a container. PUSH_LOCAL_GATEWAY="<public URL>=<internal URL>", comma
	// separated. Set by the operator, so Internal may be a private address.
	LocalGateways []LocalGateway
}

// LocalGateway maps a push gateway's public URL to where this instance reaches it.
type LocalGateway struct {
	Public   string
	Internal string
}

// parseLocalGateways reads PUSH_LOCAL_GATEWAY; malformed pairs are skipped. Both sides are
// absolute http(s) URLs without query or fragment, kept without a trailing slash.
func parseLocalGateways(raw string) []LocalGateway {
	var out []LocalGateway
	for _, pair := range strings.Split(raw, ",") {
		pub, internal, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			continue
		}
		pub, internal = strings.TrimRight(strings.TrimSpace(pub), "/"), strings.TrimRight(strings.TrimSpace(internal), "/")
		if !plainHTTPURL(pub) || !plainHTTPURL(internal) {
			continue
		}
		out = append(out, LocalGateway{Public: pub, Internal: internal})
	}
	return out
}

func plainHTTPURL(raw string) bool {
	u, err := neturl.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

type DatabaseConfig struct {
	Scylla ScyllaConfig
	Redis  RedisConfig
}

type ScyllaConfig struct {
	// LocalDC pins query coordinators to this datacenter. Empty preserves single-DC
	// discovery.
	LocalDC string
	// Consistency sets the default non-SERIAL query consistency (default "QUORUM";
	// supports "QUORUM", "LOCAL_QUORUM", "LOCAL_ONE"). SERIAL LWTs always stay global SERIAL.
	Consistency string
	Hosts       []string
	Port        int
	Keyspace    string
}

type RedisConfig struct {
	Addr         string
	DB           int    // logical database index (default 0) - lets two instances share one Redis
	PoolSize     int    // max connections in pool (default 10)
	CacheEnabled bool   // enable Redis cache-aside for sessions, users, relationships
	CachePrefix  string // Redis key prefix (e.g. "equinox:") for cache keys
}

func Load() (*Config, error) {
	regions, regionsErr := parseRegions(getEnvString("REGIONS_JSON", ""))
	cfg := &Config{
		Regions:    regions,
		regionsErr: regionsErr,
		App: AppConfig{
			CommunityInviteURL: strings.TrimSpace(getEnvString("COMMUNITY_INVITE_URL", "")),
			Version:            buildinfo.Version(),
			SnowflakeNode:      int64(getEnvInt("SNOWFLAKE_NODE_ID", 0)),
			SnowflakeRange:     strings.TrimSpace(getEnvString("SNOWFLAKE_NODE_RANGE", "")),
			ScyllaIDAuthority:  getEnvBool("REGIONAL_SCYLLA_ID_AUTHORITY", false),
			ScyllaLeases:       getEnvBool("REGIONAL_SCYLLA_LEASES", false),
			ScyllaAuthState:    getEnvBool("REGIONAL_SCYLLA_AUTH_STATE", false),
			ScyllaLimits:       getEnvBool("REGIONAL_SCYLLA_LIMITS", false),
			ScyllaVoiceRouting: getEnvBool("REGIONAL_SCYLLA_VOICE_ROUTING", false),
			ScyllaEventBus:     getEnvBool("REGIONAL_SCYLLA_EVENT_BUS", false),
			WebURL:             strings.TrimRight(strings.TrimSpace(getEnvString("WEB_URL", "")), "/"),
		},
		HTTP: HTTPConfig{
			Port:           getEnvString("PORT", "4000"),
			BodyLimitKB:    getEnvInt("HTTP_BODY_LIMIT_KB", 0), // 0 = derived below from the attachment cap
			CORSOrigins:    getEnvArray("CORS_ORIGINS", nil),
			TrustedProxies: getEnvArray("TRUSTED_PROXIES", nil),
		},
		Session: SessionConfig{
			TTLSeconds: getEnvInt("SESSION_TTL_SECONDS", 86400*7), // 7 days
			TokenBytes: getEnvInt("SESSION_TOKEN_BYTES", 32),
		},
		Stargate: StargateConfig{
			RoomPreviewRecovery: getEnvBool("REGIONAL_ROOM_PREVIEW_RECOVERY", false),
			MessageRecovery:     getEnvBool("REGIONAL_MESSAGE_RECOVERY", false),
			RecheckRooms:        getEnvBool("STARGATE_RECHECK_ROOMS", false),
			Port:                getEnvString("STARGATE_PORT", "4001"),
			Region:              getEnvString("STARGATE_REGION", "default"),
			PublicURL:           strings.TrimRight(strings.TrimSpace(getEnvString("STARGATE_PUBLIC_URL", "")), "/"),
			AllowedOrigins:      getEnvArray("STARGATE_ALLOWED_ORIGINS", nil),
			ReadBufferSize:      getEnvInt("STARGATE_READ_BUFFER", 4096),
			WriteBufferSize:     getEnvInt("STARGATE_WRITE_BUFFER", 4096),
			MaxConnsPerUser:     max(1, getEnvInt("STARGATE_MAX_CONNS_PER_USER", 25)),
		},
		Nebula: NebulaConfig{
			BaseURL:            getEnvString("NEBULA_BASE_URL", ""),
			PublicURL:          getEnvString("NEBULA_PUBLIC_URL", ""),
			UploadSecret:       getEnvString("NEBULA_UPLOAD_SECRET", ""),
			AvatarMaxBytes:     getEnvInt("NEBULA_AVATAR_MAX_MB", 8) * 1024 * 1024,
			BannerMaxBytes:     getEnvInt("NEBULA_BANNER_MAX_MB", 8) * 1024 * 1024,
			AttachmentMaxBytes: getEnvInt("NEBULA_ATTACHMENT_MAX_MB", 25) * 1024 * 1024,
			EmojiMaxBytes:      getEnvInt("NEBULA_EMOJI_MAX_KB", 512) * 1024,
		},
		Federation: FederationConfig{
			Domain:         strings.ToLower(strings.TrimSpace(getEnvString("FEDERATION_DOMAIN", ""))),
			PublicURL:      strings.TrimRight(strings.TrimSpace(getEnvString("FEDERATION_PUBLIC_URL", "")), "/"),
			GatewayURL:     strings.TrimSpace(getEnvString("FEDERATION_GATEWAY_URL", "")),
			SigningKeySeed: strings.TrimSpace(getEnvString("FEDERATION_SIGNING_KEY", "")),
			KeyFile:        getEnvString("FEDERATION_KEY_FILE", "./federation.key"),
			Allowlist:      cleanDomains(getEnvArray("FEDERATION_ALLOWLIST", nil)),
			Blocklist:      cleanDomains(getEnvArray("FEDERATION_BLOCKLIST", nil)),
			Runtime:        NewRuntimePeerLists(),
			StaticPeers:    parseStaticPeers(getEnvString("FEDERATION_STATIC_PEERS", "")),
			AllowInsecure:  getEnvBool("FEDERATION_ALLOW_INSECURE", false),
			MemberPage:     getEnvInt("FEDERATION_MEMBER_PAGE", 1000),
		},
		Flags: FeatureFlags{
			Captcha:        getEnvBool("CAPTCHA", false),
			InviteOnly:     getEnvBool("INVITE_ONLY", false),
			InstanceAdmins: parseIDList(getEnvArray("INSTANCE_ADMINS", nil)),
			PMPolicy:       strings.ToLower(strings.TrimSpace(getEnvString("PM_POLICY", "shared"))),

			DiscoverFederation:   getEnvBool("DISCOVER_FEDERATION", true),
			DiscordTemplates:     getEnvBool("DISCORD_TEMPLATES", true),
			AgeRestricted:        getEnvBool("AGE_RESTRICTED_ROOMS", false),
			DeviceIdleDays:       deviceIdleDays(getEnvInt("DEVICE_IDLE_DAYS", 90)),
			BlockDisposableEmail: getEnvBool("EMAIL_BLOCK_DISPOSABLE", true),
			BlockedEmailDomains:  cleanDomains(getEnvArray("EMAIL_BLOCKED_DOMAINS", nil)),
		},
		Captcha: loadCaptchaConfig(),
		Voice:   loadVoiceConfig(),
		Gifs:    loadGifsConfig(),
		Games:   loadGamesConfig(),
		Music:   loadMusicConfig(),
		Database: DatabaseConfig{
			Scylla: ScyllaConfig{
				LocalDC:     strings.TrimSpace(getEnvString("SCYLLA_LOCAL_DC", "")),
				Consistency: strings.ToUpper(strings.TrimSpace(getEnvString("SCYLLA_CONSISTENCY", "QUORUM"))),
				Hosts:       getEnvArray("SCYLLA_HOSTS", []string{"localhost"}),
				Port:        getEnvInt("SCYLLA_PORT", 9042),
				Keyspace:    getEnvString("SCYLLA_KEYSPACE", "strafechat"),
			},
			Redis: RedisConfig{
				Addr:         getEnvStringOr("REDIS_ADDR", "REDIS_ADDRS", "localhost:6379"),
				DB:           getEnvInt("REDIS_DB", 0),
				PoolSize:     getEnvInt("REDIS_POOL_SIZE", 10),
				CacheEnabled: getEnvBool("REDIS_CACHE_ENABLED", true),
				CachePrefix:  getEnvString("REDIS_CACHE_PREFIX", "equinox:"),
			},
		},
		Log: LogConfig{
			Level: logger.ParseLevel(getEnvString("LOG_LEVEL", "info")),
		},
	}

	cfg.Federation.Enabled = cfg.Federation.Domain != ""
	cfg.TwoFactor = loadTwoFactorConfig(getEnvString("TOTP_ENCRYPTION_KEY", ""), cfg.App.WebURL)
	cfg.Mail = loadMailConfig(cfg.App.WebURL, cfg.Federation.Domain)
	cfg.Push = loadPushConfig(cfg.App.WebURL, cfg.Federation.Domain)
	cfg.Media = loadMediaProxyConfig()
	cfg.Webhooks = loadWebhooksConfig(cfg.Mail.InstanceName)
	cfg.Connections = loadConnectionsConfig(cfg.App.WebURL, cfg.Federation.PublicURL)
	cfg.BotEndpointsAllowPrivate = getEnvBool("BOT_ENDPOINTS_ALLOW_PRIVATE", false)
	cfg.SSO = loadSSOConfig()

	// The body limit has to fit the largest attachment plus multipart overhead, or uploads
	// fail with a 413 before the attachment code ever sees them. Deriving it means raising
	// ATTACHMENT_MAX_MB is one change, not two that have to be kept in step by hand.
	if cfg.HTTP.BodyLimitKB <= 0 {
		cfg.HTTP.BodyLimitKB = max(1024, cfg.Nebula.AttachmentMaxBytes/1024+2048)
	}
	if err := validate(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// parseIDList turns a list of snowflake strings into ids, skipping anything unparseable
// rather than refusing to boot: a typo in INSTANCE_ADMINS should cost that one entry, not
// the whole instance.
func parseIDList(in []string) []int64 {
	out := make([]int64, 0, len(in))
	for _, raw := range in {
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || n <= 0 {
			continue
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cleanDomains(list []string) []string {
	out := make([]string, 0, len(list))
	for _, d := range list {
		d = strings.ToLower(strings.TrimSpace(d))
		if d != "" {
			out = append(out, d)
		}
	}
	return out
}

// parseStaticPeers parses "domain=https://host[,domain2=http://host2]".
func parseStaticPeers(raw string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.IndexByte(part, '=')
		if i <= 0 {
			continue
		}
		domain := strings.ToLower(strings.TrimSpace(part[:i]))
		base := strings.TrimRight(strings.TrimSpace(part[i+1:]), "/")
		if domain != "" && base != "" {
			out[domain] = base
		}
	}
	return out
}

func validate(cfg *Config) error {
	if cfg.Stargate.RoomPreviewRecovery && !cfg.Stargate.MessageRecovery {
		return errors.New("REGIONAL_ROOM_PREVIEW_RECOVERY requires REGIONAL_MESSAGE_RECOVERY")
	}
	if cfg.Federation.Enabled {
		if cfg.Federation.PublicURL == "" {
			return errors.New("FEDERATION_PUBLIC_URL is required when FEDERATION_DOMAIN is set")
		}
		if !cfg.Federation.AllowInsecure && !strings.HasPrefix(cfg.Federation.PublicURL, "https://") {
			return errors.New("FEDERATION_PUBLIC_URL must be https:// (or set FEDERATION_ALLOW_INSECURE=true for development)")
		}
		// A federating instance is a public one. With no allowed origins the gateway
		// accepts a WebSocket from any site, and since it also accepts the session cookie,
		// any page a signed-in user visits could open an authenticated gateway connection
		// in their name (cross-site WebSocket hijacking). Refuse to boot that way rather
		// than run open while the operator believes the instance is locked down.
		if !cfg.Federation.AllowInsecure && len(cfg.Stargate.AllowedOrigins) == 0 {
			return errors.New("STARGATE_ALLOWED_ORIGINS is required on a federating instance (the web client's origin, e.g. https://chat.example.org)")
		}
	}
	if cfg.HTTP.Port == "" {
		return errors.New("PORT is required")
	}
	if _, err := strconv.Atoi(cfg.HTTP.Port); err != nil {
		return errors.New("PORT must be numeric")
	}
	if cfg.App.SnowflakeNode < 0 || cfg.App.SnowflakeNode > 1023 {
		return errors.New("SNOWFLAKE_NODE_ID must be 0-1023 (unique per instance)")
	}
	// Refuse to boot half-configured rather than accepting every registration while the
	// operator believes the instance is protected.
	if cfg.Flags.PMPolicy == "" {
		cfg.Flags.PMPolicy = "shared"
	}
	switch cfg.Flags.PMPolicy {
	case "shared", "open":
	default:
		return errors.New("PM_POLICY must be \"shared\" (friends and shared spaces only) or \"open\"")
	}
	if cfg.Flags.Captcha {
		if err := validateCaptcha(cfg.Captcha); err != nil {
			return err
		}
	}
	if err := validateVoice(cfg.Voice); err != nil {
		return err
	}
	if cfg.regionsErr != nil {
		return cfg.regionsErr
	}
	if err := validateTwoFactor(cfg.TwoFactor); err != nil {
		return err
	}
	if err := validateMail(cfg.Mail); err != nil {
		return err
	}
	if err := validatePush(cfg.Push); err != nil {
		return err
	}
	if err := validateMediaProxy(cfg.Media); err != nil {
		return err
	}
	if err := validateCommunityInviteURL(cfg.App.CommunityInviteURL); err != nil {
		return err
	}
	if err := validateSSO(cfg.SSO, cfg.App.WebURL); err != nil {
		return err
	}
	return nil
}

// loadMediaProxyConfig reads MEDIA_PROXY*. Everything has a default, so an instance gets
// the proxy without setting anything.
func loadMediaProxyConfig() MediaProxyConfig {
	m := MediaProxyConfig{
		Enabled:      getEnvBool("MEDIA_PROXY", true),
		Key:          strings.TrimSpace(getEnvString("MEDIA_PROXY_KEY", "")),
		MaxBytes:     getEnvInt("MEDIA_PROXY_MAX_MB", 8) * 1024 * 1024,
		AllowPrivate: getEnvBool("MEDIA_PROXY_ALLOW_PRIVATE", false),
	}
	// A value that does not parse leaves 0, which validate refuses by name.
	m.CacheTTL, _ = parseDays(strings.TrimSpace(getEnvString("MEDIA_PROXY_CACHE_TTL", "30d")))
	if gb, err := strconv.Atoi(strings.TrimSpace(getEnvString("MEDIA_PROXY_CACHE_MAX_GB", "5"))); err == nil && gb > 0 && gb <= maxMediaCacheGB {
		m.CacheMaxBytes = int64(gb) << 30
	}
	return m
}

// maxMediaCacheGB is the largest MEDIA_PROXY_CACHE_MAX_GB read (a petabyte): past it the
// byte count would overflow.
const maxMediaCacheGB = 1 << 20

// parseDays is time.ParseDuration plus a whole-days form ("7d"), which is how a cache
// lifetime is naturally written.
func parseDays(raw string) (time.Duration, bool) {
	if n, ok := strings.CutSuffix(raw, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days <= 0 {
			return 0, false
		}
		return time.Duration(days) * 24 * time.Hour, true
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

func validateMediaProxy(m MediaProxyConfig) error {
	if !m.Enabled {
		return nil
	}
	if m.Key != "" && len(m.Key) < 32 {
		return errors.New("MEDIA_PROXY_KEY must be at least 32 characters (openssl rand -hex 32), or empty to have one generated")
	}
	if m.MaxBytes < 1024*1024 || m.MaxBytes > 100*1024*1024 {
		return errors.New("MEDIA_PROXY_MAX_MB must be 1-100")
	}
	if m.CacheTTL < time.Minute {
		return errors.New("MEDIA_PROXY_CACHE_TTL must be a duration of at least a minute, like 7d or 12h")
	}
	if m.CacheMaxBytes < 1<<30 {
		return errors.New("MEDIA_PROXY_CACHE_MAX_GB must be a whole number of gigabytes, at least 1")
	}
	return nil
}

// A passkey is bound to the web hostname. The browser sends only the scheme,
// ASCII hostname and non-default port as its origin, even for a web app under
// a path. Keep passkeys off if WEB_URL cannot supply a valid relying party.
func loadTwoFactorConfig(totpKey, webURL string) TwoFactorConfig {
	tf := TwoFactorConfig{TOTPEncryptionKey: strings.TrimSpace(totpKey)}
	u, err := neturl.Parse(webURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || strings.HasPrefix(u.Host, "[") {
		return tf
	}
	host, err := idna.Lookup.ToASCII(u.Hostname())
	if err != nil || protocol.ValidateRPID(host) != nil {
		return tf
	}
	origin := u.Scheme + "://" + host
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return tf
		}
		if !(u.Scheme == "https" && n == 443 || u.Scheme == "http" && n == 80) {
			origin += ":" + strconv.FormatUint(n, 10)
		}
	}
	tf.WebAuthnEnabled = true
	tf.WebAuthnRPID = host
	tf.WebAuthnRPName = "StrafeChat"
	tf.WebAuthnOrigins = []string{origin}
	return tf
}

func validateTwoFactor(tf TwoFactorConfig) error {
	if len(tf.TOTPEncryptionKey) != 64 {
		return errors.New("TOTP_ENCRYPTION_KEY is required and must be 64 hex characters / 32 bytes (openssl rand -hex 32)")
	}
	if _, err := hex.DecodeString(tf.TOTPEncryptionKey); err != nil {
		return errors.New("TOTP_ENCRYPTION_KEY must be hex-encoded (openssl rand -hex 32)")
	}
	return nil
}

// loadMailConfig reads SMTP_* / MAIL_* / EMAIL_VERIFICATION. Enabled is simply "SMTP_HOST
// is set": there is no separate on/off flag to fall out of step with the host, the same
// shape voice uses with LIVEKIT_URL. The sender address and the instance's display name
// fall back to the identity the instance already has (its federation domain, its web URL)
// so a compose deployment needs to fill in nothing beyond the host.
func loadMailConfig(webURL, federationDomain string) MailConfig {
	env := func(k string) string { return strings.TrimSpace(getEnvString(k, "")) }
	m := MailConfig{
		Host:                 env("SMTP_HOST"),
		Port:                 getEnvInt("SMTP_PORT", 0),
		Username:             env("SMTP_USERNAME"),
		Password:             getEnvString("SMTP_PASSWORD", ""),
		TLS:                  strings.ToLower(env("SMTP_TLS")),
		From:                 env("MAIL_FROM"),
		FromName:             env("MAIL_FROM_NAME"),
		VerificationRequired: getEnvBool("EMAIL_VERIFICATION", false),
		LinkBase:             strings.TrimRight(webURL, "/"),
	}
	m.Enabled = m.Host != ""
	if m.TLS == "" {
		m.TLS = "starttls"
	}
	if m.Port == 0 {
		if m.TLS == "tls" {
			m.Port = 465
		} else {
			m.Port = 587
		}
	}
	if m.FromName == "" {
		m.FromName = "StrafeChat"
	}
	domain := federationDomain
	if domain == "" {
		if u, err := neturl.Parse(webURL); err == nil {
			domain = u.Hostname()
		}
	}
	m.InstanceName = env("INSTANCE_NAME")
	if m.InstanceName == "" {
		m.InstanceName = domain
	}
	if m.InstanceName == "" {
		m.InstanceName = "StrafeChat"
	}
	if m.From == "" && domain != "" {
		m.From = "noreply@" + domain
	}
	return m
}

// validateMail refuses the configurations that would fail at the first email rather than
// at boot: a verification requirement with nothing to send through, a sender address that
// is not one, links with nowhere to point. Reaching the SMTP server itself is checked
// per send - a relay being down must not keep the whole API from starting.
func validateMail(m MailConfig) error {
	if !m.Enabled {
		if m.VerificationRequired {
			return errors.New("EMAIL_VERIFICATION=true requires SMTP_HOST (an SMTP server to send the verification links through)")
		}
		return nil
	}
	switch m.TLS {
	case "starttls", "tls", "none":
	default:
		return errors.New("SMTP_TLS must be starttls, tls or none")
	}
	if m.Port < 1 || m.Port > 65535 {
		return errors.New("SMTP_PORT must be 1-65535")
	}
	if (m.Username == "") != (m.Password == "") {
		return errors.New("SMTP_USERNAME and SMTP_PASSWORD must be set together (or neither, for a relay that trusts the network)")
	}
	if m.From == "" {
		return errors.New("MAIL_FROM is required when SMTP_HOST is set and neither FEDERATION_DOMAIN nor WEB_URL gives a domain to derive it from")
	}
	if addr, err := netmail.ParseAddress(m.From); err != nil || addr.Address != m.From {
		return errors.New("MAIL_FROM must be a bare address like noreply@chat.example.com (the display name comes from MAIL_FROM_NAME)")
	}
	if m.LinkBase == "" {
		return errors.New("WEB_URL is required when SMTP_HOST is set - the links in every email point at the web client")
	}
	return nil
}

// loadPushConfig reads PUSH_*. The VAPID subject falls back to the identity the instance
// already has (its federation domain, else its web client's host), the same way the mail
// sender address does, so a deployment fills in nothing to get push.
func loadPushConfig(webURL, federationDomain string) PushConfig {
	p := PushConfig{
		Enabled:         getEnvBool("PUSH_ENABLED", true),
		VAPIDPrivateKey: strings.TrimSpace(getEnvString("PUSH_VAPID_PRIVATE_KEY", "")),
		VAPIDSubject:    strings.TrimSpace(getEnvString("PUSH_VAPID_SUBJECT", "")),
		AllowedHosts:    cleanDomains(getEnvArray("PUSH_ALLOWED_HOSTS", nil)),
		AllowInsecure:   getEnvBool("PUSH_ALLOW_INSECURE", false),
		Workers:         getEnvInt("PUSH_WORKERS", 4),
		LocalGateways:   parseLocalGateways(getEnvString("PUSH_LOCAL_GATEWAY", "")),
	}
	if p.VAPIDSubject == "" {
		host := federationDomain
		if host == "" {
			if u, err := neturl.Parse(webURL); err == nil {
				host = u.Host
			}
		}
		if host == "" {
			// Nothing to name the instance by (a bare development setup). Push services
			// only use the subject to contact an operator; a syntactically valid one keeps
			// strict services (Apple's web push) from refusing every request.
			host = "localhost"
		}
		p.VAPIDSubject = "https://" + host
	}
	return p
}

// validatePush refuses the settings that would fail on every delivery rather than at boot.
func validatePush(p PushConfig) error {
	if !p.Enabled {
		return nil
	}
	if p.VAPIDPrivateKey != "" {
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(p.VAPIDPrivateKey, "="))
		if err == nil && len(raw) == 32 {
			_, err = ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
		}
		if err != nil || len(raw) != 32 {
			return errors.New("PUSH_VAPID_PRIVATE_KEY must be base64url of a raw 32-byte P-256 private key (or unset, to have one generated)")
		}
	}
	if !strings.HasPrefix(p.VAPIDSubject, "mailto:") && !strings.HasPrefix(p.VAPIDSubject, "https://") {
		return errors.New("PUSH_VAPID_SUBJECT must be a mailto: or https: URI (RFC 8292), e.g. mailto:admin@chat.example.com")
	}
	if p.Workers < 1 || p.Workers > 64 {
		return errors.New("PUSH_WORKERS must be 1-64")
	}
	return nil
}

// loadGifsConfig reads GIPHY_API_KEY / HEYPSTER_API_KEY. The STRAFE_-prefixed names are
// what the web container read when it still put the keys into config.js; an existing .env
// carries them under those names, so they keep working as a fallback.
func loadGifsConfig() GifsConfig {
	env := func(k string) string { return strings.TrimSpace(getEnvString(k, "")) }
	return GifsConfig{
		GiphyAPIKey:    firstNonEmpty(env("GIPHY_API_KEY"), env("STRAFE_GIPHY_API_KEY")),
		HeypsterAPIKey: firstNonEmpty(env("HEYPSTER_API_KEY"), env("STRAFE_HEYPSTER_API_KEY")),
	}
}

// loadMusicConfig reads MUSIC_ART_LOOKUP (on by default), MUSICBRAINZ_URL and COVERART_URL.
func loadMusicConfig() MusicConfig {
	base := func(k, def string) string {
		return strings.TrimRight(strings.TrimSpace(getEnvString(k, def)), "/")
	}
	return MusicConfig{
		ArtLookup:      getEnvBool("MUSIC_ART_LOOKUP", true),
		MusicBrainzURL: base("MUSICBRAINZ_URL", "https://musicbrainz.org"),
		CoverArtURL:    base("COVERART_URL", "https://coverartarchive.org"),
	}
}

// loadGamesConfig reads IGDB_CLIENT_ID / IGDB_CLIENT_SECRET (a Twitch application's).
func loadGamesConfig() GamesConfig {
	env := func(k string) string { return strings.TrimSpace(getEnvString(k, "")) }
	return GamesConfig{IGDBClientID: env("IGDB_CLIENT_ID"), IGDBClientSecret: env("IGDB_CLIENT_SECRET")}
}

func loadVoiceConfig() VoiceConfig {
	env := func(k string) string { return strings.TrimSpace(getEnvString(k, "")) }
	v := VoiceConfig{
		PublicURL:   strings.TrimRight(env("LIVEKIT_URL"), "/"),
		InternalURL: strings.TrimRight(env("LIVEKIT_INTERNAL_URL"), "/"),
		APIKey:      env("LIVEKIT_API_KEY"),
		APISecret:   env("LIVEKIT_API_SECRET"),
	}
	v.Enabled = v.APIKey != "" || v.APISecret != ""
	if raw := env("LIVEKIT_REGIONS_JSON"); raw != "" {
		var parsed map[string]VoiceRegionConfig
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			v.regionsJSONErr = fmt.Sprintf("LIVEKIT_REGIONS_JSON: %v", err)
		} else if len(parsed) > 0 {
			v.Regions = make(map[string]VoiceRegionConfig, len(parsed))
			for reg, rc := range parsed {
				name := strings.TrimSpace(reg)
				rc.PublicURL = strings.TrimRight(strings.TrimSpace(rc.PublicURL), "/")
				rc.InternalURL = strings.TrimRight(strings.TrimSpace(rc.InternalURL), "/")
				rc.APIKey = strings.TrimSpace(rc.APIKey)
				rc.APISecret = strings.TrimSpace(rc.APISecret)
				if rc.InternalURL == "" && rc.PublicURL != "" {
					switch {
					case strings.HasPrefix(rc.PublicURL, "wss://"):
						rc.InternalURL = "https://" + strings.TrimPrefix(rc.PublicURL, "wss://")
					case strings.HasPrefix(rc.PublicURL, "ws://"):
						rc.InternalURL = "http://" + strings.TrimPrefix(rc.PublicURL, "ws://")
					default:
						rc.InternalURL = rc.PublicURL
					}
				}
				v.Regions[name] = rc
			}
			v.Enabled = true
		}
	}
	if v.InternalURL == "" && v.PublicURL != "" {
		// ws(s):// for browsers, http(s):// for the server API - same host and port.
		switch {
		case strings.HasPrefix(v.PublicURL, "wss://"):
			v.InternalURL = "https://" + strings.TrimPrefix(v.PublicURL, "wss://")
		case strings.HasPrefix(v.PublicURL, "ws://"):
			v.InternalURL = "http://" + strings.TrimPrefix(v.PublicURL, "ws://")
		default:
			v.InternalURL = v.PublicURL
		}
	}
	return v
}

func validateVoice(v VoiceConfig) error {
	if v.regionsJSONErr != "" {
		return errors.New(v.regionsJSONErr)
	}
	if !v.Enabled {
		return nil
	}
	if len(v.Regions) > 0 {
		for reg, rc := range v.Regions {
			if reg == "" {
				return errors.New("LIVEKIT_REGIONS_JSON contains an empty region name")
			}
			if rc.PublicURL == "" || rc.APIKey == "" || rc.APISecret == "" {
				return fmt.Errorf("LIVEKIT_REGIONS_JSON[%s] needs public_url, api_key and api_secret", reg)
			}
			if !strings.HasPrefix(rc.PublicURL, "ws://") && !strings.HasPrefix(rc.PublicURL, "wss://") {
				return fmt.Errorf("LIVEKIT_REGIONS_JSON[%s].public_url must be a ws:// or wss:// URL", reg)
			}
			if !strings.HasPrefix(rc.InternalURL, "http://") && !strings.HasPrefix(rc.InternalURL, "https://") {
				return fmt.Errorf("LIVEKIT_REGIONS_JSON[%s].internal_url must be an http:// or https:// URL", reg)
			}
			if len(rc.APISecret) < 32 {
				return fmt.Errorf("LIVEKIT_REGIONS_JSON[%s].api_secret must be at least 32 characters", reg)
			}
		}
		if v.PublicURL == "" && v.APIKey == "" && v.APISecret == "" {
			return nil
		}
	}
	if v.PublicURL == "" || v.APIKey == "" || v.APISecret == "" {
		return errors.New("voice needs all of LIVEKIT_URL, LIVEKIT_API_KEY and LIVEKIT_API_SECRET (unset all three to run without voice)")
	}
	if !strings.HasPrefix(v.PublicURL, "ws://") && !strings.HasPrefix(v.PublicURL, "wss://") {
		return errors.New("LIVEKIT_URL must be a ws:// or wss:// URL (what browsers connect to)")
	}
	if !strings.HasPrefix(v.InternalURL, "http://") && !strings.HasPrefix(v.InternalURL, "https://") {
		return errors.New("LIVEKIT_INTERNAL_URL must be an http:// or https:// URL")
	}
	// LiveKit itself refuses secrets shorter than this; fail here with a clearer message.
	if len(v.APISecret) < 32 {
		return errors.New("LIVEKIT_API_SECRET must be at least 32 characters (openssl rand -hex 32)")
	}
	return nil
}

// Supported registration challenge providers. The site key (public, sent to browsers) and
// the server-side secret have provider-specific names so an operator switching provider
// cannot accidentally hand one service's secret to another.
const supportedCaptchaProviders = "turnstile, friendly, altcha, cap"

func loadCaptchaConfig() CaptchaConfig {
	env := func(k string) string { return strings.TrimSpace(getEnvString(k, "")) }
	capPublic := strings.TrimRight(env("CAP_API_URL"), "/")
	c := CaptchaConfig{
		Provider:       strings.ToLower(strings.TrimSpace(getEnvString("CAPTCHA_PROVIDER", "altcha"))),
		APIKey:         env("FRIENDLY_CAPTCHA_API_KEY"),
		HMACKey:        env("ALTCHA_HMAC_KEY"),
		CapPublicURL:   capPublic,
		CapInternalURL: firstNonEmpty(strings.TrimRight(env("CAP_INTERNAL_URL"), "/"), capPublic),
	}
	// The site and secret keys are read from the chosen provider's own variables, never
	// from whichever happens to be filled in. An .env that still carries a previous
	// provider's keys is extremely normal - switching provider is exactly when they are
	// both present - and taking the wrong one would hand one service's key to another.
	switch c.Provider {
	case "turnstile":
		c.SiteKey, c.SecretKey = env("TURNSTILE_SITE_KEY"), env("TURNSTILE_SECRET_KEY")
	case "friendly":
		c.SiteKey = env("FRIENDLY_CAPTCHA_SITE_KEY")
	case "cap":
		c.SiteKey, c.SecretKey = env("CAP_SITE_KEY"), env("CAP_SECRET_KEY")
	}
	return c
}

func validateCaptcha(c CaptchaConfig) error {
	switch c.Provider {
	case "turnstile":
		if c.SiteKey == "" || c.SecretKey == "" {
			return errors.New("CAPTCHA_PROVIDER=turnstile requires TURNSTILE_SITE_KEY and TURNSTILE_SECRET_KEY")
		}
	case "friendly":
		if c.SiteKey == "" || c.APIKey == "" {
			return errors.New("CAPTCHA_PROVIDER=friendly requires FRIENDLY_CAPTCHA_SITE_KEY and FRIENDLY_CAPTCHA_API_KEY")
		}
	case "altcha":
		// Anything shorter is a key someone typed rather than generated, and the challenge
		// signature is only as strong as this.
		if len(c.HMACKey) < 32 {
			return errors.New("CAPTCHA_PROVIDER=altcha requires ALTCHA_HMAC_KEY of at least 32 characters (openssl rand -hex 32)")
		}
	case "cap":
		if c.CapPublicURL == "" || c.SiteKey == "" || c.SecretKey == "" {
			return errors.New("CAPTCHA_PROVIDER=cap requires CAP_API_URL, CAP_SITE_KEY and CAP_SECRET_KEY (create the site in the Cap dashboard)")
		}
		// The browser is sent here, so a bare host or a typo'd scheme would leave the
		// widget unable to fetch its challenge with nothing to say why.
		if !strings.HasPrefix(c.CapPublicURL, "http://") && !strings.HasPrefix(c.CapPublicURL, "https://") {
			return errors.New("CAP_API_URL must start with http:// or https://")
		}
	case "":
		return errors.New("CAPTCHA=true requires CAPTCHA_PROVIDER (supported: " + supportedCaptchaProviders + ")")
	default:
		return errors.New("unsupported CAPTCHA_PROVIDER " + c.Provider + " (supported: " + supportedCaptchaProviders + ")")
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Community links are public navigation, never executable URLs or credential-bearing ones.
func validateCommunityInviteURL(value string) error {
	if value == "" {
		return nil
	}
	u, err := neturl.Parse(value)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return errors.New("COMMUNITY_INVITE_URL must be an absolute http(s) URL without credentials")
	}
	return nil
}
