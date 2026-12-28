package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Installer is what the `bot` and `spaces.join` scopes need from the spaces module. The
// spaces service implements it; it is injected so this package never constructs one.
type Installer interface {
	BotInstallTargets(ctx context.Context, userID int64, bot *auth.User) ([]spaces.InstallTarget, error)
	InstallBot(ctx context.Context, actorID, spaceID, botUserID, permissions int64) (granted int64, err error)
	AddMemberViaOAuth(ctx context.Context, actorID, spaceID, userID int64) (added bool, err error)
	InstallRemoteBot(ctx context.Context, actorID, spaceID int64, bot *auth.User, appID, permissions int64) (granted int64, err error)
}

// RemoteApps finds a public bot application on another instance (federation.Service).
type RemoteApps interface {
	RemoteApplication(ctx context.Context, domain string, appID int64) (*applications.Application, *auth.User, error)
}

type Service struct {
	repo      Repository
	apps      applications.Repository
	users     auth.UserRepository
	installer Installer
	// remote reads applications of other instances; nil when this one does not federate.
	remote RemoteApps
	// bans: an access token acts for its user, so an instance ban on that user ends it.
	bans auth.BanChecker
}

func NewService(repo Repository, apps applications.Repository, users auth.UserRepository) *Service {
	return &Service{repo: repo, apps: apps, users: users}
}

// SetBanChecker makes instance bans apply to OAuth2 access tokens (see ResolveToken).
func (s *Service) SetBanChecker(b auth.BanChecker) { s.bans = b }

// SetInstaller wires the spaces service in; without it the `bot` and `spaces.join` scopes
// are refused as invalid_scope.
func (s *Service) SetInstaller(i Installer) { s.installer = i }

// SetRemoteApps lets people here add bots that live on other instances.
func (s *Service) SetRemoteApps(r RemoteApps) { s.remote = r }

// ClientRef names an application: its client id, and the instance it lives on when that is
// another one ("" here). Written `id` or `id@domain`, as an invite code is.
type ClientRef struct {
	ID     int64
	Domain string
}

var clientDomainRe = regexp.MustCompile(`^[a-z0-9.\-]{1,253}(?::\d{1,5})?$`)

// ParseClientRef reads a client_id parameter; self is this instance's own domain.
func ParseClientRef(raw, self string) (ClientRef, error) {
	rawID, domain, remote := strings.Cut(strings.TrimSpace(raw), "@")
	v, err := id.Parse(rawID)
	if err != nil {
		return ClientRef{}, ErrInvalidClient
	}
	domain = strings.ToLower(domain)
	if remote && !clientDomainRe.MatchString(domain) {
		return ClientRef{}, ErrInvalidClient
	}
	if domain == strings.ToLower(self) {
		domain = ""
	}
	return ClientRef{ID: v, Domain: domain}, nil
}

// request is a validated authorize request: the client, the parsed scopes, and - when
// `bot` is among them - the bot account and the requested permission bits.
type request struct {
	App         *applications.Application
	Scopes      []string
	Bot         *auth.User
	Permissions int64
	RedirectURI string
	// Domain is the instance the application lives on when it is another one.
	Domain string
}

func (r *request) wantsBot() bool { return HasScope(r.Scopes, ScopeBot) }

// botOnly is Discord's "just add my bot" shape: scope=bot and nothing else. It is the one
// request that needs no redirect_uri (there is no code to deliver) and issues no token.
func (r *request) botOnly() bool { return len(r.Scopes) == 1 && r.Scopes[0] == ScopeBot }

// validateRequest checks the client, redirect and scopes common to authorize and exchange.
// userID is who is consenting, for the private-bot rule.
func (s *Service) validateRequest(ctx context.Context, userID int64, client ClientRef, redirectURI, rawScope string, perms int64) (*request, error) {
	if client.Domain != "" {
		return s.validateRemoteRequest(ctx, client, redirectURI, rawScope, perms)
	}
	clientID := client.ID
	app, err := s.apps.GetByID(ctx, clientID)
	if err != nil {
		return nil, err
	}
	if app == nil {
		return nil, ErrInvalidClient
	}
	scopes, err := parseScopes(rawScope)
	if err != nil {
		return nil, err
	}
	req := &request{App: app, Scopes: scopes, RedirectURI: strings.TrimSpace(redirectURI)}
	if req.wantsBot() || HasScope(scopes, ScopeSpacesJoin) {
		if s.installer == nil {
			return nil, ErrInvalidScope
		}
	}
	if req.wantsBot() {
		if !app.HasBot() {
			return nil, ErrNoBot
		}
		if !app.BotPublic && app.OwnerID != userID {
			return nil, ErrBotPrivate
		}
		bot, err := s.users.GetByID(ctx, app.BotUserID)
		if err != nil {
			return nil, err
		}
		if bot == nil {
			return nil, ErrNoBot
		}
		req.Bot = bot
		req.Permissions = perms & permissions.AllSpace
	}
	if req.RedirectURI == "" {
		if !req.botOnly() {
			return nil, ErrInvalidRedirect
		}
	} else if !redirectAllowed(app.RedirectURIs, req.RedirectURI) {
		return nil, ErrInvalidRedirect
	}
	return req, nil
}

// validateRemoteRequest is validateRequest for an application of another instance. Only its
// bot can be added from here: signing in with an application is between the person's own
// instance and the application registered on it, so there is no code, redirect or token.
func (s *Service) validateRemoteRequest(ctx context.Context, client ClientRef, redirectURI, rawScope string, perms int64) (*request, error) {
	scopes, err := parseScopes(rawScope)
	if err != nil {
		return nil, err
	}
	req := &request{Scopes: scopes, Domain: client.Domain}
	if !req.botOnly() || strings.TrimSpace(redirectURI) != "" {
		return nil, ErrRemoteBotOnly
	}
	if s.remote == nil || s.installer == nil {
		return nil, spaces.ErrFederationOff
	}
	req.App, req.Bot, err = s.remote.RemoteApplication(ctx, client.Domain, client.ID)
	if err != nil {
		return nil, err
	}
	req.Permissions = perms & permissions.AllSpace
	return req, nil
}

// AuthorizeView backs the consent screen: the app, the scopes it asks for and, for a bot
// install, the bot plus the spaces this user could add it to.
type AuthorizeView struct {
	App         *applications.Application
	Scopes      []string
	Bot         *auth.User
	Permissions int64
	Targets     []spaces.InstallTarget
	// Domain is set for an application of another instance.
	Domain string
}

func (s *Service) AuthorizeInfo(ctx context.Context, userID int64, client ClientRef, redirectURI, rawScope string, requested *int64) (*AuthorizeView, error) {
	var perms int64
	if requested != nil {
		perms = *requested
	}
	req, err := s.validateRequest(ctx, userID, client, redirectURI, rawScope, perms)
	if err != nil {
		return nil, err
	}
	view := &AuthorizeView{App: req.App, Scopes: req.Scopes, Bot: req.Bot, Permissions: req.Permissions, Domain: req.Domain}
	// A bot link that omits permissions (its profile's "Add to Space", Discover, a bare link)
	// asks for what the developer set as the bot's default install permissions. Only the
	// consent screen's suggestion: the approval still grants exactly what the person ticks.
	if view.Bot != nil && requested == nil && req.App != nil {
		view.Permissions = req.App.InstallPermissions & permissions.AllSpace
	}
	if req.wantsBot() {
		if req.Domain == "" {
			req.App.About = applications.AboutOf(ctx, s.users, req.App, req.Bot)
		}
		targets, err := s.installer.BotInstallTargets(ctx, userID, req.Bot)
		if err != nil {
			return nil, err
		}
		view.Targets = targets
	}
	return view, nil
}

// AuthorizeResult is what a consent produced: a single-use code (unless the request was a
// bare bot install) and, when a bot was added, where and with what.
type AuthorizeResult struct {
	Code        string
	SpaceID     int64
	Permissions int64
	Installed   bool
}

// Authorize records the user's consent: installs the bot when asked to, then returns the
// code for the redirect.
func (s *Service) Authorize(ctx context.Context, userID int64, client ClientRef, redirectURI, rawScope string, spaceID, perms int64, codeChallenge, codeChallengeMethod string) (*AuthorizeResult, error) {
	// PKCE (RFC 7636) is optional per request but, when used, only S256 is accepted:
	// "plain" offers nothing a stolen code could not replay. Checked first so a malformed
	// challenge never installs a bot or records consent.
	codeChallenge = strings.TrimSpace(codeChallenge)
	codeChallengeMethod = strings.ToUpper(strings.TrimSpace(codeChallengeMethod))
	if codeChallenge != "" {
		if codeChallengeMethod != "S256" || !validPKCEString(codeChallenge) {
			return nil, ErrInvalidBody
		}
	} else {
		codeChallengeMethod = ""
	}
	req, err := s.validateRequest(ctx, userID, client, redirectURI, rawScope, perms)
	if err != nil {
		return nil, err
	}
	res := &AuthorizeResult{}
	if req.wantsBot() {
		if spaceID == 0 {
			return nil, ErrNoSpace
		}
		var granted int64
		if req.Domain != "" {
			granted, err = s.installer.InstallRemoteBot(ctx, userID, spaceID, req.Bot, req.App.ID, req.Permissions)
		} else {
			granted, err = s.installer.InstallBot(ctx, userID, spaceID, req.Bot.ID, req.Permissions)
		}
		if err != nil {
			return nil, err
		}
		res.SpaceID = spaceID
		res.Permissions = granted
		res.Installed = true
	}
	if req.botOnly() && req.RedirectURI == "" {
		return res, nil
	}
	code, codeHash := newToken()
	if err := s.repo.SaveCode(ctx, codeHash, codeRow{
		UserID: userID, ApplicationID: client.ID, Scopes: req.Scopes, RedirectURI: req.RedirectURI, CreatedAt: time.Now().UTC(),
		CodeChallenge: codeChallenge, CodeChallengeMethod: codeChallengeMethod,
	}); err != nil {
		return nil, err
	}
	res.Code = code
	return res, nil
}

// TokenResult is the token endpoint's response.
type TokenResult struct {
	AccessToken  string
	RefreshToken string
	Scopes       []string
	ExpiresIn    int
}

// Exchange trades an authorization code for tokens. The client authenticates with its id and
// secret; the code must match the client and redirect it was issued for.
func (s *Service) Exchange(ctx context.Context, clientID int64, clientSecret, rawCode, redirectURI, codeVerifier string) (*TokenResult, error) {
	app, err := s.authClient(ctx, clientID, clientSecret)
	if err != nil {
		return nil, err
	}
	code, err := s.repo.TakeCode(ctx, hashToken(rawCode))
	if err != nil {
		return nil, err
	}
	if code == nil || code.ApplicationID != app.ID || code.RedirectURI != strings.TrimSpace(redirectURI) {
		return nil, ErrInvalidGrant
	}
	if time.Since(code.CreatedAt) > CodeTTL {
		return nil, ErrInvalidGrant
	}
	if code.CodeChallenge != "" {
		// The code was issued against a PKCE challenge: whoever redeems it must hold the
		// verifier, so a code intercepted on the redirect is useless by itself.
		codeVerifier = strings.TrimSpace(codeVerifier)
		if !validPKCEString(codeVerifier) {
			return nil, ErrInvalidGrant
		}
		sum := sha256.Sum256([]byte(codeVerifier))
		want := base64.RawURLEncoding.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(want), []byte(code.CodeChallenge)) != 1 {
			return nil, ErrInvalidGrant
		}
	}
	return s.issue(ctx, code.UserID, app.ID, code.Scopes, "")
}

// validPKCEString is RFC 7636's grammar for both the verifier and an S256 challenge:
// 43-128 characters from [A-Za-z0-9-._~].
func validPKCEString(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '.', ch == '_', ch == '~':
		default:
			return false
		}
	}
	return true
}

// Refresh mints a fresh token pair from a refresh token. The old pair is replaced.
func (s *Service) Refresh(ctx context.Context, clientID int64, clientSecret, rawRefresh string) (*TokenResult, error) {
	app, err := s.authClient(ctx, clientID, clientSecret)
	if err != nil {
		return nil, err
	}
	refreshHash := hashToken(rawRefresh)
	if refreshHash == "" {
		return nil, ErrInvalidGrant
	}
	oldHash, row, err := s.repo.FindByRefresh(ctx, refreshHash)
	if err != nil {
		return nil, err
	}
	if row == nil || oldHash == "" || row.ApplicationID != app.ID || row.RefreshHash != refreshHash ||
		!time.Now().Before(row.CreatedAt.Add(RefreshTTL)) {
		return nil, ErrInvalidGrant
	}
	return s.issue(ctx, row.UserID, app.ID, row.Scopes, oldHash)
}

// issue mints an access+refresh pair and records the grant. One live pair per (user,
// app): the pair a previous authorisation issued is invalidated, so "revoke" in the
// user's Authorized Apps always means the whole application, never just its newest token.
func (s *Service) issue(ctx context.Context, userID, appID int64, scopes []string, replacing string) (*TokenResult, error) {
	access, accessHash := newToken()
	refresh, refreshHash := newToken()
	now := time.Now().UTC()
	// Persist the pair first. Its secret is not returned, nor its access token
	// accepted, until the grant points at it. Index rows expire even if a
	// process stops here or the outcome of the grant write is unknown.
	if err := s.repo.SaveToken(ctx, accessHash, tokenRow{
		UserID: userID, ApplicationID: appID, Scopes: scopes, RefreshHash: refreshHash,
		ExpiresAt: now.Add(AccessTTL), CreatedAt: now,
	}); err != nil {
		return nil, err
	}
	for {
		prev := replacing
		if prev == "" {
			// A fresh consent can replace any existing grant. Refresh, on the
			// other hand, must never replace a different or revoked grant.
			var err error
			prev, err = s.repo.GrantTokenHash(ctx, userID, appID)
			if err != nil {
				return nil, err
			}
		}
		applied, err := s.repo.SwapGrant(ctx, userID, appID, prev, accessHash, scopes, now)
		if err != nil {
			return nil, err
		}
		if applied {
			if prev != "" {
				_ = s.repo.DeleteToken(ctx, prev) // no longer authoritative
			}
			return &TokenResult{AccessToken: access, RefreshToken: refresh, Scopes: scopes, ExpiresIn: int(AccessTTL.Seconds())}, nil
		}
		if replacing != "" {
			_ = s.repo.DeleteToken(ctx, accessHash)
			return nil, ErrInvalidGrant
		}
	}
}

// Revoke is RFC 7009: the client hands back an access or refresh token it holds and the
// whole pair dies. Unknown tokens are not an error (there is nothing left to revoke).
func (s *Service) Revoke(ctx context.Context, clientID int64, clientSecret, rawToken string) error {
	app, err := s.authClient(ctx, clientID, clientSecret)
	if err != nil {
		return err
	}
	h := hashToken(rawToken)
	if h == "" {
		return nil
	}
	tokenHash := h
	row, err := s.repo.ResolveToken(ctx, h)
	if err != nil {
		return err
	}
	if row == nil {
		tokenHash, row, err = s.repo.FindByRefresh(ctx, h)
		if err != nil || row == nil {
			return err
		}
	}
	if row.ApplicationID != app.ID {
		return nil
	}
	// Never revoke a newer authorization just because the older index row
	// still exists. Removal of the pointer invalidates both credentials.
	if _, err := s.repo.SwapGrant(ctx, row.UserID, app.ID, tokenHash, "", nil, time.Time{}); err != nil {
		return err
	}
	return s.repo.DeleteToken(ctx, tokenHash)
}

// TokenInfo describes a live access token: for GET /oauth2/@me.
type TokenInfo struct {
	App       *applications.Application
	Scopes    []string
	ExpiresAt time.Time
	User      *auth.User
}

func (s *Service) Introspect(ctx context.Context, rawToken string) (*TokenInfo, error) {
	h := hashToken(rawToken)
	if h == "" {
		return nil, ErrInvalidGrant
	}
	row, err := s.activeToken(ctx, h)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrInvalidGrant
	}
	app, err := s.apps.GetByID(ctx, row.ApplicationID)
	if err != nil {
		return nil, err
	}
	if app == nil {
		return nil, ErrInvalidClient
	}
	info := &TokenInfo{App: app, Scopes: row.Scopes, ExpiresAt: row.ExpiresAt}
	if HasScope(row.Scopes, ScopeIdentify) || HasScope(row.Scopes, ScopeEmail) {
		info.User, _ = s.users.GetByID(ctx, row.UserID)
	}
	return info, nil
}

// ResolveToken is the auth middleware's OAuthResolver: it returns the account and granted
// scopes for a valid, unexpired access token.
func (s *Service) ResolveToken(ctx context.Context, rawToken string) (*auth.User, []string, error) {
	u, row, err := s.resolveTokenRow(ctx, rawToken)
	if err != nil || u == nil || row == nil {
		return nil, nil, err
	}
	return u, row.Scopes, nil
}

func (s *Service) resolveTokenRow(ctx context.Context, rawToken string) (*auth.User, *tokenRow, error) {
	h := hashToken(rawToken)
	if h == "" {
		return nil, nil, nil
	}
	row, err := s.activeToken(ctx, h)
	if err != nil || row == nil {
		return nil, nil, err
	}
	if s.bans != nil {
		if banned, _, err := s.bans.BanReason(ctx, row.UserID); err != nil || banned {
			return nil, nil, err
		}
	}
	u, err := s.users.GetByID(ctx, row.UserID)
	if err != nil || u == nil {
		return nil, nil, err
	}
	// A token acts for its application too: once the application is deleted its tokens
	// stop working at once instead of living out their expiry. The dead row goes with it.
	app, err := s.apps.GetByID(ctx, row.ApplicationID)
	if err != nil {
		return nil, nil, err
	}
	if app == nil {
		_ = s.repo.DeleteToken(ctx, h)
		return nil, nil, nil
	}
	return u, row, nil
}

// A token row is only an index. Old or partially issued pairs must stop
// authorizing access even if a best-effort index cleanup was interrupted.
func (s *Service) activeToken(ctx context.Context, hash string) (*tokenRow, error) {
	row, err := s.repo.ResolveToken(ctx, hash)
	if err != nil || row == nil || !time.Now().Before(row.ExpiresAt) {
		return nil, err
	}
	current, err := s.repo.GrantTokenHash(ctx, row.UserID, row.ApplicationID)
	if err != nil || current != hash {
		return nil, err
	}
	return row, nil
}

// PurgeUser revokes every grant a deleted account gave (each grant's live access token and
// refresh index go with it). Grants *to* an application by other people sit in their own
// partitions and are refused by ResolveToken once the application is gone. Returns how many
// grants there were; the first error is returned after trying them all.
func (s *Service) PurgeUser(ctx context.Context, userID int64) (int, error) {
	grants, err := s.repo.ListGrants(ctx, userID)
	if err != nil {
		return 0, err
	}
	var firstErr error
	for _, g := range grants {
		if err := s.RevokeGrant(ctx, userID, g.ApplicationID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return len(grants), firstErr
}

// CountGrants is the deletion preview's "authorized apps" count.
func (s *Service) CountGrants(ctx context.Context, userID int64) (int, error) {
	grants, err := s.repo.ListGrants(ctx, userID)
	return len(grants), err
}

// GrantView is one row of the user's Authorized Apps: the grant plus the app it is for
// (nil when the application has since been deleted).
type GrantView struct {
	Grant Grant
	App   *applications.Application
}

func (s *Service) ListGrants(ctx context.Context, userID int64) ([]GrantView, error) {
	grants, err := s.repo.ListGrants(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]GrantView, 0, len(grants))
	for _, g := range grants {
		app, _ := s.apps.GetByID(ctx, g.ApplicationID)
		out = append(out, GrantView{Grant: g, App: app})
	}
	return out, nil
}

func (s *Service) RevokeGrant(ctx context.Context, userID, appID int64) error {
	for {
		current, err := s.repo.GrantTokenHash(ctx, userID, appID)
		if err != nil || current == "" {
			return err
		}
		applied, err := s.repo.SwapGrant(ctx, userID, appID, current, "", nil, time.Time{})
		if err != nil {
			return err
		}
		if applied {
			return s.repo.DeleteToken(ctx, current)
		}
		// A refresh won first; the account owner is revoking the grant,
		// not just the obsolete pair. Retry against the new live pair.
	}
}

// AddSpaceMember is the `spaces.join` scope in action: the caller (a bot with Create
// Invite in the space, typically) adds userID, who authorised it with an access token
// carrying spaces.join. Returns false when they were already a member.
func (s *Service) AddSpaceMember(ctx context.Context, actorID, spaceID, userID int64, rawAccessToken string) (bool, error) {
	if s.installer == nil {
		return false, ErrInvalidScope
	}
	u, row, err := s.resolveTokenRow(ctx, rawAccessToken)
	if err != nil {
		return false, err
	}
	// The access token must have been issued to the calling bot's application (a bot's user
	// id equals its application id), so another app cannot reuse a stolen spaces.join token.
	if u == nil || row == nil || u.ID != userID || row.ApplicationID != actorID || !HasScope(row.Scopes, ScopeSpacesJoin) {
		return false, ErrInvalidGrant
	}
	return s.installer.AddMemberViaOAuth(ctx, actorID, spaceID, userID)
}

// authClient verifies a client id + secret pair.
func (s *Service) authClient(ctx context.Context, clientID int64, clientSecret string) (*applications.Application, error) {
	app, err := s.apps.GetByID(ctx, clientID)
	if err != nil {
		return nil, err
	}
	if app == nil || app.SecretHash == "" {
		return nil, ErrInvalidClient
	}
	if subtle.ConstantTimeCompare([]byte(hashToken(clientSecret)), []byte(app.SecretHash)) != 1 {
		return nil, ErrInvalidClient
	}
	return app, nil
}

// ---- helpers ----

func parseScopes(raw string) ([]string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 || len(fields) > MaxScopes {
		return nil, ErrInvalidScope
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if !knownScope(f) {
			return nil, ErrInvalidScope
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out, nil
}

func redirectAllowed(allowed []string, uri string) bool {
	for _, a := range allowed {
		if a == uri {
			return true
		}
	}
	return false
}

func newToken() (raw, hash string) {
	b := make([]byte, TokenBytes)
	_, _ = rand.Read(b)
	raw = hex.EncodeToString(b)
	return raw, hashToken(raw)
}

func hashToken(raw string) string {
	b, err := hex.DecodeString(raw)
	if err != nil || len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// HasScope reports whether scopes contains want.
func HasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}
