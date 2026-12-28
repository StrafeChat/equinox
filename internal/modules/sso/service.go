// Package sso is sign-in through the instance's own OpenID Connect provider (SSO_MODE):
// authorization code with PKCE, state and nonce; the ID token verified against the provider's
// keys and cross-checked with userinfo; (issuer, subject) as the identity, claimed with a
// compare-and-set. See deploy/docs/SSO.md for operators and
// .worktrees/sso-spec/spec.md for the design.
//
// Every sign-in is bound to the client that started it: start hands out a random
// client_binding, its hash rides in the state, and completion must present it. A code and
// state phished out of someone, or planted in their browser, are useless anywhere else.
package sso

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

var (
	ErrDisabled         = errors.New("single sign-on is not enabled on this instance")
	ErrBadRequest       = errors.New("invalid single sign-on request")
	ErrStateInvalid     = errors.New("this sign-in link has expired or was already used, start again")
	ErrWrongAccount     = errors.New("this sign-in was started by a different account")
	ErrProvider         = errors.New("the single sign-on provider refused the sign-in")
	ErrEmailMissing     = errors.New("the single sign-on provider did not share a verified email address")
	ErrEmailDomain      = errors.New("accounts with this email domain may not sign in here")
	ErrNoAccount        = errors.New("no account on this instance uses this sign-in, and new accounts can't be created through it")
	ErrIdentityBlocked  = errors.New("this sign-in can no longer be used on this instance")
	ErrIdentityTaken    = errors.New("this sign-in is already linked to another account")
	ErrRegistering      = errors.New("an account for this sign-in is being created right now, try again in a minute")
	ErrAlreadyLinked    = errors.New("this account is already linked to a different sign-in, disconnect it first")
	ErrNotLinked        = errors.New("this account is not linked to single sign-on")
	ErrIdentityMismatch = errors.New("that is not the sign-in linked to this account")
	ErrUnlinkRequired   = errors.New("single sign-on is the only way to sign in here, so it can't be disconnected")
	ErrUnlinkNoPassword = errors.New("this account has no password, so single sign-on is its only way in: it can't be disconnected")
	ErrTicketInvalid    = errors.New("this step has expired, start again")
	ErrBirthdate        = auth.ErrBirthdate
)

const (
	stateTTL     = 10 * time.Minute
	ticketTTL    = 15 * time.Minute
	stepUpTTL    = 5 * time.Minute
	reauthMaxAge = 10 * time.Minute
	// How long an identity claimed for an account that is not there yet counts as one being
	// registered. Far longer than storing an account takes.
	registeringFor  = time.Minute
	clientWeb       = "web"
	clientMobile    = "mobile"
	clientDesktop   = "desktop"
	intentLogin     = "login"
	intentLink      = "link"
	intentReauth    = "reauth"
	stateKeyPrefix  = "state:"
	linkKeyPrefix   = "link:"
	regKeyPrefix    = "register:"
	stepUpKeyPrefix = "stepup:"
)

// Users is what the module reads about accounts: the auth repository.
type Users interface {
	GetByID(ctx context.Context, id int64) (*auth.User, error)
	GetByEmail(ctx context.Context, email string) (*auth.User, error)
	UsernameTaken(ctx context.Context, username string) (bool, error)
}

type Service struct {
	cfg      config.SSOConfig
	webURL   string
	prov     *provider
	repo     Repository
	store    Store
	users    Users
	accounts auth.SSOBackend
	now      func() time.Time
}

// NewService wires the module. accounts is the auth service (it implements auth.SSOBackend).
func NewService(cfg *config.Config, repo Repository, store Store, users Users, accounts auth.SSOBackend, httpClient *http.Client) *Service {
	return &Service{
		cfg:      cfg.SSO,
		webURL:   cfg.App.WebURL,
		prov:     newProvider(cfg.SSO, cfg.App.WebURL, httpClient),
		repo:     repo,
		store:    store,
		users:    users,
		accounts: accounts,
		now:      time.Now,
	}
}

func (s *Service) Enabled() bool { return s != nil && s.cfg.Enabled() }

// RedirectURI is what the operator registers at the provider.
func (s *Service) RedirectURI() string { return s.webURL + "/auth/sso/callback" }

// --------------------------------------------------------------------------- start ----

// StartInput is the body of POST /auth/sso/start and /users/@me/sso/start.
type StartInput struct {
	Client       string `json:"client"`
	LoopbackPort int    `json:"loopback_port"`
	Intent       string `json:"intent"`
}

// StartResult is what the client needs to send the person to the provider.
type StartResult struct {
	AuthorizationURL string `json:"authorization_url"`
	State            string `json:"state"`
	ClientBinding    string `json:"client_binding"`
}

// pending is a sign-in between start and complete.
type pending struct {
	Verifier    string `json:"v"`
	Nonce       string `json:"n"`
	BindingHash string `json:"b"`
	Client      string `json:"c"`
	Intent      string `json:"i"`
	UserID      int64  `json:"u,omitempty"`
}

// Start begins a sign-in. userID is the session's account for link and reauth, 0 for login.
//
// The state is "<client>.<intent>.<port>.<random>" (w|m|d, l|k|r): the web callback page reads
// the first three to know where to forward the code (the web client itself, the mobile app's
// strafe:// link, or the desktop app's loopback port) and which endpoint finishes it. Changing
// them only sends the code somewhere that cannot finish it: the server looks the state up and
// checks the binding.
func (s *Service) Start(ctx context.Context, in StartInput, userID int64) (*StartResult, error) {
	if !s.Enabled() {
		return nil, ErrDisabled
	}
	var c string
	switch in.Client {
	case clientWeb:
		c = "w"
	case clientMobile:
		c = "m"
	case clientDesktop:
		c = "d"
		if in.LoopbackPort < 1024 || in.LoopbackPort > 65535 {
			return nil, ErrBadRequest
		}
	default:
		return nil, ErrBadRequest
	}
	if in.Client != clientDesktop {
		in.LoopbackPort = 0
	}
	if in.Intent == "" {
		in.Intent = intentLogin
	}
	var i string
	switch in.Intent {
	case intentLogin:
		i = "l"
		userID = 0
	case intentLink:
		i = "k"
	case intentReauth:
		i = "r"
	default:
		return nil, ErrBadRequest
	}
	if in.Intent != intentLogin && userID == 0 {
		return nil, ErrBadRequest
	}
	op, _, err := s.prov.get(ctx)
	if err != nil {
		return nil, err
	}
	binding, nonce, random := randomHex(32), randomHex(16), randomHex(24)
	verifier := oauth2.GenerateVerifier()
	state := fmt.Sprintf("%s.%s.%d.%s", c, i, in.LoopbackPort, random)
	rec := pending{Verifier: verifier, Nonce: nonce, BindingHash: hashHex(binding), Client: in.Client, Intent: in.Intent, UserID: userID}
	raw, _ := json.Marshal(rec)
	if err := s.store.Put(ctx, stateKeyPrefix+state, raw, stateTTL); err != nil {
		return nil, err
	}
	opts := []oauth2.AuthCodeOption{oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)}
	if in.Intent == intentReauth {
		// A deliberate re-authentication: the provider asks again even if the person is
		// signed in there, and says when they did (auth_time, checked on completion).
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	return &StartResult{
		AuthorizationURL: s.prov.oauth2Config(op).AuthCodeURL(state, opts...),
		State:            state,
		ClientBinding:    binding,
	}, nil
}

// ----------------------------------------------------------------------- complete ----

// CompleteInput is the body of POST /auth/sso/complete and /users/@me/sso/complete.
type CompleteInput struct {
	Code          string `json:"code"`
	State         string `json:"state"`
	ClientBinding string `json:"client_binding"`
}

// Outcome kinds of a completed sign-in.
const (
	OutcomeSession  = "session"
	OutcomeMFA      = "mfa"
	OutcomeRegister = "register"
	OutcomeLink     = "link_required"
	OutcomeLinked   = "linked"
	OutcomeStepUp   = "step_up"
)

// Outcome is what a completed provider round trip led to.
type Outcome struct {
	Kind string
	// Login is set for OutcomeSession and OutcomeMFA.
	Login *auth.LoginResult
	// Ticket is the registration ticket (OutcomeRegister), link ticket (OutcomeLink) or
	// step-up token (OutcomeStepUp).
	Ticket            string
	Email             string
	SuggestedUsername string
	LinkedAt          time.Time
}

// claims is what the module reads from the ID token and userinfo.
type claims struct {
	Subject           string `json:"sub"`
	Email             string `json:"email"`
	EmailVerified     *bool  `json:"email_verified"`
	PreferredUsername string `json:"preferred_username"`
	Nickname          string `json:"nickname"`
	Name              string `json:"name"`
	AuthTime          int64  `json:"auth_time"`
}

// verified is the checked identity of one provider round trip.
type verified struct {
	issuer, subject, email string
	suggestions            []string
}

// Complete finishes a provider round trip. sessionUserID is 0 on the sign-in route and the
// session's account on the /users/@me route; a login state is only finished on the first and
// a link or reauth state only on the second, by the account that started it.
func (s *Service) Complete(ctx context.Context, in CompleteInput, sessionUserID int64, ip, userAgent string) (*Outcome, error) {
	if !s.Enabled() {
		return nil, ErrDisabled
	}
	if in.Code == "" || in.State == "" || in.ClientBinding == "" || len(in.State) > 200 || len(in.Code) > 4096 {
		return nil, ErrBadRequest
	}
	// Taken, not read: a state finishes one sign-in at most, whatever happens next.
	raw, err := s.store.Take(ctx, stateKeyPrefix+in.State)
	if err != nil {
		return nil, err
	}
	var rec pending
	if raw == nil || json.Unmarshal(raw, &rec) != nil {
		return nil, ErrStateInvalid
	}
	if subtle.ConstantTimeCompare([]byte(hashHex(in.ClientBinding)), []byte(rec.BindingHash)) != 1 {
		return nil, ErrStateInvalid
	}
	if (rec.Intent == intentLogin) != (sessionUserID == 0) || (rec.Intent != intentLogin && rec.UserID != sessionUserID) {
		return nil, ErrWrongAccount
	}
	v, err := s.exchange(ctx, in.Code, rec)
	if err != nil {
		return nil, err
	}
	switch rec.Intent {
	case intentReauth:
		return s.completeReauth(ctx, v, rec.UserID)
	case intentLink:
		ident, err := s.link(ctx, v, rec.UserID)
		if err != nil {
			return nil, err
		}
		return &Outcome{Kind: OutcomeLinked, LinkedAt: ident.LinkedAt}, nil
	}
	return s.completeLogin(ctx, v, ip, userAgent)
}

// exchange trades the code for tokens and checks everything the module relies on.
func (s *Service) exchange(ctx context.Context, code string, rec pending) (*verified, error) {
	op, idv, err := s.prov.get(ctx)
	if err != nil {
		return nil, err
	}
	pctx := s.prov.ctx(ctx)
	tok, err := s.prov.oauth2Config(op).Exchange(pctx, code, oauth2.VerifierOption(rec.Verifier))
	if err != nil {
		logger.Info("sso", "code exchange failed: %v", err)
		return nil, ErrProvider
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		logger.Info("sso", "token response without an id_token")
		return nil, ErrProvider
	}
	idt, err := idv.Verify(pctx, rawID)
	if err != nil {
		logger.Info("sso", "id token rejected: %v", err)
		return nil, ErrProvider
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(rec.Nonce)) != 1 {
		return nil, ErrProvider
	}
	var c claims
	if err := idt.Claims(&c); err != nil || c.Subject == "" || c.Subject != idt.Subject {
		return nil, ErrProvider
	}
	if rec.Intent == intentReauth && c.AuthTime > 0 && s.now().Sub(time.Unix(c.AuthTime, 0)) > reauthMaxAge {
		// The provider was asked to sign the person in again and says it did not.
		logger.Info("sso", "re-authentication answered with an old sign-in")
		return nil, ErrProvider
	}
	// userinfo, when the provider has one, must agree on who this is; it fills in the email
	// for providers that keep it out of the ID token.
	if op.UserInfoEndpoint() != "" {
		ui, err := op.UserInfo(pctx, oauth2.StaticTokenSource(tok))
		if err != nil {
			logger.Info("sso", "userinfo failed: %v", err)
			return nil, ErrProvider
		}
		var u claims
		if err := ui.Claims(&u); err != nil || u.Subject != c.Subject {
			logger.Info("sso", "userinfo disagrees with the id token on the subject")
			return nil, ErrProvider
		}
		if c.Email != "" && u.Email != "" && !strings.EqualFold(c.Email, u.Email) {
			logger.Info("sso", "userinfo disagrees with the id token on the email")
			return nil, ErrProvider
		}
		if c.Email == "" {
			c.Email, c.EmailVerified = u.Email, u.EmailVerified
		} else if c.EmailVerified == nil {
			c.EmailVerified = u.EmailVerified
		}
		if c.PreferredUsername == "" {
			c.PreferredUsername = u.PreferredUsername
		}
		if c.Name == "" {
			c.Name = u.Name
		}
	}
	email, err := auth.NormalizeEmail(c.Email)
	verifiedEmail := c.EmailVerified != nil && *c.EmailVerified || c.EmailVerified == nil && s.cfg.AssumeEmailVerified
	if c.Email == "" || err != nil || !verifiedEmail {
		return nil, ErrEmailMissing
	}
	if !domainAllowed(email, s.cfg.AllowedEmailDomains) {
		return nil, ErrEmailDomain
	}
	return &verified{
		issuer:      s.cfg.Issuer,
		subject:     c.Subject,
		email:       email,
		suggestions: []string{c.PreferredUsername, c.Nickname, c.Name, email},
	}, nil
}

func (s *Service) completeLogin(ctx context.Context, v *verified, ip, userAgent string) (*Outcome, error) {
	ident, err := s.repo.Get(ctx, v.issuer, v.subject)
	if err != nil {
		return nil, err
	}
	if ident != nil && ident.Blocked {
		return nil, ErrIdentityBlocked
	}
	if ident != nil {
		u, err := s.users.GetByID(ctx, ident.UserID)
		if err != nil {
			return nil, err
		}
		if u != nil {
			return s.signIn(ctx, u, ip, userAgent)
		}
		// Claimed a moment ago: another window is registering the account this very second
		// (Register claims first). Releasing it would leave that account without its identity.
		if s.now().Sub(ident.LinkedAt) < registeringFor {
			return nil, ErrRegistering
		}
		// The account is gone and its deletion did not release the identity, or registering it
		// stopped half-way (a crash): release it now and treat the identity as new.
		if err := s.repo.Release(ctx, v.issuer, v.subject, ident.UserID); err != nil {
			return nil, err
		}
	}

	existing, err := s.users.GetByEmail(ctx, v.email)
	if err != nil {
		return nil, err
	}
	if existing != nil && strings.EqualFold(existing.Email, v.email) && !existing.IsRemote() && !existing.Bot && !existing.System {
		if s.cfg.LinkVerifiedEmail && existing.VerifiedEmail {
			if _, err := s.link(ctx, v, existing.ID); err != nil {
				return nil, err
			}
			return s.signIn(ctx, existing, ip, userAgent)
		}
		// The account is someone's here already: they prove it with their password once
		// (POST /auth/login with this ticket, then /users/@me/sso/link).
		t, err := s.putTicket(ctx, linkKeyPrefix, v)
		if err != nil {
			return nil, err
		}
		return &Outcome{Kind: OutcomeLink, Ticket: t, Email: v.email}, nil
	}

	if !s.cfg.AutoRegister {
		return nil, ErrNoAccount
	}
	t, err := s.putTicket(ctx, regKeyPrefix, v)
	if err != nil {
		return nil, err
	}
	return &Outcome{
		Kind:              OutcomeRegister,
		Ticket:            t,
		Email:             v.email,
		SuggestedUsername: suggestUsername(ctx, s.users.UsernameTaken, v.suggestions...),
	}, nil
}

func (s *Service) signIn(ctx context.Context, u *auth.User, ip, userAgent string) (*Outcome, error) {
	res, err := s.accounts.SignInExternal(ctx, u, ip, userAgent)
	if err != nil {
		return nil, err
	}
	if res.MFA != nil {
		return &Outcome{Kind: OutcomeMFA, Login: res}, nil
	}
	return &Outcome{Kind: OutcomeSession, Login: res}, nil
}

func (s *Service) completeReauth(ctx context.Context, v *verified, userID int64) (*Outcome, error) {
	ident, err := s.repo.Get(ctx, v.issuer, v.subject)
	if err != nil {
		return nil, err
	}
	if ident == nil || ident.Blocked || ident.UserID != userID {
		return nil, ErrIdentityMismatch
	}
	token := auth.SSOStepUpPrefix + randomHex(32)
	if err := s.store.Put(ctx, stepUpKeyPrefix+hashHex(token), []byte(strconv.FormatInt(userID, 10)), stepUpTTL); err != nil {
		return nil, err
	}
	return &Outcome{Kind: OutcomeStepUp, Ticket: token}, nil
}

// link gives the identity to userID. An account holds one identity at this provider at most.
func (s *Service) link(ctx context.Context, v *verified, userID int64) (*Identity, error) {
	mine, err := s.repo.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, id := range mine {
		if id.Issuer == v.issuer && id.Subject != v.subject {
			return nil, ErrAlreadyLinked
		}
	}
	got, err := s.repo.Claim(ctx, v.issuer, v.subject, userID, s.now().UTC())
	if err != nil {
		return nil, err
	}
	switch {
	case got.Blocked:
		return nil, ErrIdentityBlocked
	case got.UserID != userID:
		return nil, ErrIdentityTaken
	}
	return got, nil
}

// ---------------------------------------------------------------------- tickets ----

// ticket is a proven identity waiting for the person's next step.
type ticket struct {
	Issuer      string   `json:"iss"`
	Subject     string   `json:"sub"`
	Email       string   `json:"email"`
	Suggestions []string `json:"s,omitempty"`
}

func (s *Service) putTicket(ctx context.Context, prefix string, v *verified) (string, error) {
	t := randomHex(32)
	raw, _ := json.Marshal(ticket{Issuer: v.issuer, Subject: v.subject, Email: v.email})
	if err := s.store.Put(ctx, prefix+hashHex(t), raw, ticketTTL); err != nil {
		return "", err
	}
	return t, nil
}

func (s *Service) readTicket(ctx context.Context, prefix, t string, take bool) (*ticket, error) {
	if t == "" || len(t) > 128 {
		return nil, ErrTicketInvalid
	}
	key := prefix + hashHex(t)
	var raw []byte
	var err error
	if take {
		raw, err = s.store.Take(ctx, key)
	} else {
		raw, err = s.store.Get(ctx, key)
	}
	if err != nil {
		return nil, err
	}
	var tk ticket
	if raw == nil || json.Unmarshal(raw, &tk) != nil || tk.Subject == "" {
		return nil, ErrTicketInvalid
	}
	return &tk, nil
}

// LinkTicketValid is the check /auth/login makes before taking a password on an SSO-only
// instance: the person has just proven an identity and is signing in to link it.
func (s *Service) LinkTicketValid(ctx context.Context, t string) (bool, error) {
	if !s.Enabled() {
		return false, nil
	}
	_, err := s.readTicket(ctx, linkKeyPrefix, t, false)
	if errors.Is(err, ErrTicketInvalid) {
		return false, nil
	}
	return err == nil, err
}

// LinkWithTicket links the identity a link ticket carries to the signed-in account that just
// proved itself with its password.
func (s *Service) LinkWithTicket(ctx context.Context, userID int64, t string) (*Identity, error) {
	if !s.Enabled() {
		return nil, ErrDisabled
	}
	tk, err := s.readTicket(ctx, linkKeyPrefix, t, true)
	if err != nil {
		return nil, err
	}
	return s.link(ctx, &verified{issuer: tk.Issuer, subject: tk.Subject, email: tk.Email}, userID)
}

// RegisterInput is the body of POST /auth/sso/register (the finish-account step).
type RegisterInput struct {
	Ticket      string    `json:"registration_ticket"`
	Username    string    `json:"username"`
	DateOfBirth time.Time `json:"date_of_birth"`
}

// Register creates the account a registration ticket was waiting for and signs it in. The
// ticket survives a refused username, so the person can pick another.
func (s *Service) Register(ctx context.Context, in RegisterInput, ip, userAgent string) (*auth.LoginResult, error) {
	if !s.Enabled() {
		return nil, ErrDisabled
	}
	if !s.cfg.AutoRegister {
		return nil, ErrNoAccount
	}
	if !auth.ValidRegistrationBirthdate(in.DateOfBirth, s.now()) {
		return nil, ErrBirthdate
	}
	tk, err := s.readTicket(ctx, regKeyPrefix, in.Ticket, false)
	if err != nil {
		return nil, err
	}
	if ident, err := s.repo.Get(ctx, tk.Issuer, tk.Subject); err != nil {
		return nil, err
	} else if ident != nil {
		return nil, ErrIdentityTaken
	}
	u, err := s.accounts.RegisterExternal(ctx, auth.ExternalRegisterInput{
		Email: tk.Email, Username: in.Username, DateOfBirth: in.DateOfBirth,
		// Two registrations can race for one identity: the one that loses here creates nothing.
		Claim: func(ctx context.Context, userID int64) error {
			_, err := s.link(ctx, &verified{issuer: tk.Issuer, subject: tk.Subject, email: tk.Email}, userID)
			return err
		},
		Release: func(ctx context.Context, userID int64) {
			if err := s.repo.Release(ctx, tk.Issuer, tk.Subject, userID); err != nil {
				// Not stuck: the next sign-in after registeringFor finds no account and frees it.
				logger.Err("sso", err, map[string]any{"stage": "register_release", "user_id": userID})
			}
		},
	})
	if err != nil {
		return nil, err
	}
	_ = s.store.Del(ctx, regKeyPrefix+hashHex(in.Ticket))
	return s.accounts.SignInExternal(ctx, u, ip, userAgent)
}

// ------------------------------------------------------------------- account side ----

// Status is GET /users/@me/sso.
type Status struct {
	Linked      bool       `json:"linked"`
	LinkedAt    *time.Time `json:"linked_at,omitempty"`
	HasPassword bool       `json:"has_password"`
}

func (s *Service) Status(ctx context.Context, u *auth.User) (*Status, error) {
	st := &Status{}
	if s.Enabled() {
		mine, err := s.repo.ListByUser(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		for _, id := range mine {
			if id.Issuer == s.cfg.Issuer {
				at := id.LinkedAt
				st.Linked, st.LinkedAt = true, &at
			}
		}
	}
	hp, err := s.hasPassword(ctx, u)
	if err != nil {
		return nil, err
	}
	st.HasPassword = hp
	return st, nil
}

// hasPassword reads the account uncached: the cache never carries the password hash.
func (s *Service) hasPassword(ctx context.Context, u *auth.User) (bool, error) {
	real, err := s.users.GetByEmail(ctx, strings.ToLower(u.Email))
	if err != nil {
		return false, err
	}
	return real != nil && real.ID == u.ID && real.PasswordHash != "", nil
}

// Unlink disconnects the account from the provider, which only makes sense while it has a
// password to sign in with instead and the instance does not require SSO.
func (s *Service) Unlink(ctx context.Context, u *auth.User) error {
	if !s.Enabled() {
		return ErrDisabled
	}
	if s.cfg.Required() {
		return ErrUnlinkRequired
	}
	mine, err := s.repo.ListByUser(ctx, u.ID)
	if err != nil {
		return err
	}
	var current *Identity
	for i := range mine {
		if mine[i].Issuer == s.cfg.Issuer {
			current = &mine[i]
		}
	}
	if current == nil {
		return ErrNotLinked
	}
	if hp, err := s.hasPassword(ctx, u); err != nil {
		return err
	} else if !hp {
		return ErrUnlinkNoPassword
	}
	return s.repo.Release(ctx, current.Issuer, current.Subject, u.ID)
}

// VerifyStepUp is the auth.SSOStepUpVerifier: a live step-up token of this account. Usable
// for its five minutes, so a dialog that asks again (a second factor after the password) does
// not send the person back to the provider.
func (s *Service) VerifyStepUp(ctx context.Context, userID int64, token string) (bool, error) {
	if len(token) > 128 {
		return false, nil
	}
	raw, err := s.store.Get(ctx, stepUpKeyPrefix+hashHex(token))
	if err != nil || raw == nil {
		return false, err
	}
	return string(raw) == strconv.FormatInt(userID, 10), nil
}

// PurgeUser is the account-deletion step: the account's identities are released, or, when an
// administrator deletes an account they banned, kept claimed by nobody so the person cannot
// sign straight back up through the provider.
func (s *Service) PurgeUser(ctx context.Context, userID int64, block bool) error {
	mine, err := s.repo.ListByUser(ctx, userID)
	if err != nil {
		return err
	}
	for _, id := range mine {
		if block {
			err = errors.Join(err, s.repo.Block(ctx, id.Issuer, id.Subject, userID))
		} else {
			err = errors.Join(err, s.repo.Release(ctx, id.Issuer, id.Subject, userID))
		}
	}
	return err
}

// ------------------------------------------------------------------------ helpers ----

func domainAllowed(email string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return false
	}
	domain := strings.ToLower(email[at+1:])
	for _, d := range allowed {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func hashHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// Discover runs provider discovery now (startup), so a misconfigured issuer shows in the log
// before anyone tries to sign in. Failing is not fatal: each sign-in retries.
func (s *Service) Discover(ctx context.Context) error {
	_, _, err := s.prov.get(ctx)
	return err
}
