package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/mail"
)

var (
	ErrInviteOnly         = errors.New("registration is invite-only")
	ErrInviteRequired     = errors.New("an invite code is required to register on this instance")
	ErrInviteInvalid      = errors.New("that invite code is not valid")
	ErrEmailInUse         = errors.New("email already in use")
	ErrDisposableEmail    = errors.New("disposable email addresses cannot be used here - use a permanent address")
	ErrWeakPassword       = errors.New("password does not meet requirements")
	ErrPasswordTooLong    = errors.New("password must be at most 72 bytes")
	ErrBirthdate          = errors.New("a valid date of birth is required, and you must be at least 13")
	ErrInvalidUsername    = errors.New("username must be 2-32 letters, digits, '_', '.' or '-'")
	ErrUsernameTaken      = errors.New("username already taken")
	ErrInvalidCredentials = errors.New("invalid email or password")
)

// usernameRe is the same grammar federation handles use (name@domain, see
// federation.ParseHandle): a username containing '#', '@', ':' or whitespace could never be
// addressed by handle, locally or from another instance.
var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{2,32}$`)

// bcryptMaxPasswordBytes is bcrypt's input limit; longer passwords are silently truncated
// by the algorithm, so reject them instead of pretending the extra characters count.
const bcryptMaxPasswordBytes = 72

// dummyHash is compared against when the email is unknown so a login attempt costs the
// same whether or not the account exists - otherwise response time reveals which emails
// are registered.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("dummy-password-for-timing"), bcrypt.DefaultCost)

type Service interface {
	TwoFactorService
	EmailService

	Register(ctx context.Context, in RegisterInput) (*User, error)
	// Login returns a LoginResult: either a session (Token set) or, when the account has a
	// second factor enabled, a challenge (MFA set, Token empty) to be resolved by one of the
	// TwoFactorService Verify*/Finish* methods using the mfa_token it carries.
	Login(ctx context.Context, email, password, ip, userAgent string) (*LoginResult, error)
	Logout(ctx context.Context, userID, sessionID int64) error
	LogoutAll(ctx context.Context, userID int64) error
}

// InviteGate is the instance module's half of registration: whether this instance has had
// its first account, the one-time claim that makes that account the administrator, and
// spending an invite code. It is an interface because auth cannot import the instance
// module - that module's handler imports auth for GetUser, and the two would form a cycle.
//
// Consume reports "this code will not admit anyone" as false rather than an error, so an
// infrastructure failure is never shown to a user as a bad invite.
type InviteGate interface {
	IsBootstrapped(ctx context.Context) (bool, error)
	ClaimBootstrap(ctx context.Context, userID int64) (bool, error)
	ReleaseBootstrap(ctx context.Context) error
	Consume(ctx context.Context, code string) (bool, error)
	SetInstanceAdmin(ctx context.Context, userID int64, admin bool) error
}

// BanChecker is the instance module's answer to "may this account sign in". Same reason
// it is an interface as InviteGate: auth cannot import instance.
type BanChecker interface {
	BanReason(ctx context.Context, userID int64) (banned bool, reason string, err error)
}

// BannedError carries the reason so the login page can show it. Compared with
// errors.As, never ==.
type BannedError struct{ Reason string }

func (e *BannedError) Error() string { return "account is banned" }

type service struct {
	cfg    *config.Config
	repo   UserRepository
	srepo  SessionRepository
	tfrepo TwoFactorRepository
	bans   BanChecker
	// gate is nil in tests and in any build that has not wired the instance module; with
	// no gate, an invite-only instance simply refuses every registration, which is the
	// behaviour this flag had before invites existed.
	gate InviteGate

	redis       *redis.Client
	redisPrefix string
	// authState optionally overrides the global Scylla auth-state authority (used in tests).
	authState ephemeralStore
	// mailer is nil unless the instance has SMTP_HOST configured (see config.MailConfig);
	// with it nil every email feature reports ErrEmailDisabled and Login never asks for a
	// verified address, whatever EMAIL_VERIFICATION says.
	mailer mail.Mailer
	// revokeNotify tells the gateway to drop a user's live connections after a password
	// reset ended their sessions. Set by route setup (auth cannot import stargate).
	revokeNotify func(ctx context.Context, userID int64)
	// emailUpdateNotify publishes USER_EMAIL_UPDATE to the account's own channel. Set by
	// route setup alongside revokeNotify; nil in tests.
	emailUpdateNotify func(ctx context.Context, userID int64, email string, verified bool)
	// webauthn is nil until the instance has WEB_URL set (see config.loadTwoFactorConfig):
	// passkey endpoints report ErrWebAuthnNotConfigured while it is nil, TOTP and recovery
	// codes are unaffected either way.
	webauthn *webauthn.WebAuthn
}

// SetInviteGate wires the instance module in. Separate from NewService so that every
// existing caller and test keeps working unchanged.
func (s *service) SetInviteGate(g InviteGate) { s.gate = g }

func (s *service) SetBanChecker(b BanChecker) { s.bans = b }

func NewService(cfg *config.Config, repo UserRepository, srepo SessionRepository, tfrepo TwoFactorRepository, redisClient *redis.Client) Service {
	prefix := RedisKeyPrefix(cfg)
	s := &service{cfg: cfg, repo: repo, srepo: srepo, tfrepo: tfrepo, redis: redisClient, redisPrefix: prefix}
	if cfg.TwoFactor.WebAuthnEnabled {
		wa, err := webauthn.New(&webauthn.Config{
			RPID:          cfg.TwoFactor.WebAuthnRPID,
			RPDisplayName: cfg.TwoFactor.WebAuthnRPName,
			RPOrigins:     cfg.TwoFactor.WebAuthnOrigins,
		})
		if err != nil {
			// Passkey endpoints report ErrWebAuthnNotConfigured rather than the instance
			// failing to boot over what is, for every account, an optional login method -
			// TOTP and recovery codes are unaffected.
			logger.Err("auth", err, map[string]any{"stage": "webauthn_config"})
		} else {
			s.webauthn = wa
		}
	}
	return s
}

// GateSetter is implemented by the service returned from NewService. Route setup uses it
// to hand in the instance module without widening the Service interface.
type GateSetter interface {
	SetInviteGate(g InviteGate)
	SetBanChecker(b BanChecker)
}

func (s *service) Register(ctx context.Context, in RegisterInput) (*User, error) {
	// An SSO-only instance creates accounts through its provider (RegisterExternal).
	if s.cfg.SSO.Required() {
		return nil, ErrSSORequired
	}
	return s.register(ctx, in, nil)
}

// register is both kinds of registration. sso is set for an SSO one: the provider vouched for
// the email and admitted the person, so there is no password and no invite to spend (the
// first-account claim still applies), and the address is stored verified.
func (s *service) register(ctx context.Context, in RegisterInput, sso *ExternalRegisterInput) (*User, error) {
	external := sso != nil
	// Without the instance module there is no way to redeem an invite, so invite-only can
	// only mean "closed" - what the flag did before invites existed.
	if s.cfg.Flags.InviteOnly && s.gate == nil && !external {
		return nil, ErrInviteOnly
	}

	if !ValidRegistrationBirthdate(in.DateOfBirth, time.Now()) {
		return nil, ErrBirthdate
	}
	// Keep only the stated day, independent of the sender's time or UTC offset.
	y, month, day := in.DateOfBirth.Date()
	in.DateOfBirth = time.Date(y, month, day, 0, 0, 0, 0, time.UTC)

	// zog checked the shape; NormalizeEmail is the one validator every claim of an
	// address goes through (it also refuses forms zog lets past, like a trailing dot).
	email, err := NormalizeEmail(in.Email)
	if err != nil {
		return nil, err
	}
	in.Email = email
	// A throwaway address is how a banned person comes straight back (and how a bot
	// farm registers in bulk); refused before anything is claimed or spent.
	if s.emailDomainRefused(in.Email) {
		return nil, ErrDisposableEmail
	}
	in.Username = strings.TrimSpace(in.Username)
	if !usernameRe.MatchString(in.Username) {
		return nil, ErrInvalidUsername
	}
	if !external && len(in.Password) > bcryptMaxPasswordBytes {
		return nil, ErrPasswordTooLong
	}

	// Fast path only: the repository's Create claims the email and username
	// with lightweight transactions, which is what actually prevents two concurrent
	// registrations from both succeeding.
	exists, err := s.repo.EmailExists(ctx, in.Email)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrEmailInUse
	}
	if taken, err := s.repo.UsernameTaken(ctx, in.Username); err != nil {
		return nil, err
	} else if taken {
		return nil, ErrUsernameTaken
	}

	// An SSO account has no password: password sign-in refuses an empty hash, and the
	// person can add one later through "forgot password" where the instance allows it.
	var hash []byte
	if !external {
		hash, err = bcryptGenerate(ctx, []byte(in.Password), bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
	}

	userID := id.Next()

	// The registration gate sits here, after every check that can cheaply say no, so an
	// invite is never spent on a request that was going to fail anyway.
	//
	// The first account on an instance is special: it is the operator's own, it becomes
	// the instance administrator, and it needs no invite because there is nobody to have
	// issued one yet. The claim is a lightweight transaction exactly so that a stranger
	// watching a fresh deployment cannot race the operator for that account.
	firstAccount := false
	if s.gate != nil {
		bootstrapped, err := s.gate.IsBootstrapped(ctx)
		if err != nil {
			return nil, err
		}
		if !bootstrapped {
			claimed, err := s.gate.ClaimBootstrap(ctx, userID)
			if err != nil {
				return nil, err
			}
			firstAccount = claimed
		}
	}
	registered := false
	if firstAccount {
		// Hand the claim back if this registration does not finish, or the instance is
		// left with no first account and no way to create one.
		defer func() {
			if !registered {
				_ = s.gate.ReleaseBootstrap(ctx)
			}
		}()
	}
	if s.cfg.Flags.InviteOnly && !firstAccount && !external {
		code := strings.TrimSpace(in.Invite)
		if code == "" {
			return nil, ErrInviteRequired
		}
		ok, err := s.gate.Consume(ctx, code)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrInviteInvalid
		}
	}

	u := &User{
		ID:            userID,
		Email:         in.Email,
		PasswordHash:  string(hash),
		Username:      in.Username,
		DisplayName:   in.Username,
		Bot:           false,
		System:        false,
		VerifiedEmail: external,
		Presence: UserPresence{
			Online: false,
			// The user's *chosen* status; "offline" is not one of the choices
			// (online/idle/dnd/invisible), it is what a disconnected user reads as.
			Status:       "online",
			CustomStatus: "",
		},
		DateOfBirth: in.DateOfBirth,
		Locale:      "en-US",
	}

	if external && sso.Claim != nil {
		defer func() {
			if !registered && sso.Release != nil {
				// Even when the request itself is what gave up.
				rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				sso.Release(rctx, userID)
			}
		}()
		if err := sso.Claim(ctx, userID); err != nil {
			return nil, err
		}
	}

	if err := s.repo.Create(ctx, u); err != nil {
		return nil, err
	}
	registered = true

	if firstAccount {
		// Best effort on purpose: the account exists either way, and refusing the
		// registration now would be worse than an instance whose admin bit needs setting
		// through INSTANCE_ADMINS - which is what that setting is for.
		if err := s.gate.SetInstanceAdmin(ctx, userID, true); err != nil {
			logger.Err("auth", err, map[string]any{"stage": "instance_admin", "user_id": userID})
		}
	}

	return u, nil
}

func (s *service) Login(ctx context.Context, email, password, ip, userAgent string) (*LoginResult, error) {
	return s.login(ctx, email, password, ip, userAgent, false)
}

// login is Login; linkingSSO lets a non-administrator sign in with a password on an SSO-only
// instance, to link the SSO identity they just proved (LoginLinkingSSO).
func (s *service) login(ctx context.Context, email, password, ip, userAgent string, linkingSSO bool) (*LoginResult, error) {
	email = strings.ToLower(email)

	u, err := s.repo.GetByEmail(ctx, email)
	// An index row whose account holds a different address is a legacy orphan of an old
	// address change: it must not work as a second login address.
	if err != nil || u == nil || u.IsRemote() || u.PasswordHash == "" || !strings.EqualFold(u.Email, email) {
		// Burn the same bcrypt cost as a real comparison (see dummyHash).
		_ = bcryptCompare(ctx, dummyHash, []byte(password))
		return nil, ErrInvalidCredentials
	}

	if err := bcryptCompare(ctx, []byte(u.PasswordHash), []byte(password)); err != nil {
		return nil, ErrInvalidCredentials
	}

	// After the password, like the ban below: only the account's owner learns that it must
	// use single sign-on here.
	if !linkingSSO {
		if ok, err := s.passwordSignInAllowed(ctx, u.ID); err != nil {
			return nil, err
		} else if !ok {
			return nil, ErrSSORequired
		}
	}
	return s.afterPassword(ctx, u, ip, userAgent, false)
}

func (s *service) checkLoginBan(ctx context.Context, userID int64) error {
	if s.bans == nil {
		return nil
	}
	banned, reason, err := s.bans.BanReason(ctx, userID)
	if err != nil {
		return err
	}
	if banned {
		return &BannedError{Reason: reason}
	}
	return nil
}

// afterPassword is everything a sign-in does once the person has proven who they are, with
// a password or through SSO (external): the ban check, the verified-address rule (an SSO
// address is the provider's and already verified), the second factor, then a session.
func (s *service) afterPassword(ctx context.Context, u *User, ip, userAgent string, external bool) (*LoginResult, error) {
	// After the password, not before: a banned account still has to prove it is that
	// account before learning it is banned, or the endpoint tells anyone who is.
	if err := s.checkLoginBan(ctx, u.ID); err != nil {
		return nil, err
	}

	// Also after the password, for the same reason: whether an address is verified is
	// only the account owner's to learn. Re-send the link while we are here (the
	// per-account cooldown keeps a stuck user from being mailed on every attempt), so
	// "verify your email first" always arrives together with the means to.
	if !external && s.mailer != nil && s.cfg.Mail.VerificationRequired && !u.VerifiedEmail {
		err := s.SendVerificationEmail(ctx, u)
		if err != nil && !errors.Is(err, ErrEmailCooldown) {
			logger.Err("auth", err, map[string]any{"stage": "verification_email", "user_id": u.ID})
		}
		return nil, &EmailUnverifiedError{Sent: err == nil}
	}

	creds, err := s.tfrepo.ListWebAuthnCredentials(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	// Any passkey asks for the second step; only one that works at this address is offered.
	if u.HasTwoFactor(len(creds) > 0) {
		challenge, err := s.beginPendingMFA(ctx, u, len(s.credentialsHere(creds)) > 0)
		if err != nil {
			return nil, err
		}
		return &LoginResult{User: u, MFA: challenge}, nil
	}

	token, err := s.createSession(ctx, u.ID, ip, userAgent)
	if err != nil {
		return nil, err
	}
	return &LoginResult{User: u, Token: token}, nil
}

// createSession is the one place a session row is actually minted, whether that follows a
// plain password login or the second factor for one that needed it.
func (s *service) createSession(ctx context.Context, userID int64, ip, userAgent string) (string, error) {
	ttl := time.Duration(s.cfg.Session.TTLSeconds) * time.Second
	tokenBytes := s.cfg.Session.TokenBytes
	if tokenBytes < 16 {
		tokenBytes = 32
	}

	rawToken := make([]byte, tokenBytes)
	if _, err := rand.Read(rawToken); err != nil {
		return "", err
	}
	tokenHex := hex.EncodeToString(rawToken)

	hash := sha256.Sum256(rawToken)
	tokenHash := hex.EncodeToString(hash[:])

	now := time.Now().UTC()

	sess := &Session{
		UserID:     userID,
		SessionID:  id.Next(),
		TokenHash:  tokenHash,
		CreatedAt:  now,
		ExpiresAt:  now.Add(ttl),
		IPAddress:  ip,
		UserAgent:  userAgent,
		DeviceName: "",
	}

	if err := s.srepo.Create(ctx, sess); err != nil {
		return "", err
	}

	return tokenHex, nil
}

func (s *service) Logout(ctx context.Context, userID, sessionID int64) error {
	return s.srepo.Revoke(ctx, userID, sessionID)
}

func (s *service) LogoutAll(ctx context.Context, userID int64) error {
	return s.srepo.RevokeAllForUser(ctx, userID)
}
