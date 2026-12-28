package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/devices"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/relationships"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/modules/voice"
	"github.com/StrafeChat/equinox/internal/safego"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Service is the federation engine: outbound relays (implements rooms.Federator,
// messages.Federator, spaces.Federator, devices.KeyRouter/FIDResolver) plus the state
// inbound handlers use.
type Service struct {
	cfg       *config.Config
	fcfg      config.FederationConfig
	redis     *redis.Client
	signer    *Signer
	discovery *Discovery
	client    *Client
	repo      Repository
	users     auth.UserRepository
	// activityUsers reads current relationship and block state without profile-cache races.
	activityUsers auth.UserRepository
	roomRepo      rooms.Repository
	roomSvc       *rooms.Service
	msgRepo       messages.Repository
	msgSvc        *messages.Service
	devSvc        *devices.Service
	relSvc        *relationships.Service
	// spaceSvc applies what peers say about spaces and serves their members' requests
	// (SetSpaces hands in the API's fully wired instance; until then an internal one).
	spaceSvc *spaces.Service
	// voice is the API's voice service (SetVoice); nil in a process without voice, where
	// relayed calls are acknowledged and ignored.
	voice *voice.Service
	// directory is the Discover module (SetDirectory): what this instance lists, and
	// whether a given space may be joined from a peer's directory page. nil until wired.
	directory DirectorySource
	// apps is the application store: which bots of this instance a peer may add (bots.go).
	apps applications.Repository
	// announce is the announcements module (SetAnnouncements); nil until wired.
	announce Announcements
	// commands is the commands module (SetCommands); nil until wired.
	commands Commands
	// Bots of other instances: this one's bans of them, the reports about its own they pass on,
	// and what each asks for (bot_trust.go).
	bans    auth.BanChecker
	reports BotReports
	asks    asksCache
	blocked blockCache

	// Relays to a peer go out in the order they were made, one at a time: ephemeral ones
	// (typing, presence, calls) through an in-memory queue per peer, everything else
	// through a durable per-peer worker over federation_outbox (see outbox.go).
	outMu     sync.Mutex
	outQueues map[string]chan func()
	outboxes  map[string]*peerOutbox
	failing   map[string]bool // peers the outbox currently cannot reach
	outboxOn  bool            // this process drains the outbox (the API; see startOutbox)
	outboxCtx context.Context
	// deliver hands one relay to a peer: the signed client in production, a stub in tests.
	deliver func(ctx context.Context, domain, method, path string, body any) error
	// outboxLeaseTTL and outboxLeaseFor replace the outbox lease's length and the lease
	// itself in tests; zero and nil mean outboxLeaseTTL and the peer's cluster.Lease.
	outboxLeaseTTL time.Duration
	outboxLeaseFor func(domain string) outboxLease
}

// outboxDepth bounds each peer's in-memory queue of ephemeral relays; beyond it they are
// dropped and logged rather than growing memory without limit while a peer is down.
const outboxDepth = 4096

// New builds the engine with its own repository/service instances (stateless wrappers
// over the same Scylla session the API uses).
func New(cfg *config.Config, session gocqlx.Session, rdb *redis.Client) (*Service, error) {
	if !cfg.Federation.Enabled {
		return nil, ErrFederationOff
	}
	signer, err := LoadSigner(cfg.Federation)
	if err != nil {
		return nil, err
	}
	return newService(cfg, session, rdb, signer), nil
}

// NewWithExistingKey is New for a process that shares the API's signing key but must never
// create it (the gateway): until the API has written the key this fails instead of
// minting a second identity that no peer would accept.
func NewWithExistingKey(cfg *config.Config, session gocqlx.Session, rdb *redis.Client) (*Service, error) {
	if !cfg.Federation.Enabled {
		return nil, ErrFederationOff
	}
	signer, err := LoadExistingSigner(cfg.Federation)
	if err != nil {
		return nil, err
	}
	return newService(cfg, session, rdb, signer), nil
}

func newService(cfg *config.Config, session gocqlx.Session, rdb *redis.Client, signer *Signer) *Service {
	activityUsers := auth.NewUserRepository(session)
	users := auth.NewCachedUserRepository(activityUsers, rdb, cfg)
	roomRepo := rooms.NewRepository(session, rooms.WithMessagePreviewRecovery(cfg.Stargate.RoomPreviewRecovery))
	spaceSvc := spaces.NewService(spaces.NewRepository(session), roomRepo, users, rdb, cfg)
	roomSvc := rooms.NewService(roomRepo, users, rdb, cfg, nil, spaceSvc)
	// PMAllowed judges a peer's announcement by the same rule a local PM meets, sharing a
	// space included.
	roomSvc.SetSharedSpaceChecker(spaceSvc)
	msgRepo := messages.NewRepository(session)
	msgSvc := messages.NewService(msgRepo, roomRepo, users, rdb, cfg, spaceSvc)
	devSvc := devices.NewService(devices.NewRepository(session), rdb, cfg)
	relSvc := relationships.NewService(relationships.NewRepository(session), users, rdb, cfg)
	discovery := NewDiscovery(cfg.Federation)
	s := &Service{
		cfg:           cfg,
		fcfg:          cfg.Federation,
		redis:         rdb,
		signer:        signer,
		discovery:     discovery,
		client:        NewClient(cfg.Federation, signer, discovery),
		repo:          NewRepository(session),
		users:         users,
		activityUsers: activityUsers,
		roomRepo:      roomRepo,
		roomSvc:       roomSvc,
		msgRepo:       msgRepo,
		msgSvc:        msgSvc,
		devSvc:        devSvc,
		relSvc:        relSvc,
		spaceSvc:      spaceSvc,
		apps:          applications.NewRepository(session),
		outQueues:     map[string]chan func(){},
		outboxes:      map[string]*peerOutbox{},
		failing:       map[string]bool{},
		outboxCtx:     context.Background(),
	}
	s.deliver = s.deliverWith
	roomSvc.SetFederationInfo(s)
	devSvc.SetRouter(s)
	// Inbound events apply through relSvc; it relays only for the accept a crossed
	// request produces, which the peer has not seen.
	relSvc.SetFederator(s)
	// A member of another instance writing into a space hosted here goes through msgSvc
	// and spaceSvc like a local member, and what they do must reach every other mirror.
	msgSvc.SetFederator(s)
	spaceSvc.SetFederator(s)
	logger.Info("federation", "enabled as %s (key %s)", cfg.Federation.Domain, signer.KeyID)
	return s
}

// SetSpaces hands in the API's spaces service (the one with the system-room messenger),
// so a remote member's join posts the same notice a local join does.
func (s *Service) SetSpaces(svc *spaces.Service) {
	if svc != nil {
		s.spaceSvc = svc
	}
}

// SetThreadHooks hands in the threads module, so a member of another instance writing in a
// thread hosted here keeps it alive as a local member does: this engine has its own messages
// service, and a thread hears about a message through whichever service stored it.
func (s *Service) SetThreadHooks(h messages.ThreadHooks) {
	s.msgSvc.SetThreadHooks(peerThreadHooks{h})
}

// SetMediaSigner hands in the instance's image proxy. This engine serves messages through its
// own messages service (a mirror's history, a peer's write coming back as MESSAGE_CREATE), and
// the embeds it serializes must point at this instance's proxy as the API's do.
func (s *Service) SetMediaSigner(m messages.MediaSigner) {
	s.msgSvc.SetMediaSigner(m)
}

// peerThreadHooks is the threads module as a peer's write reaches it.
type peerThreadHooks struct{ messages.ThreadHooks }

// OnThreadMessage: a write from a mirror runs with that mirror excluded from what it causes,
// because the reply carries the message. The reply says nothing about the thread waking up,
// so the mirror that woke it hears of that as every other mirror does.
func (h peerThreadHooks) OnThreadMessage(ctx context.Context, room *rooms.Room, senderID int64, mentioned []int64) {
	h.ThreadHooks.OnThreadMessage(withoutExcludedPeer(ctx), room, senderID, mentioned)
}

// OnThreadMentions: likewise, the reply to an edit says nothing about who joined.
func (h peerThreadHooks) OnThreadMentions(ctx context.Context, room *rooms.Room, senderID int64, mentioned []int64) {
	h.ThreadHooks.OnThreadMentions(withoutExcludedPeer(ctx), room, senderID, mentioned)
}

// infoProvider is the read-only slice of the engine (room / space → global identity)
// for processes that never relay anything, like the gateway's READY builder.
type infoProvider struct {
	repo   Repository
	domain string
}

// NewInfoProvider builds the read-only federation view; domain is this instance's own.
func NewInfoProvider(session gocqlx.Session, domain string) *infoProvider {
	return &infoProvider{repo: NewRepository(session), domain: strings.ToLower(domain)}
}

func (p *infoProvider) RoomFederation(ctx context.Context, roomID int64) *rooms.Federation {
	return roomFederation(ctx, p.repo, roomID)
}

func (p *infoProvider) RoomFederations(ctx context.Context, roomIDs []int64) map[int64]*rooms.Federation {
	return roomFederations(ctx, p.repo, roomIDs)
}

func (p *infoProvider) SpaceFederation(ctx context.Context, spaceID int64) *spaces.SpaceFederation {
	return spaceFederation(ctx, p.repo, spaceID, func(d string) bool { return d == "" || d == p.domain || d == LegacyServer })
}

func roomFederation(ctx context.Context, repo Repository, roomID int64) *rooms.Federation {
	m, err := repo.GetRoomMapping(ctx, roomID)
	if err != nil || m == nil {
		return nil
	}
	return &rooms.Federation{OriginDomain: m.OriginDomain, OriginID: id.Format(m.OriginRoomID)}
}

func roomFederations(ctx context.Context, repo Repository, roomIDs []int64) map[int64]*rooms.Federation {
	ms, err := repo.GetRoomMappings(ctx, roomIDs)
	if err != nil {
		return nil
	}
	out := make(map[int64]*rooms.Federation, len(ms))
	for rid, m := range ms {
		out[rid] = &rooms.Federation{OriginDomain: m.OriginDomain, OriginID: id.Format(m.OriginRoomID)}
	}
	return out
}

// spaceFederation is a space's global identity when another instance hosts it.
func spaceFederation(ctx context.Context, repo Repository, spaceID int64, isLocal func(string) bool) *spaces.SpaceFederation {
	m, err := repo.GetSpaceMapping(ctx, spaceID)
	if err != nil || m == nil || isLocal(m.OriginDomain) {
		return nil
	}
	return &spaces.SpaceFederation{OriginDomain: m.OriginDomain, OriginID: id.Format(m.OriginSpaceID)}
}

func (s *Service) RoomFederations(ctx context.Context, roomIDs []int64) map[int64]*rooms.Federation {
	return roomFederations(ctx, s.repo, roomIDs)
}

func (s *Service) SpaceFederation(ctx context.Context, spaceID int64) *spaces.SpaceFederation {
	return spaceFederation(ctx, s.repo, spaceID, s.IsLocalServer)
}

// ---- relay targets --------------------------------------------------------------------

type ctxKey int

const (
	ctxKeyExcludedPeer ctxKey = iota
	ctxKeyRelayCapture
)

// WithExcludedPeer marks the instance whose request is being served, so the relays the
// request causes skip it: it applies the reply itself, and a copy would race it.
func WithExcludedPeer(ctx context.Context, domain string) context.Context {
	return context.WithValue(ctx, ctxKeyExcludedPeer, domain)
}

func excludedPeer(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyExcludedPeer).(string)
	return v
}

// withoutExcludedPeer lifts WithExcludedPeer for a relay the reply to that instance does not
// carry. A kick asked for by a mirror reaches voice through the member-removed hook, on the
// same context, and nothing in the answer says the member left their call.
func withoutExcludedPeer(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyExcludedPeer, "")
}

// sideEffectRelay is the context for a relay no reply carries, a system message for one. A
// request that collects its relays hands this one back with the rest; any other reply is the
// primary effect alone, so the excluded instance gets the relay like everyone else.
func sideEffectRelay(ctx context.Context) context.Context {
	if c, _ := ctx.Value(ctxKeyRelayCapture).(*relayCapture); c != nil {
		return ctx
	}
	return withoutExcludedPeer(ctx)
}

// RelayEvent is one relay as it would have gone out: the request a peer would have
// received. The origin hands these back in the reply to a request that caused them, so
// the asking instance applies exactly what every other mirror gets.
type RelayEvent struct {
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body"`
}

type relayCapture struct {
	mu     sync.Mutex
	events []RelayEvent
}

func (c *relayCapture) add(method, path string, body any) {
	raw, err := json.Marshal(body)
	if err != nil {
		return
	}
	c.mu.Lock()
	c.events = append(c.events, RelayEvent{Method: method, Path: path, Body: raw})
	c.mu.Unlock()
}

func (c *relayCapture) take() []RelayEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.events
	c.events = nil
	if out == nil {
		out = []RelayEvent{}
	}
	return out
}

// WithRelayCapture is WithExcludedPeer where the relays meant for the excluded instance
// are collected instead of dropped, to be returned in the reply.
func WithRelayCapture(ctx context.Context, domain string) (context.Context, *relayCapture) {
	c := &relayCapture{}
	ctx = context.WithValue(WithExcludedPeer(ctx, domain), ctxKeyRelayCapture, c)
	return ctx, c
}

// fanOut relays one request to every listed instance but the excluded one (whose copy is
// captured when the request asked for that).
func (s *Service) fanOut(ctx context.Context, domains map[string]struct{}, method, path string, body any) {
	skip := excludedPeer(ctx)
	for domain := range domains {
		if domain == skip {
			if c, _ := ctx.Value(ctxKeyRelayCapture).(*relayCapture); c != nil {
				c.add(method, path, body)
			}
			continue
		}
		if !s.fcfg.IsAllowedPeer(domain) {
			continue
		}
		s.send(domain, method, path, body)
	}
}

// spacePeers is the set of instances mirroring a space: on the origin every mirror, on a
// mirror the other mirrors as the origin reported them (its own self excluded).
func (s *Service) spacePeers(ctx context.Context, spaceID int64) map[string]struct{} {
	list, err := s.repo.ListSpacePeers(ctx, spaceID)
	if err != nil {
		logger.Err("federation", err, map[string]any{"space_id": spaceID})
		return nil
	}
	out := make(map[string]struct{}, len(list))
	for _, d := range list {
		if !s.IsLocalServer(d) {
			out[d] = struct{}{}
		}
	}
	return out
}

// channelPeers is spacePeers narrowed to the instances that have a member who can view the
// room: what is said in a private room goes nowhere it cannot be read. A peer that gains a
// viewer later loses nothing, since history is read from the origin. It fails closed: when
// the viewers cannot be read, a relay goes to nobody rather than to everybody.
func (s *Service) channelPeers(ctx context.Context, spaceID, roomID int64) map[string]struct{} {
	peers := s.spacePeers(ctx, spaceID)
	if len(peers) == 0 {
		return peers
	}
	viewers, everyone := s.spaceSvc.ViewersOf(ctx, spaceID, roomID)
	if everyone {
		return peers
	}
	if len(viewers) == 0 {
		logger.Warn("federation", "no viewers read for room %d of space %d: not relaying it", roomID, spaceID)
		return nil
	}
	users, err := s.users.GetByIDs(ctx, viewers)
	if err != nil {
		logger.Err("federation", err, map[string]any{"space_id": spaceID, "room_id": roomID})
		return nil
	}
	out := make(map[string]struct{}, len(peers))
	for _, u := range users {
		if u == nil || !u.IsRemote() {
			continue
		}
		if _, ok := peers[u.HomeDomain]; ok {
			out[u.HomeDomain] = struct{}{}
		}
	}
	return out
}

// spaceDomains is every other instance in a space: its origin (when that is not this
// instance) and its mirrors.
func (s *Service) spaceDomains(ctx context.Context, spaceID int64) map[string]struct{} {
	m, err := s.repo.GetSpaceMapping(ctx, spaceID)
	if err != nil || m == nil {
		return nil // a space nobody else has joined: nothing federates yet
	}
	out := s.spacePeers(ctx, spaceID)
	if out == nil {
		out = map[string]struct{}{}
	}
	if !s.IsLocalServer(m.OriginDomain) {
		out[m.OriginDomain] = struct{}{}
	}
	return out
}

// relayTargets resolves who must hear about something that happened in a room: for a PM
// or group, the home instances of its remote participants; for a channel of a space
// hosted here, the instances that have someone who can view it; for a channel of a space
// hosted elsewhere, nobody - writes there go to the origin, which tells everyone - except
// that origin is returned for the few things a mirror sends on its own (typing).
func (s *Service) relayTargets(ctx context.Context, roomID int64, participants []int64) (targets map[string]struct{}, origin string) {
	return s.roomTargets(ctx, roomID, participants, s.channelPeers)
}

// holderTargets is relayTargets for what must reach every instance that may hold a copy,
// whether or not it can still view the room: a mirror that stored a message while it had a
// viewer has to drop it, and a delete carries no content.
func (s *Service) holderTargets(ctx context.Context, roomID int64, participants []int64) map[string]struct{} {
	targets, _ := s.roomTargets(ctx, roomID, participants, func(ctx context.Context, spaceID, _ int64) map[string]struct{} {
		return s.spacePeers(ctx, spaceID)
	})
	return targets
}

func (s *Service) roomTargets(ctx context.Context, roomID int64, participants []int64, hosted func(ctx context.Context, spaceID, roomID int64) map[string]struct{}) (targets map[string]struct{}, origin string) {
	room, err := s.roomRepo.GetByID(ctx, roomID)
	if err != nil || room == nil || room.SpaceID == nil {
		byDomain, _, err := s.remotePeers(ctx, participants)
		if err != nil {
			return nil, ""
		}
		targets = make(map[string]struct{}, len(byDomain))
		for d := range byDomain {
			targets[d] = struct{}{}
		}
		return targets, ""
	}
	m, err := s.repo.GetSpaceMapping(ctx, *room.SpaceID)
	if err != nil || m == nil {
		return nil, "" // a space nobody else has joined: nothing federates yet
	}
	if !s.IsLocalServer(m.OriginDomain) {
		return nil, m.OriginDomain
	}
	return hosted(ctx, *room.SpaceID, roomID), ""
}

// spaceDomainsForUser is every instance that shares a space with the user: the mirrors
// of spaces hosted here that they are in, and the origin and other mirrors of spaces
// they mirror (the origin tells each mirror who else is in the space, so a user's home
// instance reaches all of them directly - nobody relays another instance's presence).
func (s *Service) spaceDomainsForUser(ctx context.Context, u *auth.User) map[string]struct{} {
	out := map[string]struct{}{}
	for _, spaceID := range u.Spaces {
		for d := range s.spaceDomains(ctx, spaceID) {
			out[d] = struct{}{}
		}
	}
	return out
}

// ---- identity -------------------------------------------------------------------------

func (s *Service) Enabled() bool  { return s.fcfg.Enabled }
func (s *Service) Domain() string { return s.fcfg.Domain }

// When the client API moves to a parent domain, keep signed requests on
// the identity host. Discovery does not grant authority over a parent.
// Development proxies may be pinned to the exact configured API address.
func advertisedFederationURL(cfg config.FederationConfig) string {
	base := cfg.PublicURL
	if !cfg.AllowInsecure {
		host, _, _ := strings.Cut(cfg.Domain, ":")
		u, err := url.Parse(base)
		if err == nil && u.Scheme == "https" && strings.HasSuffix(host, "."+strings.ToLower(u.Hostname())) {
			u.Host = cfg.Domain
			base = u.String()
		}
	}
	return base + BasePath
}

// Info is this instance's /.well-known/strafe document.
func (s *Service) Info() *InstanceInfo {
	return &InstanceInfo{
		Domain:        s.fcfg.Domain,
		Version:       1,
		APIURL:        s.fcfg.PublicURL,
		GatewayURL:    s.fcfg.GatewayURL,
		FederationURL: advertisedFederationURL(s.fcfg),
		KeyID:         s.signer.KeyID,
		PublicKey:     s.signer.PublicKeyBase64(),
		Software:      SoftwareInfo{Name: "strafe-equinox", Version: s.cfg.App.Version},
	}
}

// IsLocalServer: the server part of @id:server names this instance (or the pre-federation
// synthetic name, or nothing at all).
func (s *Service) IsLocalServer(server string) bool {
	server = strings.ToLower(strings.TrimSpace(server))
	return server == "" || server == s.fcfg.Domain || server == LegacyServer
}

func (s *Service) LocalFID(userID int64) string {
	return FormatFID(userID, s.fcfg.Domain)
}

// FIDOf is a user's federated id: their home instance's id for them at their home domain.
func (s *Service) FIDOf(u *auth.User) string {
	if u.IsRemote() {
		return FormatFID(*u.RemoteID, u.HomeDomain)
	}
	return s.LocalFID(u.ID)
}

// ResolveLocalID maps a federated id to the local row that represents it.
func (s *Service) ResolveLocalID(ctx context.Context, fid string) (int64, error) {
	originID, domain, err := ParseFID(fid)
	if err != nil {
		return 0, err
	}
	if s.IsLocalServer(domain) {
		return originID, nil
	}
	u, err := s.users.GetByRemote(ctx, domain, originID)
	if err != nil {
		return 0, err
	}
	if u == nil {
		return 0, ErrRemoteUserNotFound
	}
	return u.ID, nil
}

func (s *Service) ProfileOf(u *auth.User) Profile {
	if u.IsDeleted() {
		// A tombstoned shadow: the identity stays, nothing else does.
		return Profile{FID: s.FIDOf(u), Deleted: true}
	}
	return Profile{
		FID:         s.FIDOf(u),
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Avatar:      u.Avatar,
		Banner:      u.Banner,
		Bio:         u.Bio,
		AboutMe:     u.AboutMe,
		Pronouns:    u.Pronouns,
		Bot:         u.Bot,
	}
}

func (s *Service) RoomFederation(ctx context.Context, roomID int64) *rooms.Federation {
	return roomFederation(ctx, s.repo, roomID)
}

// ResolveHandle turns "name@domain" into a local user row: the local user for this
// instance's own domain (or no domain), or an up-to-date shadow row fetched from the
// remote instance.
func (s *Service) ResolveHandle(ctx context.Context, raw string) (*auth.User, error) {
	h, err := ParseHandle(raw)
	if err != nil {
		return nil, err
	}
	if h.Domain == "" || h.Domain == s.fcfg.Domain {
		u, err := s.users.GetByUsername(ctx, h.Username)
		if err != nil {
			return nil, err
		}
		if u == nil {
			return nil, ErrRemoteUserNotFound
		}
		return u, nil
	}
	if !s.fcfg.IsAllowedPeer(h.Domain) {
		return nil, ErrPeerNotAllowed
	}
	var p Profile
	q := url.Values{}
	q.Set("username", h.Username)
	if _, err := s.client.Do(ctx, h.Domain, http.MethodGet, "/users/lookup?"+q.Encode(), nil, &p); err != nil {
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			return nil, ErrRemoteUserNotFound
		}
		return nil, err
	}
	return s.EnsureShadow(ctx, h.Domain, p)
}

// clampProfile applies the same field limits a local profile has to one a peer sent, so
// a remote instance cannot store megabytes in our users table, and drops avatar/banner
// values that are not http(s) URLs (every client renders them as <img src>).
func clampProfile(p Profile) Profile {
	clamp := func(s string, max int) string {
		if r := []rune(strings.TrimSpace(s)); len(r) > max {
			return string(r[:max])
		}
		return strings.TrimSpace(s)
	}
	httpOnly := func(u string) string {
		u = strings.TrimSpace(u)
		if len(u) > 256 || (!strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://")) {
			return ""
		}
		return u
	}
	p.Username = clamp(p.Username, 32)
	p.DisplayName = clamp(p.DisplayName, 32)
	p.Bio = clamp(p.Bio, auth.MaxBioRunes)
	p.AboutMe = clamp(p.AboutMe, 190)
	p.Pronouns = clamp(p.Pronouns, 40) // users.maxPronouns
	p.Avatar = httpOnly(p.Avatar)
	p.Banner = httpOnly(p.Banner)
	return p
}

// EnsureShadow creates or refreshes the local shadow row for a remote user. The profile's
// FID must be at `domain` - a peer can only vouch for its own users.
func (s *Service) EnsureShadow(ctx context.Context, domain string, p Profile) (*auth.User, error) {
	p = clampProfile(p)
	originID, fidDomain, err := ParseFID(p.FID)
	if err != nil {
		return nil, err
	}
	if fidDomain != domain {
		return nil, fmt.Errorf("federation: profile %s is not a %s user", p.FID, domain)
	}
	if fidDomain == s.fcfg.Domain {
		u, err := s.users.GetByID(ctx, originID)
		if err != nil {
			return nil, err
		}
		if u == nil {
			return nil, ErrRemoteUserNotFound
		}
		return u, nil
	}
	existing, err := s.users.GetByRemote(ctx, domain, originID)
	if err != nil {
		return nil, err
	}
	if existing.IsDeleted() {
		// A tombstone is never resurrected or renamed: the account's home deleted it, and a
		// new account there has a new id (so a new shadow).
		return existing, nil
	}
	if p.Deleted {
		// The account's own home says it is gone (only its home reaches here: the FID is at
		// domain, the instance vouching).
		return s.tombstoneFor(ctx, domain, originID, existing)
	}
	if existing != nil && existing.Bot != p.Bot {
		p.Bot, err = s.settledBotFlag(ctx, existing, p.Bot)
		if err != nil {
			return nil, err
		}
	}
	u := existing
	if u == nil {
		rid := originID
		u = &auth.User{ID: id.Next(), HomeDomain: domain, RemoteID: &rid, CreatedAt: time.Now().UTC()}
	} else if u.Username == p.Username && u.DisplayName == p.DisplayName &&
		u.Avatar == p.Avatar && u.Banner == p.Banner && u.Bio == p.Bio && u.AboutMe == p.AboutMe &&
		u.Pronouns == p.Pronouns && u.Bot == p.Bot {
		return u, nil
	}
	u.Username = p.Username
	u.DisplayName = p.DisplayName
	u.Avatar = p.Avatar
	u.Banner = p.Banner
	u.Bio = p.Bio
	u.AboutMe = p.AboutMe
	u.Pronouns = p.Pronouns
	u.Bot = p.Bot
	if u.DisplayName == "" {
		u.DisplayName = u.Username
	}
	if err := s.users.UpsertShadow(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// settledBotFlag is whether a shadow whose home now says otherwise is a bot. An account never
// changes kind (a bot is created as one), and PMs with a bot are plaintext, so a home that
// turned one of its people into a "bot" would open conversations held end-to-end encrypted.
// A bot stays a bot; an account first seen without the flag (a peer that did not send it)
// may still gain it, but not once anyone here has a PM or group with them.
func (s *Service) settledBotFlag(ctx context.Context, u *auth.User, claimed bool) (bool, error) {
	if !claimed {
		return true, nil
	}
	rows, err := s.roomRepo.ListByUser(ctx, u.ID)
	if err != nil {
		return false, err
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.RoomID)
	}
	list, err := s.roomRepo.GetByIDs(ctx, ids)
	if err != nil {
		return false, err
	}
	// The rows also cover space rooms they have written in, which prove nothing.
	if slices.ContainsFunc(list, func(r *rooms.Room) bool { return r != nil && r.SpaceID == nil }) {
		logger.Warn("federation", "%s says %s is a bot; people here have PMs with that account, so it stays a person", u.HomeDomain, s.FIDOf(u))
		return false, nil
	}
	return true, nil
}

// resolveProfile turns a profile in an inbound payload into a local row. Profiles the
// requesting instance vouches for (its own users) are trusted as-is; a third instance's
// user is fetched from their home so one peer can't spoof another's profile.
func (s *Service) resolveProfile(ctx context.Context, p Profile, requester string) (*auth.User, error) {
	originID, domain, err := ParseFID(p.FID)
	if err != nil {
		return nil, err
	}
	if s.IsLocalServer(domain) {
		u, err := s.users.GetByID(ctx, originID)
		if err != nil {
			return nil, err
		}
		if u == nil || u.IsRemote() {
			return nil, ErrRemoteUserNotFound
		}
		return u, nil
	}
	if domain == requester {
		return s.EnsureShadow(ctx, domain, p)
	}
	if existing, err := s.users.GetByRemote(ctx, domain, originID); err == nil && existing != nil {
		return existing, nil
	}
	if !s.fcfg.IsAllowedPeer(domain) {
		return nil, ErrPeerNotAllowed
	}
	var fetched Profile
	if _, err := s.client.Do(ctx, domain, http.MethodGet, "/users/"+id.Format(originID), nil, &fetched); err != nil {
		return nil, err
	}
	return s.EnsureShadow(ctx, domain, fetched)
}

// ---- outbound relays ------------------------------------------------------------------

// shadowByFID is the local row for a federated id: the user themselves when local, their
// shadow when one exists, else the profile is fetched from their home instance and a
// shadow created - so a reference to a user nobody here has met yet still resolves.
func (s *Service) shadowByFID(ctx context.Context, fid string) (*auth.User, error) {
	originID, domain, err := ParseFID(fid)
	if err != nil {
		return nil, err
	}
	if s.IsLocalServer(domain) {
		u, err := s.users.GetByID(ctx, originID)
		if err != nil {
			return nil, err
		}
		if u == nil || u.IsRemote() {
			return nil, ErrRemoteUserNotFound
		}
		return u, nil
	}
	if u, err := s.users.GetByRemote(ctx, domain, originID); err != nil {
		return nil, err
	} else if u != nil {
		return u, nil
	}
	if !s.fcfg.IsAllowedPeer(domain) {
		return nil, ErrPeerNotAllowed
	}
	var fetched Profile
	if _, err := s.client.Do(ctx, domain, http.MethodGet, "/users/"+id.Format(originID), nil, &fetched); err != nil {
		return nil, err
	}
	return s.EnsureShadow(ctx, domain, fetched)
}

// remotePeers groups a room's participants by home instance (local users excluded).
func (s *Service) remotePeers(ctx context.Context, participantIDs []int64) (map[string][]*auth.User, []*auth.User, error) {
	if len(participantIDs) == 0 {
		return nil, nil, nil
	}
	list, err := s.users.GetByIDs(ctx, participantIDs)
	if err != nil {
		return nil, nil, err
	}
	byDomain := map[string][]*auth.User{}
	var all []*auth.User
	for _, u := range list {
		if u == nil {
			continue
		}
		all = append(all, u)
		if u.IsRemote() && s.fcfg.IsAllowedPeer(u.HomeDomain) {
			byDomain[u.HomeDomain] = append(byDomain[u.HomeDomain], u)
		}
	}
	return byDomain, all, nil
}

// roomRef returns the room's global identity, registering the room as origin-local when
// it's federating for the first time.
func (s *Service) roomRef(ctx context.Context, roomID int64) (RoomRef, error) {
	m, err := s.repo.GetRoomMapping(ctx, roomID)
	if err != nil {
		return RoomRef{}, err
	}
	if m == nil {
		m = &RoomMapping{RoomID: roomID, OriginDomain: s.fcfg.Domain, OriginRoomID: roomID}
		if err := s.repo.PutRoomMapping(ctx, m); err != nil {
			return RoomRef{}, err
		}
	}
	return RoomRef{OriginDomain: m.OriginDomain, OriginRoomID: id.Format(m.OriginRoomID)}, nil
}

func (s *Service) messageRef(ctx context.Context, roomID, msgID int64) MessageRef {
	if m, err := s.repo.GetMessageMapping(ctx, roomID, msgID); err == nil && m != nil {
		return MessageRef{OriginDomain: m.OriginDomain, OriginMessageID: id.Format(m.OriginMessageID)}
	}
	return MessageRef{OriginDomain: s.fcfg.Domain, OriginMessageID: id.Format(msgID)}
}

// enqueue runs job on the peer's in-memory worker (ephemeral relays; see send in
// outbox.go). Jobs to one peer run in order, one at a time.
func (s *Service) enqueue(domain string, job func()) {
	s.outMu.Lock()
	q, ok := s.outQueues[domain]
	if !ok {
		q = make(chan func(), outboxDepth)
		s.outQueues[domain] = q
		// safego: this runs outside any request, so nothing else would catch a panic - and
		// a peer sending back something unexpected must not take the whole API down. One
		// panicking job must not kill the peer's worker either, hence the per-job recover.
		safego.Go("federation", func() {
			for job := range q {
				runRelay(domain, job)
			}
		})
	}
	s.outMu.Unlock()
	select {
	case q <- job:
	default:
		logger.Warn("federation", "outbox for %s is full, dropping a relay", domain)
	}
}

func runRelay(domain string, job func()) {
	defer func() {
		if r := recover(); r != nil {
			logger.Err("federation", fmt.Errorf("relay panic: %v", r), map[string]any{"peer": domain})
		}
	}()
	job()
}

// meetPeer records a peer that is being given a profile, if it is not on record yet. A peer
// that only ever asks (a handle looked up, an author met through a third instance) is sent no
// relay, so nothing else would remember that it holds a shadow, and AfterAccountDeleted would
// not tell it.
func (s *Service) meetPeer(ctx context.Context, domain string) {
	if s.repo == nil || domain == "" {
		return
	}
	if p, err := s.repo.GetPeer(ctx, domain); err == nil && p != nil {
		return
	}
	s.touchPeer(ctx, domain)
}

func (s *Service) touchPeer(ctx context.Context, domain string) {
	if s.discovery == nil || s.repo == nil {
		return
	}
	info, err := s.discovery.Lookup(ctx, domain, false)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	p, _ := s.repo.GetPeer(ctx, domain)
	if p == nil {
		p = &Peer{Domain: domain, FirstSeen: now}
	}
	p.KeyID = info.KeyID
	p.PublicKey = info.PublicKey
	p.FederationURL = info.FederationURL
	p.APIURL = info.APIURL
	p.LastSeen = now
	_ = s.repo.UpsertPeer(ctx, p)
}

func (s *Service) profiles(list []*auth.User, only map[int64]struct{}) []Profile {
	out := make([]Profile, 0, len(list))
	for _, u := range list {
		if only != nil {
			if _, ok := only[u.ID]; !ok {
				continue
			}
		}
		out = append(out, s.ProfileOf(u))
	}
	return out
}

func idSet(ids []int64) map[int64]struct{} {
	m := make(map[int64]struct{}, len(ids))
	for _, v := range ids {
		m[v] = struct{}{}
	}
	return m
}

func (s *Service) AfterRoomCreated(ctx context.Context, rwp *rooms.RoomWithParticipants) {
	byDomain, all, err := s.remotePeers(ctx, rwp.ParticipantIDs)
	if err != nil || len(byDomain) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, rwp.ID)
	if err != nil {
		logger.Err("federation", err, map[string]any{"room_id": rwp.ID})
		return
	}
	body := RoomAnnounce{
		Room:         ref,
		Type:         rwp.Type,
		Name:         rwp.Name,
		E2EEEnabled:  rwp.E2EEOn(),
		Participants: s.profiles(all, nil),
	}
	for _, u := range all {
		if u.ID == rwp.CreatorID {
			body.Creator = s.FIDOf(u)
		}
	}
	for domain := range byDomain {
		s.send(domain, http.MethodPost, "/rooms", body)
	}
}

func (s *Service) AfterParticipantsChanged(ctx context.Context, rwp *rooms.RoomWithParticipants, removed []int64) {
	ids := append(append([]int64{}, rwp.ParticipantIDs...), removed...)
	byDomain, all, err := s.remotePeers(ctx, ids)
	if err != nil || len(byDomain) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, rwp.ID)
	if err != nil {
		return
	}
	current := idSet(rwp.ParticipantIDs)
	body := ParticipantsUpdate{Room: ref, Participants: s.profiles(all, current)}
	removedSet := idSet(removed)
	for _, u := range all {
		if _, ok := removedSet[u.ID]; ok {
			body.Removed = append(body.Removed, s.FIDOf(u))
		}
	}
	for domain := range byDomain {
		s.send(domain, http.MethodPut, "/rooms/participants", body)
	}
	s.clearFormerPMPresence(ctx, &rwp.Room, ids, rwp.ParticipantIDs)
}

func (s *Service) AfterRoomUpdated(ctx context.Context, rwp *rooms.RoomWithParticipants) {
	byDomain, _, err := s.remotePeers(ctx, rwp.ParticipantIDs)
	if err != nil || len(byDomain) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, rwp.ID)
	if err != nil {
		return
	}
	name := rwp.Name
	e2ee := rwp.E2EEOn()
	body := RoomPatch{Room: ref, Name: &name, E2EEEnabled: &e2ee}
	for domain := range byDomain {
		s.send(domain, http.MethodPatch, "/rooms", body)
	}
}

func (s *Service) AfterTyping(ctx context.Context, roomID, userID int64) {
	m, err := s.repo.GetRoomMapping(ctx, roomID)
	if err != nil || m == nil {
		return // never federated: nothing to tell anyone
	}
	ids, err := s.roomRepo.GetParticipants(ctx, roomID)
	if err != nil {
		return
	}
	targets, origin := s.relayTargets(ctx, roomID, ids)
	if origin != "" {
		// A channel of a space hosted elsewhere: the origin passes it on to the others.
		targets = map[string]struct{}{origin: {}}
	}
	if len(targets) == 0 {
		return
	}
	body := TypingEvent{Room: RoomRef{OriginDomain: m.OriginDomain, OriginRoomID: id.Format(m.OriginRoomID)}, User: s.LocalFID(userID)}
	s.fanOut(ctx, targets, http.MethodPost, "/rooms/typing", body)
}

// messageEvent is the wire form of a stored message (relays, and the origin's answers to
// a mirror's writes and history reads). Reactions are attached when given.
func (s *Service) messageEvent(ctx context.Context, ref RoomRef, m *messages.Message, reactions []messages.ReactionSummary) MessageEvent {
	var embeds []messages.Embed
	if m.Ciphertext == "" {
		embeds = m.Embeds()
	}
	components := m.Components()
	ev := MessageEvent{
		Room:            ref,
		Message:         s.messageRef(ctx, m.RoomID, m.ID),
		Ciphertext:      m.Ciphertext,
		Plaintext:       s.textToWire(ctx, m.Plaintext),
		Emojis:          s.emojiRefs(ctx, withEmbedText(m.Plaintext, embeds), messages.ComponentEmojis(components)...),
		MentionEveryone: m.MentionEveryone,
		Attachments:     m.Attachments(),
		Embeds:          s.embedsToWire(ctx, embeds),
		SystemType:      m.SystemType,
		SystemPayload:   s.systemPayloadToWire(ctx, m.SystemPayload),
		CreatedAt:       m.CreatedAt,
		UpdatedAt:       m.UpdatedAt,
		Reactions:       reactions,
		PinnedAt:        m.PinnedAt,
		Flags:           messages.CleanFlags(m.Flags),
		Reference:       s.referenceToWire(ctx, m.Reference()),
		Snapshot:        s.snapshotToWire(ctx, m.Snapshot()),
		Interaction:     s.interactionWire(ctx, m.Interaction()),
		Components:      components,
	}
	if m.SenderDeviceID != 0 {
		ev.SenderDeviceID = id.Format(m.SenderDeviceID)
	}
	if q := m.Masquerade(); q != nil && m.WebhookID != nil {
		ev.Masquerade = &MasqueradeWire{Kind: q.Kind, Name: q.Name, Avatar: q.Avatar, Colour: q.Colour}
		if m.IsWebhookMessage() {
			ev.Webhook = &WebhookRef{ID: id.Format(*m.WebhookID), Name: q.WebhookName}
		} else if q.Kind == messages.MasqueradeBridge {
			ev.Masquerade.Bridge = &BridgeWire{ID: q.Bridge, Name: q.WebhookName, Platform: q.Platform, PlatformName: q.PlatformName,
				PuppetID: q.Puppet, ExternalBot: q.ExternalBot, ProfileURL: q.ProfileURL}
		}
	}
	if m.SenderID != 0 && !m.IsWebhookMessage() {
		sender, err := s.users.GetByID(ctx, m.SenderID)
		switch {
		case sender != nil:
			p := s.ProfileOf(sender)
			ev.Sender = &p
		case err == nil:
			// No row: a local account an administrator deleted (a shadow is a row too, so a
			// missing one is always ours). The message stays; say whose it was and that the
			// account is gone, so a mirror keeps it in history instead of dropping it.
			ev.Sender = &Profile{FID: s.LocalFID(m.SenderID), Deleted: true}
		}
	}
	if m.ReplyToID != nil {
		r := s.messageRef(ctx, m.RoomID, *m.ReplyToID)
		ev.ReplyTo = &r
	}
	ev.Mentions = s.mentionsToWire(ctx, m.Mentions)
	ev.MentionRoles = formatIDs(m.MentionRoles)
	if m.PinnedBy != 0 {
		if u, _ := s.users.GetByID(ctx, m.PinnedBy); u != nil {
			ev.PinnedBy = s.FIDOf(u)
		}
	}
	return ev
}

func (s *Service) AfterMessageCreated(ctx context.Context, roomID int64, participants []int64, m *messages.Message) {
	targets, _ := s.relayTargets(ctx, roomID, participants)
	if len(targets) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, roomID)
	if err != nil {
		return
	}
	if m.RoomID == 0 {
		m.RoomID = roomID
	}
	if m.SystemType != "" {
		// A notice is never part of the answer to the request that caused it: without this,
		// the instance whose member pinned or joined is the one that misses "X pinned a message".
		ctx = sideEffectRelay(ctx)
	}
	s.fanOut(ctx, targets, http.MethodPost, "/rooms/messages", s.messageEvent(ctx, ref, m, nil))
}

// mentionsToWire names mentioned users by FID; never nil, which an edit takes as "not said".
func (s *Service) mentionsToWire(ctx context.Context, ids []int64) []string {
	out := []string{}
	if len(ids) == 0 {
		return out
	}
	users, err := s.users.GetByIDs(ctx, ids)
	if err != nil {
		return out
	}
	for _, u := range users {
		if u != nil {
			out = append(out, s.FIDOf(u))
		}
	}
	return out
}

// mentionsFromWire is mentionsToWire read back, as far as a message may name people.
func (s *Service) mentionsFromWire(ctx context.Context, fids []string) []int64 {
	var out []int64
	for _, fid := range fids {
		if len(out) >= messages.MaxMentionsPerMessage {
			break
		}
		if uid, err := s.ResolveLocalID(ctx, fid); err == nil {
			out = append(out, uid)
		}
	}
	return out
}

func formatIDs(ids []int64) []string {
	var out []string
	for _, rid := range ids {
		out = append(out, id.Format(rid))
	}
	return out
}

func roleIDsFromWire(raw []string) []int64 {
	var out []int64
	for _, v := range raw {
		if len(out) >= messages.MaxMentionsPerMessage {
			break
		}
		if rid, err := id.Parse(v); err == nil {
			out = append(out, rid)
		}
	}
	return out
}

func (s *Service) AfterMessageEdited(ctx context.Context, roomID int64, participants []int64, m *messages.Message) {
	targets, _ := s.relayTargets(ctx, roomID, participants)
	if len(targets) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, roomID)
	if err != nil {
		return
	}
	flags := messages.CleanFlags(m.Flags)
	body := MessageEdit{Room: ref, Message: s.messageRef(ctx, roomID, m.ID), Ciphertext: m.Ciphertext, Plaintext: s.textToWire(ctx, m.Plaintext), Flags: &flags}
	mentions := s.mentionsToWire(ctx, m.Mentions)
	body.Mentions, body.MentionRoles, body.MentionEveryone = &mentions, formatIDs(m.MentionRoles), m.MentionEveryone
	var embeds []messages.Embed
	if m.Ciphertext == "" {
		// The whole new list, [] when there is none, so a peer drops what its copy had.
		embeds = m.Embeds()
		wire := s.embedsToWire(ctx, embeds)
		if wire == nil {
			wire = []messages.Embed{}
		}
		body.Embeds = &wire
		components := append([]messages.Component{}, m.Components()...)
		body.Components = &components
	}
	body.Emojis = s.emojiRefs(ctx, withEmbedText(m.Plaintext, embeds), messages.ComponentEmojis(m.Components())...)
	s.fanOut(ctx, targets, http.MethodPatch, "/rooms/messages", body)
}

func (s *Service) AfterMessageDeleted(ctx context.Context, roomID int64, participants []int64, msgID int64) {
	targets := s.holderTargets(ctx, roomID, participants)
	if len(targets) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, roomID)
	if err != nil {
		return
	}
	body := MessageDelete{Room: ref, Message: s.messageRef(ctx, roomID, msgID)}
	s.fanOut(ctx, targets, http.MethodPost, "/rooms/messages/delete", body)
}

// AfterProfileUpdated tells every instance that holds a shadow of this user (any peer
// sharing a room or a space with them, or the home of a remote friend) about the new
// profile.
func (s *Service) AfterProfileUpdated(ctx context.Context, u *auth.User) {
	if u == nil || u.IsRemote() {
		return
	}
	domains := s.profileAudience(ctx, u)
	if len(domains) == 0 {
		return
	}
	s.fanOut(ctx, domains, http.MethodPost, "/users/update", ProfileUpdate{User: s.ProfileOf(u)})
}

// profileAudience is every instance that may hold a shadow of the local user u: the homes
// of everyone sharing a PM or group with them, the homes of their remote friends and every
// instance sharing a space with them.
func (s *Service) profileAudience(ctx context.Context, u *auth.User) map[string]struct{} {
	domains := map[string]struct{}{}
	rows, err := s.roomRepo.ListByUser(ctx, u.ID)
	if err != nil {
		rows = nil
	}
	for _, row := range rows {
		ids, err := s.roomRepo.GetParticipants(ctx, row.RoomID)
		if err != nil {
			continue
		}
		byDomain, _, err := s.remotePeers(ctx, ids)
		if err != nil {
			continue
		}
		for d := range byDomain {
			domains[d] = struct{}{}
		}
	}
	if byDomain, _, err := s.remotePeers(ctx, u.Relationships); err == nil {
		for d := range byDomain {
			domains[d] = struct{}{}
		}
	}
	for d := range s.spaceDomainsForUser(ctx, u) {
		domains[d] = struct{}{}
	}
	return domains
}

// ---- relationships (relationships.Federator) ------------------------------------------

// relayRelationship tells target's home instance what actor, one of our users, did.
func (s *Service) relayRelationship(action string, actor, target *auth.User) {
	if actor == nil || target == nil || actor.IsRemote() || !target.IsRemote() || !s.fcfg.IsAllowedPeer(target.HomeDomain) {
		return
	}
	body := RelationshipEvent{Action: action, Actor: s.ProfileOf(actor), Target: s.FIDOf(target)}
	s.send(target.HomeDomain, http.MethodPost, "/relationships", body)
	if action == "accept" || action == "remove" {
		// Introduce a new friend immediately, or clear activity at a lost recipient.
		s.sendPresence(actor, target.HomeDomain)
	}
}

// ---- reactions (messages.Federator) ---------------------------------------------------

func (s *Service) relayReaction(ctx context.Context, path string, roomID int64, participants []int64, msgID, userID int64, emoji string) {
	targets, _ := s.relayTargets(ctx, roomID, participants)
	if len(targets) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, roomID)
	if err != nil {
		return
	}
	// In a space the reactor may be a member from a third instance; name them by their
	// own identity so every mirror resolves the same shadow.
	user := s.LocalFID(userID)
	if u, _ := s.users.GetByID(ctx, userID); u != nil {
		user = s.FIDOf(u)
	}
	body := ReactionEvent{Room: ref, Message: s.messageRef(ctx, roomID, msgID), User: user, Emoji: emoji, EmojiRef: s.emojiRefFor(ctx, emoji)}
	s.fanOut(ctx, targets, http.MethodPost, path, body)
}

func (s *Service) AfterReactionAdded(ctx context.Context, roomID int64, participants []int64, msgID, userID int64, emoji string) {
	s.relayReaction(ctx, "/rooms/reactions", roomID, participants, msgID, userID, emoji)
}

func (s *Service) AfterReactionRemoved(ctx context.Context, roomID int64, participants []int64, msgID, userID int64, emoji string) {
	s.relayReaction(ctx, "/rooms/reactions/delete", roomID, participants, msgID, userID, emoji)
}

// AfterPuppetReaction relays a bridged person's reaction (or its withdrawal) to the mirrors of
// a channel hosted here, naming the puppet instead of a user. Bridges live on a space's origin,
// so nothing else ever relays one.
func (s *Service) AfterPuppetReaction(ctx context.Context, roomID int64, participants []int64, msgID int64, p messages.PuppetRef, emoji string, remove bool) {
	targets, _ := s.relayTargets(ctx, roomID, participants)
	if len(targets) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, roomID)
	if err != nil {
		return
	}
	path := "/rooms/reactions"
	if remove {
		path = "/rooms/reactions/delete"
	}
	body := ReactionEvent{Room: ref, Message: s.messageRef(ctx, roomID, msgID), Emoji: emoji, EmojiRef: s.emojiRefFor(ctx, emoji),
		Puppet: &PuppetWire{BridgeID: id.Format(p.BridgeID), PuppetID: id.Format(p.PuppetID), Name: p.Name, Avatar: p.Avatar, Platform: p.Platform, PlatformName: p.PlatformName}}
	s.fanOut(ctx, targets, http.MethodPost, path, body)
}

// SetBridgeFeed hands the bridges' feed to the messages service federation writes through: a
// member of another instance deleting a message in a space hosted here (a moderator removing a
// bridged one) must reach the bridges too. Their own messages never go on a feed (D-8).
func (s *Service) SetBridgeFeed(f messages.BridgeFeed) { s.msgSvc.SetBridgeFeed(f) }

// ---- pins (messages.Federator) ----------------------------------------------------------

// AfterMessagePinned tells the room's other instances about a pin or unpin made here: a PM's
// other participants' instances, or every mirror of a channel hosted here.
func (s *Service) AfterMessagePinned(ctx context.Context, roomID int64, participants []int64, msgID, userID int64, at time.Time, remove bool) {
	targets, _ := s.relayTargets(ctx, roomID, participants)
	if len(targets) == 0 {
		return
	}
	ref, err := s.roomRef(ctx, roomID)
	if err != nil {
		return
	}
	user := s.LocalFID(userID)
	if u, _ := s.users.GetByID(ctx, userID); u != nil {
		user = s.FIDOf(u)
	}
	body := PinEvent{Room: ref, Message: s.messageRef(ctx, roomID, msgID), User: user, PinnedAt: at, Remove: remove}
	s.fanOut(ctx, targets, http.MethodPost, "/rooms/pins", body)
}

// ---- presence (stargate.PresenceFederator, users.ProfileFederator) --------------------

// presenceEvent is how a local user appears to others right now: their status (invisible
// reads as offline) and, unless that reads offline, what they are doing - the activity
// store's effective entry, which the gateway and the API share.
func (s *Service) presenceEvent(ctx context.Context, u *auth.User) PresenceEvent {
	p := auth.CurrentPublicPresence(ctx, u, true)
	if p.Status != "offline" {
		p = auth.WithActivitiesForPeer(p, stargate.ActivitiesOf(ctx, u.ID))
	}
	return PresenceEvent{User: s.LocalFID(u.ID), Presence: p}
}

// Activity is more revealing than ordinary online status. Sharing a Space does not give
// its other instances the right to receive a member's game or listening history.
func (s *Service) presenceUsers() auth.UserRepository {
	if s.activityUsers != nil {
		return s.activityUsers
	}
	return s.users
}

// activityAudience holds the homes of actual friends and current PM participants.
// rooms_by_user also contains space-room read state, so it is only a candidate index:
// check the room type and the authoritative participant set before admitting anyone.
// Failed lookups cannot widen the audience.
func (s *Service) activityAudience(ctx context.Context, u *auth.User) map[string]struct{} {
	out := map[string]struct{}{}
	if u == nil || u.IsRemote() || u.IsDeleted() {
		return out
	}
	candidates := idSet(u.Relationships)
	if s.roomRepo != nil {
		if rows, err := s.roomRepo.ListByUser(ctx, u.ID); err == nil {
			ids := make([]int64, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.RoomID)
			}
			if list, err := s.roomRepo.GetByIDs(ctx, ids); err == nil {
				for _, room := range list {
					if room == nil || room.SpaceID != nil || (room.Type != rooms.TypePM && room.Type != rooms.TypeGroupPM) {
						continue
					}
					participants, err := s.roomRepo.GetParticipants(ctx, room.ID)
					if err != nil || !slices.Contains(participants, u.ID) {
						continue
					}
					for _, pid := range participants {
						if pid != u.ID {
							candidates[pid] = struct{}{}
						}
					}
				}
			}
		}
	}
	ids := make([]int64, 0, len(candidates))
	for uid := range candidates {
		if !slices.Contains(u.Blocks, uid) {
			ids = append(ids, uid)
		}
	}
	if len(ids) == 0 || s.presenceUsers() == nil {
		return out
	}
	peers, err := s.presenceUsers().GetByIDs(ctx, ids)
	if err != nil {
		return out
	}
	for _, peer := range peers {
		if peer != nil && peer.IsRemote() && !peer.IsDeleted() && !slices.Contains(peer.Blocks, u.ID) && s.fcfg.IsAllowedPeer(peer.HomeDomain) {
			out[peer.HomeDomain] = struct{}{}
		}
	}
	return out
}

func statusOnly(ev PresenceEvent) PresenceEvent {
	ev.Presence.Activities = nil
	ev.Presence.Listening = nil
	return ev
}

// presenceAudience uses the same visibility for basic status as before, plus current PM
// participants. Only direct relationships get activity; absence of its fields explicitly
// clears a recipient's previously relayed game and listening entries.
func (s *Service) presenceAudience(ctx context.Context, u *auth.User) (map[string]struct{}, map[string]struct{}) {
	status := s.spaceDomainsForUser(ctx, u)
	activity := s.activityAudience(ctx, u)
	for domain := range activity {
		status[domain] = struct{}{}
	}
	return status, activity
}

func (s *Service) AfterPresenceChanged(ctx context.Context, u *auth.User) {
	if u == nil || u.IsRemote() || s.presenceUsers() == nil {
		return
	}
	// The gateway can hold a snapshot from before a friendship or PM was revoked.
	// Re-read the current relationship state before deciding who gets activity.
	current, err := s.presenceUsers().GetByID(ctx, u.ID)
	if err != nil || current == nil || current.IsRemote() || current.IsDeleted() {
		return
	}
	status, activity := s.presenceAudience(ctx, current)
	ev := s.presenceEvent(ctx, current)
	s.fanOut(ctx, statusWithoutActivity(status, activity), http.MethodPost, "/users/presence", statusOnly(ev))
	for domain := range activity {
		s.sendActivityPresence(ctx, current.ID, domain, ev)
	}
}

func statusWithoutActivity(status, activity map[string]struct{}) map[string]struct{} {
	for domain := range activity {
		delete(status, domain)
	}
	return status
}

// Recheck authorization when the ephemeral relay actually leaves the queue. A relationship
// may have ended while a slow peer held up its preceding requests.
func (s *Service) sendActivityPresence(ctx context.Context, userID int64, domain string, ev PresenceEvent) {
	if !s.fcfg.IsAllowedPeer(domain) {
		return
	}
	if domain == excludedPeer(ctx) {
		// Captures become part of a response; they do not pass through our delivery queue.
		s.fanOut(ctx, map[string]struct{}{domain: {}}, http.MethodPost, "/users/presence", ev)
		return
	}
	s.enqueue(domain, func() {
		if !s.fcfg.IsAllowedPeer(domain) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		current, err := s.presenceUsers().GetByID(ctx, userID)
		if err != nil || current == nil || current.IsRemote() || current.IsDeleted() {
			return
		}
		// Rebuild the event from current state (invisible and deleted state must never
		// be converted back to online by an older queued relay).
		ev = s.presenceEvent(ctx, current)
		status, activity := s.presenceAudience(ctx, current)
		if _, ok := activity[domain]; !ok {
			ev = statusOnly(ev)
			if _, ok := status[domain]; !ok {
				ev.Presence = auth.PublicPresence{Status: "offline"}
			}
		}
		s.deliverOnce(domain, http.MethodPost, "/users/presence", ev)
	})
}

// sendPresence introduces or updates a local user to a particular peer; on a teardown
// a peer that lost its last direct relationship/Space gets only an offline clear.
func (s *Service) sendPresence(u *auth.User, domain string) {
	if u == nil || u.IsRemote() || !s.fcfg.IsAllowedPeer(domain) || s.presenceUsers() == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	current, err := s.presenceUsers().GetByID(ctx, u.ID)
	if err != nil || current == nil || current.IsRemote() || current.IsDeleted() {
		return
	}
	ev := s.presenceEvent(ctx, current)
	status, activity := s.presenceAudience(ctx, current)
	if _, ok := activity[domain]; ok {
		s.sendActivityPresence(ctx, current.ID, domain, ev)
		return
	}
	ev = statusOnly(ev)
	if _, ok := status[domain]; !ok {
		ev.Presence = auth.PublicPresence{Status: "offline"}
	}
	s.send(domain, http.MethodPost, "/users/presence", ev)
}

// A removed group member may have lost the last direct relationship with local users.
// These are only former peers of this PM; do not reveal a new user to an unrelated peer.
func (s *Service) clearFormerPMPresence(ctx context.Context, room *rooms.Room, before, after []int64) {
	if room == nil || room.SpaceID != nil || (room.Type != rooms.TypePM && room.Type != rooms.TypeGroupPM) || s.presenceUsers() == nil {
		return
	}
	still := idSet(after)
	removed := false
	for _, uid := range before {
		if _, ok := still[uid]; !ok {
			removed = true
			break
		}
	}
	if !removed {
		return
	}
	users, err := s.presenceUsers().GetByIDs(ctx, before)
	if err != nil {
		return
	}
	for _, local := range users {
		if local == nil || local.IsRemote() || local.IsDeleted() {
			continue
		}
		domains := map[string]struct{}{}
		_, localStill := still[local.ID]
		for _, remote := range users {
			if remote == nil || !remote.IsRemote() || remote.IsDeleted() {
				continue
			}
			_, remoteStill := still[remote.ID]
			if !localStill || !remoteStill {
				domains[remote.HomeDomain] = struct{}{}
			}
		}
		for domain := range domains {
			s.sendPresence(local, domain)
		}
	}
}

func (s *Service) AfterRelationshipRequested(_ context.Context, actor, target *auth.User) {
	s.relayRelationship("request", actor, target)
}

func (s *Service) AfterRelationshipAccepted(_ context.Context, actor, target *auth.User) {
	s.relayRelationship("accept", actor, target)
}

func (s *Service) AfterRelationshipRemoved(_ context.Context, actor, target *auth.User) {
	s.relayRelationship("remove", actor, target)
}

// ---- key routing (devices.KeyRouter) --------------------------------------------------

func (s *Service) QueryRemote(ctx context.Context, domain string, requesterID int64, req map[string][]string) (*devices.QueryKeysOutput, error) {
	requester, err := s.requesterFID(ctx, requesterID)
	if err != nil {
		return nil, err
	}
	out := &devices.QueryKeysOutput{DeviceKeys: map[string]map[string]json.RawMessage{}}
	if status, err := s.client.Do(ctx, domain, http.MethodPost, "/keys/query", KeysQuery{Requester: requester, DeviceKeys: req}, out); err != nil {
		if status == http.StatusTooManyRequests {
			return nil, &devices.KeyRateLimitError{}
		}
		return nil, err
	}
	return out, nil
}

func (s *Service) ClaimRemote(ctx context.Context, domain string, requesterID int64, req map[string]map[string]string) (*devices.ClaimKeysOutput, error) {
	requester, err := s.requesterFID(ctx, requesterID)
	if err != nil {
		return nil, err
	}
	out := &devices.ClaimKeysOutput{OneTimeKeys: map[string]map[string]json.RawMessage{}}
	if status, err := s.client.Do(ctx, domain, http.MethodPost, "/keys/claim", KeysClaim{Requester: requester, OneTimeKeys: req}, out); err != nil {
		if status == http.StatusTooManyRequests {
			return nil, &devices.KeyRateLimitError{}
		}
		return nil, err
	}
	return out, nil
}

// SetDeviceReachability installs the shared-room check the inbound key and to-device
// handlers apply (routes wire the same checker the client-facing endpoints use).
func (s *Service) SetDeviceReachability(r devices.RelationshipChecker) {
	s.devSvc.SetRelationshipChecker(r)
}

// requesterFID is the federated id of the local user behind a key query or claim, which
// the peer needs to decide whether its users are reachable from them.
func (s *Service) requesterFID(ctx context.Context, userID int64) (string, error) {
	u, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return "", err
	}
	if u == nil {
		return "", ErrRemoteUserNotFound
	}
	return s.FIDOf(u), nil
}

// SendToDeviceRemote hands a user's to-device messages (Olm sessions, room keys, call keys)
// to the instance of the people they are for. The peer is tried at once, since a call or a
// message is usually waiting on them. One that cannot be reached gets them through its
// outbox: a room key is sent once and the sender's client then counts it as shared, so a lost
// one leaves every message it opens unreadable there for good. A peer that is behind gets
// them through the outbox too, because the room or membership that lets it accept them may
// still be waiting there. The content is encrypted to the receiving device, as it is in a
// device's own queue.
//
// An error means the messages were neither delivered nor saved, and the sender must try again.
func (s *Service) SendToDeviceRemote(ctx context.Context, domain string, senderUserID, senderDeviceID int64, eventType string, msgs map[string]map[string]json.RawMessage) error {
	sender, err := s.users.GetByID(ctx, senderUserID)
	if err != nil {
		return err
	}
	if sender == nil {
		return ErrRemoteUserNotFound
	}
	body := ToDevice{
		Sender:         s.ProfileOf(sender),
		SenderDeviceID: id.Format(senderDeviceID),
		EventType:      eventType,
		Messages:       msgs,
		RelayID:        id.Format(id.Next()),
	}
	if !s.peerBehind(ctx, domain) {
		err := s.deliver(ctx, domain, http.MethodPost, "/to_device", body)
		if err == nil {
			return nil
		}
		if permanentRelayError(err) {
			// The peer answered and will not take them; asking again would not change that.
			logger.Warn("federation", "to-device relay to %s refused: %v", domain, err)
			return nil
		}
		logger.Warn("federation", "to-device relay to %s failed: %v - queued", domain, err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return s.queueRelay(domain, http.MethodPost, "/to_device", raw)
}

// toDeviceSeenTTL is how long a to-device relay is remembered after it was stored. A repeat
// comes from a sender whose first try was taken but whose answer got lost, so soon after.
const toDeviceSeenTTL = 24 * time.Hour

func (s *Service) toDeviceSeenKey(domain, relayID string) string {
	prefix := ""
	if s.cfg != nil {
		prefix = s.cfg.Database.Redis.CachePrefix
	}
	return prefix + "federation:to_device:" + domain + ":" + relayID
}

// seenToDevice reports whether this relay was already stored. Unsure counts as no: a second
// copy of a key is refused by the device, a missing one cannot be made up for.
func (s *Service) seenToDevice(ctx context.Context, domain, relayID string) bool {
	if relayID == "" || s.redis == nil {
		return false
	}
	n, err := s.redis.Exists(ctx, s.toDeviceSeenKey(domain, relayID)).Result()
	return err == nil && n > 0
}

func (s *Service) noteToDevice(ctx context.Context, domain, relayID string) {
	if relayID == "" || s.redis == nil {
		return
	}
	if err := s.redis.Set(ctx, s.toDeviceSeenKey(domain, relayID), "1", toDeviceSeenTTL).Err(); err != nil {
		logger.Err("federation", err, map[string]any{"peer": domain, "stage": "to_device_seen"})
	}
}
