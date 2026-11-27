// Package connections is connections: verified links from a Strafe account to an identity
// elsewhere - a domain, a fediverse account, a Bluesky handle, a GitHub or Discord account -
// shown on the owner's profile to whom they choose. Strafe's take on Discord's connections
// (.worktrees/connections-spec): the proof providers (domain, fediverse, Bluesky) need nothing
// from the operator; the OAuth ones (GitHub, Discord) are the operator's own apps and are simply
// not offered when unconfigured. No third-party token outlives a verification.
//
// A local account's connections live here. A remote account's are asked of its home instance
// when someone opens its profile (POST /federation/v1/users/connections), which applies its
// own visibility rules for that viewer; peers keep no copies.
package connections

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Providers.
const (
	ProviderDomain    = "domain"
	ProviderFediverse = "fediverse"
	ProviderBluesky   = "bluesky"
	ProviderGitHub    = "github"
	ProviderDiscord   = "discord"
)

// Verification methods, as stored.
const (
	MethodDNS     = "dns"     // a TXT record
	MethodHTTPS   = "https"   // a file on the domain
	MethodProfile = "profile" // the account's Strafe address on its fediverse profile
	MethodOAuth   = "oauth"   // signed in with the provider (GitHub, Discord)
	MethodATProto = "atproto" // AT Protocol OAuth (Bluesky)
)

// Visibility is who may see a connection. The levels nest: friends see friends' and up, people
// sharing a space with the owner see spaces' and up (friends included), everyone sees everyone's.
type Visibility string

const (
	VisibilityMe       Visibility = "me"
	VisibilityFriends  Visibility = "friends"
	VisibilitySpaces   Visibility = "spaces"
	VisibilityEveryone Visibility = "everyone"
)

// Valid reports whether v is one of the four levels.
func (v Visibility) Valid() bool {
	switch v {
	case VisibilityMe, VisibilityFriends, VisibilitySpaces, VisibilityEveryone:
		return true
	}
	return false
}

// Statuses.
const (
	StatusVerified   = "verified"
	StatusUnverified = "unverified"
)

// Limits.
const (
	MaxPerAccount = 20
	// MissesToUnverify is how many re-checks in a row must find no proof before a connection is
	// marked unverified (one miss can be a DNS hiccup or a host being down).
	MissesToUnverify = 2
)

// Connection is one row of user_connections.
type Connection struct {
	UserID     int64      `db:"user_id"`
	Provider   string     `db:"provider"`
	ExternalID string     `db:"external_id"`
	Name       string     `db:"name"`
	URL        string     `db:"url"`
	Method     string     `db:"method"`
	Status     string     `db:"status"`
	Visibility Visibility `db:"visibility"`
	Position   int        `db:"position"`
	Proof      string     `db:"proof"`
	Misses     int        `db:"misses"`
	VerifiedAt time.Time  `db:"verified_at"`
	CheckedAt  time.Time  `db:"checked_at"`
	CreatedAt  time.Time  `db:"created_at"`
}

// Identity is what a verification proved: the account elsewhere.
type Identity struct {
	// ExternalID is the stable id there (a numeric id, a DID, an actor URL, the domain).
	ExternalID string
	// Name is what people read: "octocat", "@alice@mastodon.social", "alice.bsky.social".
	Name string
	// URL is the account's page there, or "".
	URL string
	// Method is how it was proved (Method*).
	Method string
	// Proof is a public proof token a re-check looks for, or "".
	Proof string
}

// Instructions is what the owner has to publish for a proof provider.
type Instructions struct {
	// Domain: the TXT record, or the file and its content.
	DNSName   string `json:"dns_name,omitempty"`
	DNSValue  string `json:"dns_value,omitempty"`
	HTTPSURL  string `json:"https_url,omitempty"`
	HTTPSBody string `json:"https_body,omitempty"`
	// Fediverse: the address to put in a profile field (or the bio).
	Address string `json:"address,omitempty"`
}

// Provider is one kind of connection.
type Provider interface {
	ID() string
	// Enabled reports whether this instance offers it (an OAuth provider needs its app).
	Enabled() bool
	// Normalize checks and canonicalises what the owner typed ("" for providers that take
	// nothing, such as the OAuth ones).
	Normalize(input string) (string, error)
}

// ProofProvider proves an identity from something the owner publishes.
type ProofProvider interface {
	Provider
	// Instructions is what to publish for identifier, given the challenge token.
	Instructions(identifier, token string, owner *auth.User) Instructions
	// Check looks for the proof and returns the identity it proves.
	Check(ctx context.Context, identifier, token string, owner *auth.User) (*Identity, error)
	// Recheck reports whether a verified connection's proof is still there. A non-nil error
	// is "couldn't tell" (the host was down): it counts as neither.
	Recheck(ctx context.Context, conn *Connection, owner *auth.User) (bool, error)
}

// OAuthProvider proves an identity by signing in with the provider.
type OAuthProvider interface {
	Provider
	// Authorize prepares the challenge (PKCE, endpoints, keys) and returns where to send the
	// browser.
	Authorize(ctx context.Context, ch *Challenge) (string, error)
	// Exchange turns the callback's query into the identity, dropping every token.
	Exchange(ctx context.Context, ch *Challenge, query url.Values) (*Identity, error)
}

// Errors. The handler maps each to a status and a stable code (handler.go, fail).
var (
	ErrUnknownProvider   = errors.New("unknown connection provider")
	ErrProviderDisabled  = errors.New("this instance does not offer that connection")
	ErrInvalidIdentifier = errors.New("that isn't a valid identifier for this connection")
	ErrClaimed           = errors.New("another account on this instance already has that connection")
	ErrLimit             = errors.New("this account has as many connections as it may")
	ErrChallengeExpired  = errors.New("this verification expired; start again")
	ErrUnknownConnection = errors.New("unknown connection")
	ErrNotProofProvider  = errors.New("this connection is verified by signing in, not by a proof")
	ErrPublicPageOff     = errors.New("no such page")
	ErrRemoteUnavailable = errors.New("the account's home instance can't be reached")
	ErrDenied            = errors.New("the sign-in was cancelled or refused")
)

// ProofError is a proof that wasn't found (422 proof_not_found), with a short code for why.
type ProofError struct {
	// Reason: not_found (no proof there), unreachable (couldn't fetch), signed_fetch (the
	// fediverse server requires signed requests), mismatch (it names another account).
	Reason string
}

func (e *ProofError) Error() string { return "the proof wasn't found (" + e.Reason + ")" }
