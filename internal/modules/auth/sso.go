package auth

import (
	"context"
	"errors"
	"strings"
	"time"
)

// What the single sign-on module (internal/modules/sso) needs from auth: a way to finish a
// sign-in whose identity the provider proved, a way to register an account without a
// password, and the step-up token its re-authentication hands out. sso imports auth, never
// the other way round.

// ErrSSORequired refuses a password sign-in, registration, password reset or email change
// on an instance where SSO is the only way in (SSO_MODE=required).
var ErrSSORequired = errors.New("this instance signs in with single sign-on")

// SSOStepUpPrefix starts every step-up token an SSO re-authentication hands out. The token
// goes wherever a password is asked for to confirm something (key backup, 2FA changes,
// account deletion), so none of those endpoints or their clients needed a second shape.
const SSOStepUpPrefix = "ssostep_"

// SSOStepUpVerifier reports whether token is a live step-up token for userID.
type SSOStepUpVerifier func(ctx context.Context, userID int64, token string) (bool, error)

// ssoStepUp is set once at startup by the sso module's route setup (SetSSOStepUpVerifier).
// nil when SSO is off: then a password that happens to start with the prefix is simply
// compared as a password.
var ssoStepUp SSOStepUpVerifier

// SetSSOStepUpVerifier installs the step-up token check every password re-check consults.
func SetSSOStepUpVerifier(v SSOStepUpVerifier) { ssoStepUp = v }

// ExternalRegisterInput is an SSO registration: the provider vouched for the email (it is
// stored verified) and admitted the person, so there is no password, captcha or invite.
type ExternalRegisterInput struct {
	Email       string
	Username    string
	DateOfBirth time.Time
	// Claim ties the provider's identity to the id the account is about to get, once nothing
	// but storing it is left to do; an error means no account is created. The other order
	// left an account nobody could sign in to whenever the identity turned out to be taken.
	Claim func(ctx context.Context, userID int64) error
	// Release gives the identity back when the account was not created after all.
	Release func(ctx context.Context, userID int64)
}

// SSOBackend is implemented by the service NewService returns.
type SSOBackend interface {
	// SignInExternal is Login after the password: the ban check, the account's own second
	// factor (an MFA challenge, as from Login), then a session.
	SignInExternal(ctx context.Context, u *User, ip, userAgent string) (*LoginResult, error)
	// RegisterExternal is Register without a password: either an account that holds its
	// identity comes out of it, or no account at all.
	RegisterExternal(ctx context.Context, in ExternalRegisterInput) (*User, error)
	// LoginLinkingSSO is Login for a person who has just proven an SSO identity and is
	// signing in with their password to link it: on an SSO-only instance it is the one
	// password sign-in a non-administrator may make. The caller checked the link ticket.
	LoginLinkingSSO(ctx context.Context, email, password, ip, userAgent string) (*LoginResult, error)
}

func (s *service) SignInExternal(ctx context.Context, u *User, ip, userAgent string) (*LoginResult, error) {
	if u == nil || u.IsRemote() || u.Bot || u.System {
		return nil, ErrInvalidCredentials
	}
	return s.afterPassword(ctx, u, ip, userAgent, true)
}

func (s *service) RegisterExternal(ctx context.Context, in ExternalRegisterInput) (*User, error) {
	return s.register(ctx, RegisterInput{Email: in.Email, Username: in.Username, DateOfBirth: in.DateOfBirth}, &in)
}

func (s *service) LoginLinkingSSO(ctx context.Context, email, password, ip, userAgent string) (*LoginResult, error) {
	return s.login(ctx, email, password, ip, userAgent, true)
}

// passwordSignInAllowed is the SSO_MODE=required rule for one account that has just given
// the right password: refused unless the account is an instance administrator, who keeps a
// password so a provider outage cannot lock the operator out of their own instance.
func (s *service) passwordSignInAllowed(ctx context.Context, userID int64) (bool, error) {
	if !s.cfg.SSO.Required() {
		return true, nil
	}
	for _, id := range s.cfg.Flags.InstanceAdmins {
		if id == userID {
			return true, nil
		}
	}
	if a, ok := s.gate.(interface {
		IsAdmin(ctx context.Context, userID int64) (bool, error)
	}); ok {
		return a.IsAdmin(ctx, userID)
	}
	return false, nil
}

// checkSSOStepUp is the token half of a password re-check. ok is true only for a live token
// of this account; any other value is compared as a password by the caller.
func checkSSOStepUp(ctx context.Context, userID int64, password string) (bool, error) {
	if ssoStepUp == nil || !strings.HasPrefix(password, SSOStepUpPrefix) {
		return false, nil
	}
	return ssoStepUp(ctx, userID, password)
}
