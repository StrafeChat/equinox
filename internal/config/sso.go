package config

import (
	"errors"
	"net/url"
	"strings"
)

// SSO modes. Off is the default; optional puts a "Continue with ..." button beside the
// password form; required makes it the only way in (instance administrators keep their
// password, so a broken provider cannot lock the operator out).
const (
	SSOModeOff      = "off"
	SSOModeOptional = "optional"
	SSOModeRequired = "required"
)

// SSOConfig is single sign-on through the operator's own OpenID Connect provider
// (internal/modules/sso). Everything comes from the environment, the secret included; none of
// it is stored. ClientSecret is never logged or sent anywhere but the provider's token
// endpoint.
type SSOConfig struct {
	Mode string
	// Issuer is the provider's issuer URL; discovery reads
	// <Issuer>/.well-known/openid-configuration.
	Issuer       string
	ClientID     string
	ClientSecret string
	Scopes       []string
	// ButtonLabel is the text of the sign-in button ("Continue with Acme").
	ButtonLabel string
	// AutoRegister lets a first SSO sign-in create an account (after a "finish creating your
	// account" step). Without it only accounts already linked can sign in this way.
	AutoRegister bool
	// AllowedEmailDomains, when set, is the only email domains that may sign in or register
	// through SSO (a domain covers its subdomains).
	AllowedEmailDomains []string
	// LinkVerifiedEmail links an existing account to an SSO identity whose verified email
	// matches it, without the account's password. Off by default: it trusts the provider's
	// email claims with every existing account.
	LinkVerifiedEmail bool
	// AssumeEmailVerified treats a provider email without an email_verified claim as verified,
	// for providers that never send the claim (Entra ID). The operator vouches for it.
	AssumeEmailVerified bool
}

// Enabled reports whether SSO sign-in is offered at all.
func (c SSOConfig) Enabled() bool { return c.Mode == SSOModeOptional || c.Mode == SSOModeRequired }

// Required reports whether SSO is the only way to sign in (instance administrators aside).
func (c SSOConfig) Required() bool { return c.Mode == SSOModeRequired }

func loadSSOConfig() SSOConfig {
	env := func(k string) string { return strings.TrimSpace(getEnvString(k, "")) }
	mode := strings.ToLower(env("SSO_MODE"))
	if mode == "" {
		mode = SSOModeOff
	}
	scopes := strings.Fields(strings.ReplaceAll(env("SSO_SCOPES"), ",", " "))
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}
	hasOpenID := false
	for _, s := range scopes {
		if s == "openid" {
			hasOpenID = true
		}
	}
	if !hasOpenID {
		scopes = append([]string{"openid"}, scopes...)
	}
	return SSOConfig{
		Mode: mode,
		// Exactly as given: discovery requires the provider's issuer to match it character for
		// character, and some providers' issuers end in a slash (authentik) while others don't.
		Issuer:              env("SSO_ISSUER"),
		ClientID:            env("SSO_CLIENT_ID"),
		ClientSecret:        env("SSO_CLIENT_SECRET"),
		Scopes:              scopes,
		ButtonLabel:         firstNonEmpty(env("SSO_BUTTON_LABEL"), "Continue with single sign-on"),
		AutoRegister:        getEnvBool("SSO_AUTO_REGISTER", true),
		AllowedEmailDomains: cleanDomains(getEnvArray("SSO_ALLOWED_EMAIL_DOMAINS", nil)),
		LinkVerifiedEmail:   getEnvBool("SSO_LINK_VERIFIED_EMAIL", false),
		AssumeEmailVerified: getEnvBool("SSO_ASSUME_EMAIL_VERIFIED", false),
	}
}

// validateSSO refuses to boot a half-configured provider rather than showing a button that
// can never work. The issuer must be https; plain http is accepted only for a provider on
// this machine (development). Private network addresses are fine: the URL is the operator's
// own configuration, not something a user supplied.
func validateSSO(c SSOConfig, webURL string) error {
	switch c.Mode {
	case SSOModeOff, "":
		return nil
	case SSOModeOptional, SSOModeRequired:
	default:
		return errors.New("SSO_MODE must be off, optional or required")
	}
	if c.Issuer == "" || c.ClientID == "" {
		return errors.New("SSO_MODE=" + c.Mode + " needs SSO_ISSUER and SSO_CLIENT_ID (and usually SSO_CLIENT_SECRET)")
	}
	u, err := url.Parse(c.Issuer)
	if err != nil || u.Host == "" {
		return errors.New("SSO_ISSUER must be a URL, e.g. https://auth.example.org/application/o/strafe/")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return errors.New("SSO_ISSUER must be https:// (http:// only for a provider on localhost)")
	}
	if webURL == "" {
		return errors.New("SSO needs WEB_URL: the provider sends people back to <WEB_URL>/auth/sso/callback")
	}
	return nil
}

func isLoopbackHost(h string) bool {
	h = strings.ToLower(h)
	return h == "localhost" || h == "127.0.0.1" || h == "::1" || strings.HasSuffix(h, ".localhost")
}
