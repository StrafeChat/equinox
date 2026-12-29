package connections

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Users loads accounts.
type Users interface {
	GetByID(ctx context.Context, id int64) (*auth.User, error)
	GetByUsername(ctx context.Context, username string) (*auth.User, error)
}

// Federation is what the module needs of the federation engine (nil when it is off).
type Federation interface {
	// FIDOf is a user's federated id.
	FIDOf(u *auth.User) string
	// ResolveFID maps a federated id to the local row that stands for it, and says which
	// instance it belongs to.
	ResolveFID(ctx context.Context, fid string) (userID int64, domain string, err error)
	// LocalDomain is this instance's federation domain.
	LocalDomain() string
	// Ask sends a signed request to a peer and decodes its answer.
	Ask(ctx context.Context, domain, method, path string, body, out any) error
}

// Config is the module's configuration (built from config.Config in routes).
type Config struct {
	// WebURL is this instance's web client (https://chat.example): owners' addresses are
	// <WebURL>/@<username>, and OAuth round trips end on its settings page.
	WebURL string
	// APIBase is this API's public base URL (https://chat.example/api): the OAuth redirects.
	APIBase string
	// InstanceName is shown to AT Protocol sign-in as the client's name.
	InstanceName string
	// PLCDirectory resolves did:plc identifiers (https://plc.directory).
	PLCDirectory string
	// The operator's OAuth apps; a provider without one is not offered.
	GitHubClientID, GitHubClientSecret   string
	DiscordClientID, DiscordClientSecret string
	// AllowPrivate lets verification reach non-public addresses (development only).
	AllowPrivate bool
	RedisPrefix  string
	Region       string
}

// Service is connections.
type Service struct {
	repo       Repository
	users      Users
	redis      *redis.Client
	cfg        Config
	challenges challengeStore
	providers  map[string]Provider
	order      []string
	fed        Federation
	now        func() time.Time
	// publish sends USER_CONNECTIONS_UPDATE; nil uses the gateway (tests record it).
	publish func(ctx context.Context, userID int64)
}

// NewService wires the module.
func NewService(repo Repository, users Users, rdb *redis.Client, cfg Config) *Service {
	f := newFetcher(cfg.AllowPrivate)
	if cfg.PLCDirectory == "" {
		cfg.PLCDirectory = "https://plc.directory"
	}
	s := &Service{
		repo: repo, users: users, redis: rdb, cfg: cfg,
		challenges: challengeStore{rdb: rdb, prefix: cfg.RedisPrefix},
		now:        func() time.Time { return time.Now().UTC() },
	}
	cb := func(provider string) string {
		if cfg.APIBase == "" {
			return ""
		}
		return cfg.APIBase + "/connections/" + provider + "/callback"
	}
	list := []Provider{
		domainProvider{f: f},
		fediverseProvider{f: f, webURL: cfg.WebURL},
		blueskyProvider{f: f, apiBase: cfg.APIBase, plc: cfg.PLCDirectory},
		newGitHub(f, cfg.GitHubClientID, cfg.GitHubClientSecret, cb(ProviderGitHub)),
		newDiscord(f, cfg.DiscordClientID, cfg.DiscordClientSecret, cb(ProviderDiscord)),
	}
	s.providers = make(map[string]Provider, len(list))
	for _, p := range list {
		s.providers[p.ID()] = p
		s.order = append(s.order, p.ID())
	}
	return s
}

// SetFederation wires the federation engine in.
func (s *Service) SetFederation(f Federation) { s.fed = f }

// setProvider replaces a provider (tests).
func (s *Service) setProvider(p Provider) {
	if _, ok := s.providers[p.ID()]; !ok {
		s.order = append(s.order, p.ID())
	}
	s.providers[p.ID()] = p
}

func (s *Service) provider(providerID string) (Provider, error) {
	p, ok := s.providers[providerID]
	if !ok {
		return nil, ErrUnknownProvider
	}
	if !p.Enabled() {
		return nil, ErrProviderDisabled
	}
	return p, nil
}

// ProviderInfo is one provider as GET /connections/providers lists it.
type ProviderInfo struct {
	ID string `json:"id"`
	// Kind: "proof" (publish something, then verify) or "oauth" (sign in there).
	Kind string `json:"kind"`
	// NeedsIdentifier: the owner types a domain, an account or a handle first.
	NeedsIdentifier bool `json:"needs_identifier"`
}

// Providers is what this instance offers.
func (s *Service) Providers() []ProviderInfo {
	out := []ProviderInfo{}
	for _, pid := range s.order {
		p := s.providers[pid]
		if !p.Enabled() {
			continue
		}
		info := ProviderInfo{ID: pid, Kind: "oauth"}
		if _, ok := p.(ProofProvider); ok {
			info.Kind, info.NeedsIdentifier = "proof", true
		}
		if pid == ProviderBluesky {
			info.NeedsIdentifier = true
		}
		out = append(out, info)
	}
	return out
}

// Address is the owner's Strafe address, "" when the instance has no web URL.
func (s *Service) Address(u *auth.User) string {
	if s.cfg.WebURL == "" {
		return ""
	}
	return s.cfg.WebURL + "/@" + strings.ToLower(u.Username)
}

// ---- events -------------------------------------------------------------------------------

func (s *Service) changed(ctx context.Context, userID int64) {
	if s.publish != nil {
		s.publish(ctx, userID)
		return
	}
	if s.redis == nil {
		return
	}
	stargate.PublishToUser(ctx, s.redis, userID, "USER_CONNECTIONS_UPDATE", map[string]interface{}{"user_id": id.Format(userID)}, s.cfg.Region)
}

// ---- starting and finishing a verification -------------------------------------------------

// Started is what POST /users/@me/connections/:provider answers.
type Started struct {
	ChallengeID  string        `json:"challenge_id"`
	Provider     string        `json:"provider"`
	Identifier   string        `json:"identifier,omitempty"`
	Kind         string        `json:"kind"`
	Instructions *Instructions `json:"instructions,omitempty"`
	AuthorizeURL string        `json:"authorize_url,omitempty"`
	ExpiresAt    time.Time     `json:"expires_at"`
}

func local(u *auth.User) bool { return u != nil && !u.IsRemote() && !u.Bot && !u.System }

// Start begins connecting a provider: a proof to publish, or a sign-in to send the browser to.
func (s *Service) Start(ctx context.Context, owner *auth.User, providerID, input string) (*Started, error) {
	if !local(owner) {
		return nil, ErrProviderDisabled
	}
	p, err := s.provider(providerID)
	if err != nil {
		return nil, err
	}
	identifier, err := p.Normalize(input)
	if err != nil {
		return nil, err
	}
	if identifier == "" && (providerID == ProviderBluesky || isProof(p)) {
		return nil, ErrInvalidIdentifier
	}
	list, err := s.repo.List(ctx, owner.ID)
	if err != nil {
		return nil, err
	}
	if len(list) >= MaxPerAccount {
		return nil, ErrLimit
	}
	now := s.now()
	ch := &Challenge{ID: randomToken(15), UserID: owner.ID, Provider: providerID, Identifier: identifier, CreatedAt: now.Unix()}
	out := &Started{ChallengeID: ch.ID, Provider: providerID, Identifier: identifier, ExpiresAt: now.Add(ChallengeTTL)}
	switch pp := p.(type) {
	case ProofProvider:
		// A connection being re-verified keeps its token, so the record already published still works.
		ch.Token = randomToken(15)
		for _, c := range list {
			if c.Provider == providerID && c.ExternalID == identifier && strings.HasPrefix(c.Proof, domainValuePrefix) {
				ch.Token = strings.TrimPrefix(c.Proof, domainValuePrefix)
			}
		}
		ins := pp.Instructions(identifier, ch.Token, owner)
		out.Kind, out.Instructions = "proof", &ins
	case OAuthProvider:
		ch.State = randomToken(20)
		u, err := pp.Authorize(ctx, ch)
		if err != nil {
			return nil, err
		}
		out.Kind, out.AuthorizeURL = "oauth", u
		out.Identifier = ch.Identifier
	}
	if err := s.challenges.put(ctx, ch); err != nil {
		return nil, err
	}
	return out, nil
}

func isProof(p Provider) bool {
	_, ok := p.(ProofProvider)
	return ok
}

// Verify finishes a proof provider's verification: the proof is looked for now.
func (s *Service) Verify(ctx context.Context, owner *auth.User, challengeID string) (*Connection, error) {
	ch, err := s.challenges.get(ctx, challengeID)
	if err != nil {
		return nil, err
	}
	if ch.UserID != owner.ID {
		return nil, ErrChallengeExpired
	}
	p, err := s.provider(ch.Provider)
	if err != nil {
		return nil, err
	}
	pp, ok := p.(ProofProvider)
	if !ok {
		return nil, ErrNotProofProvider
	}
	idt, err := pp.Check(ctx, ch.Identifier, ch.Token, owner)
	if err != nil {
		return nil, err
	}
	conn, err := s.save(ctx, owner, ch.Provider, idt)
	if err != nil {
		return nil, err
	}
	s.challenges.drop(ctx, ch.ID)
	return conn, nil
}

// Callback finishes an OAuth round trip and returns where to send the browser: the web
// client's connections settings, saying how it went.
func (s *Service) Callback(ctx context.Context, providerID string, query url.Values) string {
	done := func(status string) string {
		q := url.Values{}
		if status == "" {
			q.Set("connected", providerID)
		} else {
			q.Set("error", status)
		}
		return s.cfg.WebURL + "/settings/connections?" + q.Encode()
	}
	ch, err := s.challenges.byState(ctx, query.Get("state"))
	if err != nil || ch.Provider != providerID {
		return done("challenge_expired")
	}
	p, err := s.provider(providerID)
	if err != nil {
		return done("provider_disabled")
	}
	op, ok := p.(OAuthProvider)
	if !ok {
		return done("provider_disabled")
	}
	owner, err := s.users.GetByID(ctx, ch.UserID)
	if err != nil || !local(owner) {
		return done("challenge_expired")
	}
	idt, err := op.Exchange(ctx, ch, query)
	if err != nil {
		var pe *ProofError
		switch {
		case errors.Is(err, ErrDenied):
			return done("denied")
		case errors.As(err, &pe):
			return done("proof_" + pe.Reason)
		}
		logger.Err("connections", err, map[string]any{"provider": providerID, "user_id": ch.UserID, "step": "exchange"})
		return done("provider_error")
	}
	if _, err := s.save(ctx, owner, providerID, idt); err != nil {
		switch {
		case errors.Is(err, ErrClaimed):
			return done("connection_claimed")
		case errors.Is(err, ErrLimit):
			return done("connection_limit")
		}
		logger.Err("connections", err, map[string]any{"provider": providerID, "user_id": ch.UserID, "step": "save"})
		return done("provider_error")
	}
	return done("")
}

// recheckBucket spreads re-checks over the week.
func recheckBucket(userID int64) int { return int(uint64(userID) % 7) }

// save stores a verified identity: claimed for this account (one account per identity per
// instance), a new one visible to its owner only, a re-verified one keeping its settings.
func (s *Service) save(ctx context.Context, owner *auth.User, providerID string, idt *Identity) (*Connection, error) {
	holder, err := s.repo.Claim(ctx, providerID, idt.ExternalID, owner.ID)
	if err != nil {
		return nil, err
	}
	if holder != owner.ID {
		return nil, ErrClaimed
	}
	now := s.now()
	conn, err := s.repo.Get(ctx, owner.ID, providerID, idt.ExternalID)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		list, err := s.repo.List(ctx, owner.ID)
		if err != nil {
			return nil, err
		}
		if len(list) >= MaxPerAccount {
			_ = s.repo.Release(ctx, providerID, idt.ExternalID, owner.ID)
			return nil, ErrLimit
		}
		conn = &Connection{UserID: owner.ID, Provider: providerID, ExternalID: idt.ExternalID, Visibility: VisibilityMe, Position: len(list), CreatedAt: now}
	}
	conn.Name, conn.URL, conn.Method, conn.Proof = idt.Name, idt.URL, idt.Method, idt.Proof
	conn.Status, conn.Misses, conn.VerifiedAt, conn.CheckedAt = StatusVerified, 0, now, now
	if err := s.repo.Put(ctx, conn); err != nil {
		return nil, err
	}
	if p, ok := s.providers[providerID]; ok && isProof(p) {
		if err := s.repo.AddRecheck(ctx, recheckBucket(owner.ID), RecheckRef{UserID: owner.ID, Provider: providerID, ExternalID: idt.ExternalID}); err != nil {
			logger.Err("connections", err, map[string]any{"user_id": owner.ID, "step": "recheck list"})
		}
	}
	s.changed(ctx, owner.ID)
	return conn, nil
}

// ---- reading -------------------------------------------------------------------------------

// List is the owner's own connections, in their order.
func (s *Service) List(ctx context.Context, owner *auth.User) ([]Connection, error) {
	list, err := s.repo.List(ctx, owner.ID)
	sortConnections(list)
	return list, err
}

func sortConnections(list []Connection) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Position != list[j].Position {
			return list[i].Position < list[j].Position
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
}

func contains(ids []int64, v int64) bool {
	for _, x := range ids {
		if x == v {
			return true
		}
	}
	return false
}

func sharesSpace(a, b *auth.User) bool {
	for _, x := range a.Spaces {
		if contains(b.Spaces, x) {
			return true
		}
	}
	return false
}

// audience is the most a viewer may see of owner's connections: everyone, spaces (they share
// a space), friends, or nothing at all (a block either way). The owner sees everything.
func audience(owner, viewer *auth.User) (Visibility, bool) {
	if viewer != nil && viewer.ID == owner.ID {
		return VisibilityMe, true
	}
	if viewer != nil && (contains(owner.Blocks, viewer.ID) || contains(viewer.Blocks, owner.ID)) {
		return "", false
	}
	switch {
	case viewer == nil:
		return VisibilityEveryone, true
	case contains(owner.Relationships, viewer.ID):
		return VisibilityFriends, true
	case sharesSpace(owner, viewer):
		return VisibilitySpaces, true
	}
	return VisibilityEveryone, true
}

// shows reports whether a connection with visibility v reaches a viewer in audience a.
func shows(v Visibility, a Visibility) bool {
	rank := map[Visibility]int{VisibilityMe: 0, VisibilityFriends: 1, VisibilitySpaces: 2, VisibilityEveryone: 3}
	// a is how close the viewer is: the owner (me) sees all; friends see friends and wider...
	return rank[v] >= rank[a]
}

// Visible is the connections of owner a viewer may see (viewer nil: anyone, the public page
// and apps). Unverified connections are shown too, without the mark.
func Visible(list []Connection, owner, viewer *auth.User) []Connection {
	a, ok := audience(owner, viewer)
	if !ok {
		return nil
	}
	out := make([]Connection, 0, len(list))
	for _, c := range list {
		if shows(c.Visibility, a) {
			out = append(out, c)
		}
	}
	sortConnections(out)
	return out
}

// Shown is one connection as someone other than its owner sees it.
type Shown struct {
	Provider   string `json:"provider"`
	Name       string `json:"name"`
	URL        string `json:"url,omitempty"`
	Verified   bool   `json:"verified"`
	VerifiedBy string `json:"verified_by,omitempty"`
}

// ListFor is targetID's connections as viewer sees them. A remote account's are asked of its
// home instance, which decides for that viewer; the answer is kept for five minutes.
func (s *Service) ListFor(ctx context.Context, viewer *auth.User, targetID int64) ([]Shown, error) {
	target, err := s.users.GetByID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.IsDeleted() {
		return []Shown{}, nil
	}
	if target.IsRemote() {
		return s.remote(ctx, viewer, target)
	}
	list, err := s.repo.List(ctx, target.ID)
	if err != nil {
		return nil, err
	}
	return s.shown(Visible(list, target, viewer), ""), nil
}

func (s *Service) shown(list []Connection, verifiedBy string) []Shown {
	if verifiedBy == "" && s.fed != nil {
		verifiedBy = s.fed.LocalDomain()
	}
	out := make([]Shown, 0, len(list))
	for _, c := range list {
		out = append(out, Shown{Provider: c.Provider, Name: c.Name, URL: c.URL, Verified: c.Status == StatusVerified, VerifiedBy: verifiedBy})
	}
	return out
}

// FederatedRequest is POST /federation/v1/users/connections: whose, and who is asking.
type FederatedRequest struct {
	User   string `json:"user"`
	Viewer string `json:"viewer,omitempty"`
}

// FederatedReply is its answer.
type FederatedReply struct {
	Connections []Shown `json:"connections"`
}

const federatedPath = "/users/connections"

func (s *Service) remote(ctx context.Context, viewer *auth.User, target *auth.User) ([]Shown, error) {
	if s.fed == nil {
		return []Shown{}, nil
	}
	viewerKey := "0"
	req := FederatedRequest{User: s.fed.FIDOf(target)}
	if viewer != nil {
		viewerKey = id.Format(viewer.ID)
		req.Viewer = s.fed.FIDOf(viewer)
	}
	key := s.cfg.RedisPrefix + "conn:remote:" + id.Format(target.ID) + ":" + viewerKey
	if s.redis != nil {
		if raw, err := s.redis.Get(ctx, key).Bytes(); err == nil {
			var cached []Shown
			if json.Unmarshal(raw, &cached) == nil {
				return cached, nil
			}
		}
	}
	var reply FederatedReply
	if err := s.fed.Ask(ctx, target.HomeDomain, "POST", federatedPath, req, &reply); err != nil {
		// An older home has no such route, an unreachable one answers nothing: no connections.
		return []Shown{}, nil
	}
	out := make([]Shown, 0, len(reply.Connections))
	for _, c := range reply.Connections {
		if c.Provider == "" || c.Name == "" || (c.URL != "" && !isHTTPS(c.URL)) {
			continue
		}
		// The home vouches for its own users only.
		c.VerifiedBy = target.HomeDomain
		out = append(out, c)
	}
	if s.redis != nil {
		if raw, err := json.Marshal(out); err == nil {
			s.redis.Set(ctx, key, raw, 5*time.Minute)
		}
	}
	return out, nil
}

// ForPeer answers a peer's question about one of this instance's accounts, for one of the
// peer's own users (or for nobody in particular: then what everyone may see).
func (s *Service) ForPeer(ctx context.Context, requester string, req FederatedRequest) (*FederatedReply, error) {
	if s.fed == nil {
		return nil, ErrUnknownConnection
	}
	targetID, domain, err := s.fed.ResolveFID(ctx, req.User)
	if err != nil || domain != s.fed.LocalDomain() {
		return nil, ErrUnknownConnection
	}
	target, err := s.users.GetByID(ctx, targetID)
	if err != nil || target == nil || target.IsRemote() {
		return nil, ErrUnknownConnection
	}
	var viewer *auth.User
	if req.Viewer != "" {
		viewerID, vdomain, err := s.fed.ResolveFID(ctx, req.Viewer)
		// A peer asks for its own users only, and only ones this instance knows.
		if err != nil || vdomain != requester {
			viewer = nil
		} else if viewer, err = s.users.GetByID(ctx, viewerID); err != nil {
			return nil, err
		}
		if auth.Suspended(ctx, viewer) {
			viewer = nil
		}
	}
	list, err := s.repo.List(ctx, target.ID)
	if err != nil {
		return nil, err
	}
	reply := &FederatedReply{Connections: []Shown{}}
	for _, c := range Visible(list, target, viewer) {
		reply.Connections = append(reply.Connections, Shown{Provider: c.Provider, Name: c.Name, URL: c.URL, Verified: c.Status == StatusVerified})
	}
	return reply, nil
}

// ---- changing ------------------------------------------------------------------------------

// Patch is PATCH /users/@me/connections/:provider/:external_id.
type Patch struct {
	Visibility *Visibility
	Position   *int
}

func (s *Service) Update(ctx context.Context, owner *auth.User, providerID, externalID string, in Patch) (*Connection, error) {
	conn, err := s.repo.Get(ctx, owner.ID, providerID, externalID)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, ErrUnknownConnection
	}
	if in.Visibility != nil {
		if !in.Visibility.Valid() {
			return nil, ErrInvalidIdentifier
		}
		conn.Visibility = *in.Visibility
	}
	if in.Position != nil {
		if *in.Position < 0 || *in.Position >= MaxPerAccount {
			return nil, ErrInvalidIdentifier
		}
		conn.Position = *in.Position
	}
	if err := s.repo.Put(ctx, conn); err != nil {
		return nil, err
	}
	s.changed(ctx, owner.ID)
	return conn, nil
}

// Recheck looks for a proof connection's proof now (the owner pressed Re-check).
func (s *Service) Recheck(ctx context.Context, owner *auth.User, providerID, externalID string) (*Connection, error) {
	conn, err := s.repo.Get(ctx, owner.ID, providerID, externalID)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, ErrUnknownConnection
	}
	p, err := s.provider(providerID)
	if err != nil {
		return nil, err
	}
	pp, ok := p.(ProofProvider)
	if !ok {
		return nil, ErrNotProofProvider
	}
	found, err := pp.Recheck(ctx, conn, owner)
	if err != nil {
		return nil, &ProofError{Reason: "unreachable"}
	}
	now := s.now()
	conn.CheckedAt = now
	if found {
		conn.Status, conn.Misses, conn.VerifiedAt = StatusVerified, 0, now
	} else {
		// Asked for by the owner: the answer is now, not after a second miss.
		conn.Status, conn.Misses = StatusUnverified, MissesToUnverify
	}
	if err := s.repo.Put(ctx, conn); err != nil {
		return nil, err
	}
	s.changed(ctx, owner.ID)
	return conn, nil
}

// Remove deletes a connection and its claim.
func (s *Service) Remove(ctx context.Context, owner *auth.User, providerID, externalID string) error {
	conn, err := s.repo.Get(ctx, owner.ID, providerID, externalID)
	if err != nil {
		return err
	}
	if conn == nil {
		return ErrUnknownConnection
	}
	if err := s.drop(ctx, conn); err != nil {
		return err
	}
	s.changed(ctx, owner.ID)
	return nil
}

func (s *Service) drop(ctx context.Context, c *Connection) error {
	if err := s.repo.Delete(ctx, c.UserID, c.Provider, c.ExternalID); err != nil {
		return err
	}
	ref := RecheckRef{UserID: c.UserID, Provider: c.Provider, ExternalID: c.ExternalID}
	if err := s.repo.RemoveRecheck(ctx, recheckBucket(c.UserID), ref); err != nil {
		logger.Err("connections", err, map[string]any{"user_id": c.UserID, "step": "recheck list"})
	}
	if err := s.repo.Release(ctx, c.Provider, c.ExternalID, c.UserID); err != nil {
		logger.Err("connections", err, map[string]any{"user_id": c.UserID, "step": "release claim"})
	}
	return nil
}

// PurgeUser deletes everything the module keeps about an account (account deletion).
func (s *Service) PurgeUser(ctx context.Context, userID int64) (int, error) {
	list, err := s.repo.List(ctx, userID)
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for i := range list {
		if err := s.drop(ctx, &list[i]); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		n++
	}
	if err := s.repo.DeleteSettings(ctx, userID); err != nil && firstErr == nil {
		firstErr = err
	}
	return n, firstErr
}

// ---- the public page -----------------------------------------------------------------------

// Settings is the account's connections settings.
type Settings struct {
	PublicPage bool `json:"public_page"`
}

func (s *Service) Settings(ctx context.Context, owner *auth.User) (Settings, error) {
	on, err := s.repo.PublicPage(ctx, owner.ID)
	return Settings{PublicPage: on}, err
}

func (s *Service) SetPublicPage(ctx context.Context, owner *auth.User, on bool) (Settings, error) {
	if !local(owner) {
		return Settings{}, ErrProviderDisabled
	}
	if err := s.repo.SetPublicPage(ctx, owner.ID, on); err != nil {
		return Settings{}, err
	}
	s.changed(ctx, owner.ID)
	return Settings{PublicPage: on}, nil
}

// PublicProfile is the page at <web>/@<username>.
type PublicProfile struct {
	ID          string  `json:"id"`
	Username    string  `json:"username"`
	DisplayName string  `json:"display_name"`
	Avatar      string  `json:"avatar"`
	Connections []Shown `json:"connections"`
}

// Public is a local account's public page, when its owner turned it on.
func (s *Service) Public(ctx context.Context, username string) (*PublicProfile, error) {
	u, err := s.users.GetByUsername(ctx, strings.ToLower(strings.TrimSpace(username)))
	if err != nil {
		return nil, err
	}
	if !local(u) {
		return nil, ErrPublicPageOff
	}
	on, err := s.repo.PublicPage(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	if !on {
		return nil, ErrPublicPageOff
	}
	list, err := s.repo.List(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return &PublicProfile{ID: id.Format(u.ID), Username: u.Username, DisplayName: u.DisplayName, Avatar: u.Avatar, Connections: s.shown(Visible(list, u, nil), "")}, nil
}

// EveryoneVisible is an account's connections that everyone may see (the `connections` OAuth
// scope).
func (s *Service) EveryoneVisible(ctx context.Context, owner *auth.User) ([]Shown, error) {
	list, err := s.repo.List(ctx, owner.ID)
	if err != nil {
		return nil, err
	}
	return s.shown(Visible(list, owner, nil), ""), nil
}

// BlueskyClientMetadata is the AT Protocol client document; nil when Bluesky is off.
func (s *Service) BlueskyClientMetadata() map[string]any {
	p, ok := s.providers[ProviderBluesky].(blueskyProvider)
	if !ok || !p.Enabled() {
		return nil
	}
	name := s.cfg.InstanceName
	if name == "" {
		name = "Strafe"
	}
	return p.ClientMetadata(name, s.cfg.WebURL)
}
