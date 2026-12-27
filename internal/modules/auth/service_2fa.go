package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/redis/go-redis/v9"
)

var (
	// Login-time (pending mfa_token) errors.
	ErrMFATokenInvalid         = errors.New("mfa session expired or invalid, please log in again")
	ErrMFATooManyAttempts      = errors.New("too many attempts, please log in again")
	ErrInvalidTOTPCode         = errors.New("invalid authenticator code")
	ErrInvalidRecoveryCode     = errors.New("invalid or already-used recovery code")
	ErrInvalidWebAuthnResponse = errors.New("passkey verification failed")

	// Settings-time errors.
	ErrPasskeyLimit     = errors.New("passkey limit reached")
	ErrFactorChangeBusy = errors.New("another two-factor settings change is in progress")
	// Worded for the person: an app from before this check shows it as it is.
	ErrFactorPasswordRequired     = errors.New("your password is needed to change two-factor authentication - update the app if it does not ask for it")
	ErrNoSecondFactor             = errors.New("enable a second factor before generating recovery codes")
	ErrTOTPAlreadyEnabled         = errors.New("authenticator app is already enabled")
	ErrTOTPNotEnabled             = errors.New("authenticator app is not enabled")
	ErrTOTPNotSetUp               = errors.New("this setup was not started or has expired - start it again")
	ErrWebAuthnNotConfigured      = errors.New("passkeys are not configured on this instance")
	ErrWebAuthnCredentialNotFound = errors.New("passkey not found")
)

const (
	mfaPendingTTL  = 5 * time.Minute
	mfaCeremonyTTL = 2 * time.Minute
	mfaMaxAttempts = 5

	// How long a started authenticator setup can still be finished: long enough to install an
	// app and scan the code.
	totpSetupTTL = 15 * time.Minute

	// totpStepSeconds mirrors totpValidateOpts().Period.
	totpStepSeconds = 30
	// How long a "this time step was already used" marker lives: comfortably past the ±1
	// step of skew a code is accepted within, so the same code cannot be replayed for as
	// long as it would otherwise still validate.
	totpUsedTTL = 3 * totpStepSeconds * time.Second

	// A passkey label is rendered in the passkeys list; bound it rather than storing
	// whatever length a crafted query string carries.
	maxPasskeyNameRunes = 64
	// Every passkey participates in login. Bound new enrollments without
	// hiding any of the keys an account has already registered.
	maxPasskeys = 20
)

// TwoFactorService is the account-security half of Service: verifying a second factor
// during login (given the pending mfa_token Login returned) and managing a signed-in
// user's own TOTP/passkey/recovery-code setup. Split into its own interface (and this own
// file) per the module's convention of splitting by feature once a file grows, while still
// being one Service to callers - see the embed in service.go.
type TwoFactorService interface {
	VerifyTOTPLogin(ctx context.Context, mfaToken, code, ip, userAgent string) (*User, string, error)
	VerifyRecoveryCodeLogin(ctx context.Context, mfaToken, code, ip, userAgent string) (*User, string, error)
	BeginWebAuthnLogin(ctx context.Context, mfaToken string) (*protocol.CredentialAssertion, error)
	FinishWebAuthnLogin(ctx context.Context, mfaToken string, body []byte, ip, userAgent string) (*User, string, error)
	// BeginPasskeyStepUp starts confirming something with a passkey while signed in.
	BeginPasskeyStepUp(ctx context.Context, userID int64) (*protocol.CredentialAssertion, error)

	TwoFactorStatus(ctx context.Context, userID int64) (*TwoFactorStatus, error)
	// Every change needs the account password and, once the account has a second factor, that
	// factor too (confirmFactorChange). Adding one is no exception: a session alone must not be
	// able to put a lock on the account that its owner has no key to, and whoever has the
	// password as well must not be able to add a factor of their own and pass with that. It is
	// asked for where an enrollment starts (SetupTOTP, BeginWebAuthnRegistration); what finishes
	// one only accepts an enrollment that was started that way, a few minutes ago.
	SetupTOTP(ctx context.Context, userID int64, proof StepUpInput) (secret string, otpauthURL string, err error)
	EnableTOTP(ctx context.Context, userID int64, code string) (recoveryCodes []string, err error)
	DisableTOTP(ctx context.Context, userID int64, proof StepUpInput) error
	BeginWebAuthnRegistration(ctx context.Context, userID int64, proof StepUpInput) (*protocol.CredentialCreation, error)
	FinishWebAuthnRegistration(ctx context.Context, userID int64, name string, body []byte) (recoveryCodes []string, err error)
	DeleteWebAuthnCredential(ctx context.Context, userID int64, credentialID string, proof StepUpInput) error
	RegenerateRecoveryCodes(ctx context.Context, userID int64, proof StepUpInput) ([]string, error)
}

type pendingMFA struct {
	UserID int64 `json:"user_id"`
}

func (s *service) mfaPendingKey(token string) string {
	return s.redisPrefix + "mfa:pending:" + mfaTokenHash(token)
}
func (s *service) mfaAttemptsKey(token string) string {
	return s.redisPrefix + "mfa:attempts:" + mfaTokenHash(token)
}
func (s *service) mfaCeremonyKey(token string) string {
	return s.redisPrefix + "mfa:ceremony:" + mfaTokenHash(token)
}
func (s *service) totpSetupKey(userID int64) string {
	return s.redisPrefix + "mfa:totp:setup:" + fmt.Sprint(userID)
}
func (s *service) webauthnRegKey(userID int64) string {
	return s.redisPrefix + "webauthn:reg:" + fmt.Sprint(userID)
}

// mfaTokenHash mirrors how a session bearer token is looked up by its hash rather than its
// raw value (middleware/auth.go): the pending token is bearer-equivalent for its short
// window, so a Redis dump alone should not be enough to redeem one.
func mfaTokenHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// beginPendingMFA issues the short-lived token Login hands back instead of a session when
// the account has a second factor. hasWebAuthn (a passkey that works at this address) is
// passed in because listing credentials is the caller's problem (Login already loaded them to
// decide whether to get here at all). Methods is empty when the only factor is a passkey that
// does not work here: a recovery code is the way in then.
func (s *service) beginPendingMFA(ctx context.Context, u *User, hasWebAuthn bool) (*MFAChallenge, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	tok := hex.EncodeToString(raw)
	payload, err := json.Marshal(pendingMFA{UserID: u.ID})
	if err != nil {
		return nil, err
	}
	if st := s.ephemeral(); st != nil {
		if err := st.Put(ctx, authNSMPending, mfaTokenHash(tok), payload, mfaPendingTTL); err != nil {
			return nil, err
		}
	} else if err := s.redis.Set(ctx, s.mfaPendingKey(tok), payload, mfaPendingTTL).Err(); err != nil {
		return nil, err
	}
	methods := make([]string, 0, 2)
	if u.TOTPEnabled {
		methods = append(methods, "totp")
	}
	if hasWebAuthn {
		methods = append(methods, "webauthn")
	}
	return &MFAChallenge{Token: tok, Methods: methods}, nil
}

func (s *service) loadPendingMFA(ctx context.Context, mfaToken string) (int64, error) {
	var raw []byte
	if st := s.ephemeral(); st != nil {
		b, ok, err := st.Get(ctx, authNSMPending, mfaTokenHash(mfaToken))
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, ErrMFATokenInvalid
		}
		raw = b
	} else {
		var err error
		raw, err = s.redis.Get(ctx, s.mfaPendingKey(mfaToken)).Bytes()
		if err != nil {
			return 0, ErrMFATokenInvalid
		}
	}
	var p pendingMFA
	if err := json.Unmarshal(raw, &p); err != nil {
		return 0, ErrMFATokenInvalid
	}
	return p.UserID, nil
}

// takeMFAState atomically consumes a pending login or a passkey ceremony.
func (s *service) takeMFAState(ctx context.Context, namespace, stateKey, redisKey string) ([]byte, error) {
	if st := s.ephemeral(); st != nil {
		raw, ok, err := st.Take(ctx, namespace, stateKey)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrMFATokenInvalid
		}
		return raw, nil
	}
	raw, err := s.redis.GetDel(ctx, redisKey).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrMFATokenInvalid
	}
	return raw, err
}

// All factors compete for the same pending login. Only its winner can
// issue a session, and a ban imposed since the first step still applies.
func (s *service) finishMFA(ctx context.Context, mfaToken string, u *User, ip, userAgent string) (*User, string, error) {
	raw, err := s.takeMFAState(ctx, authNSMPending, mfaTokenHash(mfaToken), s.mfaPendingKey(mfaToken))
	if err != nil {
		return nil, "", err
	}
	s.clearPendingMFA(ctx, mfaToken)
	var pending pendingMFA
	if err := json.Unmarshal(raw, &pending); err != nil || pending.UserID != u.ID {
		return nil, "", ErrMFATokenInvalid
	}
	if err := s.checkLoginBan(ctx, u.ID); err != nil {
		return nil, "", err
	}
	token, err := s.createSession(ctx, u.ID, ip, userAgent)
	if err != nil {
		return nil, "", err
	}
	return u, token, nil
}

func (s *service) clearPendingMFA(ctx context.Context, mfaToken string) {
	if st := s.ephemeral(); st != nil {
		h := mfaTokenHash(mfaToken)
		_ = st.Del(ctx, authNSMPending, h)
		_ = st.Del(ctx, authNSMAttempts, h)
		_ = st.Del(ctx, authNSMCeremony, h)
		return
	}
	_ = s.redis.Del(ctx, s.mfaPendingKey(mfaToken), s.mfaAttemptsKey(mfaToken), s.mfaCeremonyKey(mfaToken)).Err()
}

// checkAndIncrementAttempts bounds how many codes can be tried against one pending login,
// independent of (and in addition to) the per-IP limiter on the route: the limiter stops a
// single attacker hammering the endpoint, this stops the same pending token being
// brute-forced from many IPs at once. Exceeding it burns the token - the attacker (or a
// confused legitimate user) has to prove the password again to get a new one.
func (s *service) checkAndIncrementAttempts(ctx context.Context, mfaToken string) error {
	var n int64
	var err error
	if st := s.ephemeral(); st != nil {
		n, err = st.Incr(ctx, authNSMAttempts, mfaTokenHash(mfaToken), mfaPendingTTL)
		if err != nil {
			return err
		}
	} else {
		key := s.mfaAttemptsKey(mfaToken)
		n, err = s.redis.Incr(ctx, key).Result()
		if err != nil {
			return err
		}
		if n == 1 {
			_ = s.redis.Expire(ctx, key, mfaPendingTTL).Err()
		}
	}
	if n > mfaMaxAttempts {
		s.clearPendingMFA(ctx, mfaToken)
		return ErrMFATooManyAttempts
	}
	return nil
}

func totpValidateOpts() totp.ValidateOpts {
	// Skew 1 tolerates the code either side of "now" by one 30s step, the same drift
	// Google/Microsoft/Discord authenticators are built to expect from the server side.
	return totp.ValidateOpts{Period: totpStepSeconds, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1}
}

func (s *service) totpUsedKey(userID int64, step int64) string {
	return fmt.Sprintf("%smfa:totp:used:%d:%d", s.redisPrefix, userID, step)
}

// verifyTOTPCode validates code against secret with the usual ±1-step skew and, on success,
// burns the exact time step it matched so the same code is refused if it is presented again
// (RFC 6238 §5.2). The per-token attempt budget cannot cover this case: a replayed code is
// *correct*, so without the marker a code read over someone's shoulder, or phished and
// relayed, stayed usable for up to 90 seconds. Each candidate step is checked on its own
// (skew 0 at now-1, now, now+1) so the marker names the step that actually matched; the
// marker is a SET NX, so two simultaneous submissions of one code cannot both pass.
func (s *service) verifyTOTPCode(ctx context.Context, userID int64, code, secret string) error {
	code = strings.TrimSpace(code)
	now := time.Now()
	opts := totpValidateOpts()
	opts.Skew = 0
	for _, k := range []int64{0, -1, 1} {
		at := now.Add(time.Duration(k) * totpStepSeconds * time.Second)
		ok, err := totp.ValidateCustom(code, secret, at, opts)
		if err != nil || !ok {
			continue
		}
		step := at.Unix() / totpStepSeconds
		var fresh bool
		if st := s.ephemeral(); st != nil {
			fresh, err = st.ClaimOnce(ctx, authNSMTOTPUsed, fmt.Sprintf("%d:%d", userID, step), totpUsedTTL)
		} else {
			fresh, err = s.redis.SetNX(ctx, s.totpUsedKey(userID, step), 1, totpUsedTTL).Result()
		}
		if err != nil {
			return err
		}
		if !fresh {
			return ErrInvalidTOTPCode // this very code was already accepted; a replay
		}
		return nil
	}
	return ErrInvalidTOTPCode
}

func (s *service) VerifyTOTPLogin(ctx context.Context, mfaToken, code, ip, userAgent string) (*User, string, error) {
	userID, err := s.loadPendingMFA(ctx, mfaToken)
	if err != nil {
		return nil, "", err
	}
	if err := s.checkAndIncrementAttempts(ctx, mfaToken); err != nil {
		return nil, "", err
	}
	enabled, secretCipher, err := s.tfrepo.GetTOTPState(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if !enabled || secretCipher == "" {
		return nil, "", ErrInvalidTOTPCode
	}
	secret, err := decryptTOTPSecret(s.cfg.TwoFactor.TOTPEncryptionKey, secretCipher)
	if err != nil {
		return nil, "", err
	}
	if err := s.verifyTOTPCode(ctx, userID, code, secret); err != nil {
		return nil, "", err
	}
	u, err := s.repo.GetByID(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if u == nil {
		return nil, "", ErrInvalidTOTPCode
	}
	return s.finishMFA(ctx, mfaToken, u, ip, userAgent)
}

func (s *service) VerifyRecoveryCodeLogin(ctx context.Context, mfaToken, code, ip, userAgent string) (*User, string, error) {
	userID, err := s.loadPendingMFA(ctx, mfaToken)
	if err != nil {
		return nil, "", err
	}
	if err := s.checkAndIncrementAttempts(ctx, mfaToken); err != nil {
		return nil, "", err
	}
	applied, err := s.tfrepo.ConsumeRecoveryCode(ctx, userID, hashRecoveryCode(code))
	if err != nil {
		return nil, "", err
	}
	if !applied {
		return nil, "", ErrInvalidRecoveryCode
	}
	u, err := s.repo.GetByID(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if u == nil {
		return nil, "", ErrInvalidRecoveryCode
	}
	return s.finishMFA(ctx, mfaToken, u, ip, userAgent)
}

func (s *service) BeginWebAuthnLogin(ctx context.Context, mfaToken string) (*protocol.CredentialAssertion, error) {
	if s.webauthn == nil {
		return nil, ErrWebAuthnNotConfigured
	}
	userID, err := s.loadPendingMFA(ctx, mfaToken)
	if err != nil {
		return nil, err
	}
	u, err := s.repo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrMFATokenInvalid
	}
	creds, _, err := s.loadCredentials(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(creds) == 0 {
		return nil, ErrWebAuthnCredentialNotFound
	}
	assertion, sessionData, err := s.webauthn.BeginLogin(webauthnUser{user: u, credentials: creds})
	if err != nil {
		return nil, err
	}
	sessionBytes, err := json.Marshal(sessionData)
	if err != nil {
		return nil, err
	}
	if st := s.ephemeral(); st != nil {
		if err := st.Put(ctx, authNSMCeremony, mfaTokenHash(mfaToken), sessionBytes, mfaCeremonyTTL); err != nil {
			return nil, err
		}
	} else if err := s.redis.Set(ctx, s.mfaCeremonyKey(mfaToken), sessionBytes, mfaCeremonyTTL).Err(); err != nil {
		return nil, err
	}
	return assertion, nil
}

func (s *service) FinishWebAuthnLogin(ctx context.Context, mfaToken string, body []byte, ip, userAgent string) (*User, string, error) {
	if s.webauthn == nil {
		return nil, "", ErrWebAuthnNotConfigured
	}
	userID, err := s.loadPendingMFA(ctx, mfaToken)
	if err != nil {
		return nil, "", err
	}
	if err := s.checkAndIncrementAttempts(ctx, mfaToken); err != nil {
		return nil, "", err
	}
	// A passkey assertion belongs to exactly one ceremony. A new attempt
	// must begin a fresh ceremony, even if validation below fails.
	sessionRaw, err := s.takeMFAState(ctx, authNSMCeremony, mfaTokenHash(mfaToken), s.mfaCeremonyKey(mfaToken))
	if err != nil {
		return nil, "", err
	}
	u, err := s.repo.GetByID(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if u == nil {
		return nil, "", ErrMFATokenInvalid
	}
	if err := s.checkAssertion(ctx, u, sessionRaw, body); err != nil {
		return nil, "", err
	}
	return s.finishMFA(ctx, mfaToken, u, ip, userAgent)
}

func (s *service) TwoFactorStatus(ctx context.Context, userID int64) (*TwoFactorStatus, error) {
	enabled, _, err := s.tfrepo.GetTOTPState(ctx, userID)
	if err != nil {
		return nil, err
	}
	rows, err := s.tfrepo.ListWebAuthnCredentials(ctx, userID)
	if err != nil {
		return nil, err
	}
	views := make([]WebAuthnCredentialView, 0, len(rows))
	for _, row := range rows {
		views = append(views, s.passkeyView(row))
	}
	remaining := 0
	if enabled || len(rows) > 0 {
		remaining, err = s.tfrepo.CountUnusedRecoveryCodes(ctx, userID)
		if err != nil {
			return nil, err
		}
	}
	return &TwoFactorStatus{TOTPEnabled: enabled, WebAuthnCredentials: views, RecoveryCodesRemaining: remaining}, nil
}

// startTOTPSetup remembers that secretCipher is what the password was just given for, and
// totpSetupStarted asks whether it still is. The pending secret in the users row says neither
// who asked for it nor when, so on its own it would let a secret planted before the password
// was required - or one left lying for months - be switched on by a session alone.
func (s *service) startTOTPSetup(ctx context.Context, userID int64, secretCipher string) error {
	mark := mfaTokenHash(secretCipher)
	if st := s.ephemeral(); st != nil {
		return st.Put(ctx, authNSMTOTPSetup, fmt.Sprint(userID), []byte(mark), totpSetupTTL)
	}
	return s.redis.Set(ctx, s.totpSetupKey(userID), mark, totpSetupTTL).Err()
}

func (s *service) totpSetupStarted(ctx context.Context, userID int64, secretCipher string) (bool, error) {
	var mark []byte
	if st := s.ephemeral(); st != nil {
		b, ok, err := st.Get(ctx, authNSMTOTPSetup, fmt.Sprint(userID))
		if err != nil || !ok {
			return false, err
		}
		mark = b
	} else {
		b, err := s.redis.Get(ctx, s.totpSetupKey(userID)).Bytes()
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		mark = b
	}
	return string(mark) == mfaTokenHash(secretCipher), nil
}

func (s *service) endTOTPSetup(ctx context.Context, userID int64) {
	if st := s.ephemeral(); st != nil {
		_ = st.Del(ctx, authNSMTOTPSetup, fmt.Sprint(userID))
		return
	}
	_ = s.redis.Del(ctx, s.totpSetupKey(userID)).Err()
}

func (s *service) SetupTOTP(ctx context.Context, userID int64, proof StepUpInput) (string, string, error) {
	u, err := s.confirmFactorChange(ctx, userID, proof)
	if err != nil {
		return "", "", err
	}
	ctx, release, err := s.tfrepo.BeginFactorChange(ctx, userID)
	if err != nil {
		return "", "", err
	}
	defer release()
	enabled, _, err := s.tfrepo.GetTOTPState(ctx, userID)
	if err != nil {
		return "", "", err
	}
	if enabled {
		return "", "", ErrTOTPAlreadyEnabled
	}
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      "StrafeChat",
		AccountName: u.Username,
	})
	if err != nil {
		return "", "", err
	}
	enc, err := encryptTOTPSecret(s.cfg.TwoFactor.TOTPEncryptionKey, key.Secret())
	if err != nil {
		return "", "", err
	}
	// Not enabled yet - EnableTOTP flips the flag once the user proves they can generate a
	// matching code. Calling setup again before that simply replaces this pending secret.
	if err := s.repo.SetTOTP(ctx, userID, enc, false); err != nil {
		return "", "", err
	}
	if err := s.startTOTPSetup(ctx, userID, enc); err != nil {
		return "", "", err
	}
	return key.Secret(), key.URL(), nil
}

func (s *service) EnableTOTP(ctx context.Context, userID int64, code string) ([]string, error) {
	ctx, release, err := s.tfrepo.BeginFactorChange(ctx, userID)
	if err != nil {
		return nil, err
	}
	defer release()
	enabled, secretCipher, err := s.tfrepo.GetTOTPState(ctx, userID)
	if err != nil {
		return nil, err
	}
	if enabled {
		return nil, ErrTOTPAlreadyEnabled
	}
	if secretCipher == "" {
		return nil, ErrTOTPNotSetUp
	}
	if started, err := s.totpSetupStarted(ctx, userID, secretCipher); err != nil {
		return nil, err
	} else if !started {
		return nil, ErrTOTPNotSetUp
	}
	secret, err := decryptTOTPSecret(s.cfg.TwoFactor.TOTPEncryptionKey, secretCipher)
	if err != nil {
		return nil, err
	}
	if err := s.verifyTOTPCode(ctx, userID, code, secret); err != nil {
		return nil, err
	}
	codes, err := prepareRecoveryCodes(ctx, s.tfrepo, userID)
	if err != nil {
		return nil, err
	}
	if err := s.repo.SetTOTP(ctx, userID, secretCipher, true); err != nil {
		undoFactor(ctx, userID, func(ctx context.Context) error { return s.repo.SetTOTP(ctx, userID, secretCipher, false) })
		return nil, err
	}
	s.endTOTPSetup(ctx, userID)
	return codes, nil
}

func (s *service) DisableTOTP(ctx context.Context, userID int64, proof StepUpInput) error {
	if _, err := s.confirmFactorChange(ctx, userID, proof); err != nil {
		return err
	}
	ctx, release, err := s.tfrepo.BeginFactorChange(ctx, userID)
	if err != nil {
		return err
	}
	defer release()
	enabled, _, err := s.tfrepo.GetTOTPState(ctx, userID)
	if err != nil {
		return err
	}
	if !enabled {
		return ErrTOTPNotEnabled
	}
	keys, err := s.tfrepo.ListWebAuthnCredentials(ctx, userID)
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		if err := s.tfrepo.CreateRecoveryCodes(ctx, userID, nil); err != nil {
			return err
		}
	}
	return s.repo.SetTOTP(ctx, userID, "", false)
}

func (s *service) registrationRows(ctx context.Context, userID int64) ([]WebAuthnCredentialRow, error) {
	rows, err := s.tfrepo.ListWebAuthnCredentials(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(rows) >= maxPasskeys {
		return nil, ErrPasskeyLimit
	}
	return rows, nil
}

func (s *service) BeginWebAuthnRegistration(ctx context.Context, userID int64, proof StepUpInput) (*protocol.CredentialCreation, error) {
	if s.webauthn == nil {
		return nil, ErrWebAuthnNotConfigured
	}
	u, err := s.confirmFactorChange(ctx, userID, proof)
	if err != nil {
		return nil, err
	}
	rows, err := s.registrationRows(ctx, userID)
	if err != nil {
		return nil, err
	}
	// Passkeys of another address mean nothing to the browser here, so the same security key
	// can be added again.
	creds := s.credentialsHere(rows)
	exclude := make([]protocol.CredentialDescriptor, 0, len(creds))
	for _, c := range creds {
		exclude = append(exclude, c.Descriptor())
	}
	creation, sessionData, err := s.webauthn.BeginRegistration(webauthnUser{user: u, credentials: creds}, webauthn.WithExclusions(exclude))
	if err != nil {
		return nil, err
	}
	sessionBytes, err := json.Marshal(sessionData)
	if err != nil {
		return nil, err
	}
	if st := s.ephemeral(); st != nil {
		if err := st.Put(ctx, authNSWebAuthnReg, fmt.Sprint(userID), sessionBytes, mfaCeremonyTTL); err != nil {
			return nil, err
		}
	} else if err := s.redis.Set(ctx, s.webauthnRegKey(userID), sessionBytes, mfaCeremonyTTL).Err(); err != nil {
		return nil, err
	}
	return creation, nil
}

func (s *service) FinishWebAuthnRegistration(ctx context.Context, userID int64, name string, body []byte) ([]string, error) {
	if s.webauthn == nil {
		return nil, ErrWebAuthnNotConfigured
	}
	u, err := s.repo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrInvalidCredentials
	}
	ctx, release, err := s.tfrepo.BeginFactorChange(ctx, userID)
	if err != nil {
		return nil, err
	}
	defer release()
	sessionRaw, err := s.takeMFAState(ctx, authNSWebAuthnReg, fmt.Sprint(userID), s.webauthnRegKey(userID))
	if err != nil {
		return nil, err
	}
	// Recheck under the factor lock in case another enrollment finished.
	rows, err := s.registrationRows(ctx, userID)
	if err != nil {
		return nil, err
	}
	var sessionData webauthn.SessionData
	if err := json.Unmarshal(sessionRaw, &sessionData); err != nil {
		return nil, ErrMFATokenInvalid
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(bytes.NewReader(body))
	if err != nil {
		return nil, ErrInvalidWebAuthnResponse
	}
	cred, err := s.webauthn.CreateCredential(webauthnUser{user: u}, sessionData, parsed)
	if err != nil {
		return nil, ErrInvalidWebAuthnResponse
	}
	credJSON, err := json.Marshal(cred)
	if err != nil {
		return nil, err
	}
	displayName := strings.TrimSpace(name)
	if displayName == "" {
		displayName = "Passkey"
	}
	if r := []rune(displayName); len(r) > maxPasskeyNameRunes {
		displayName = string(r[:maxPasskeyNameRunes])
	}
	row := &WebAuthnCredentialRow{
		UserID:       userID,
		CredentialID: base64.RawURLEncoding.EncodeToString(cred.ID),
		Credential:   credJSON,
		Name:         displayName,
	}
	// Known already: refused here, so that undoing a failed write below can only take back
	// what this enrollment wrote.
	if slices.ContainsFunc(rows, func(r WebAuthnCredentialRow) bool { return r.CredentialID == row.CredentialID }) {
		return nil, ErrInvalidWebAuthnResponse
	}
	codes, err := prepareRecoveryCodes(ctx, s.tfrepo, userID)
	if err != nil {
		return nil, err
	}
	if err := s.tfrepo.CreateWebAuthnCredential(ctx, row); err != nil {
		if !errors.Is(err, ErrInvalidWebAuthnResponse) {
			undoFactor(ctx, userID, func(ctx context.Context) error {
				return s.tfrepo.DeleteWebAuthnCredential(ctx, userID, row.CredentialID)
			})
		}
		return nil, err
	}
	return codes, nil
}

func (s *service) DeleteWebAuthnCredential(ctx context.Context, userID int64, credentialID string, proof StepUpInput) error {
	if _, err := s.confirmFactorChange(ctx, userID, proof); err != nil {
		return err
	}
	ctx, release, err := s.tfrepo.BeginFactorChange(ctx, userID)
	if err != nil {
		return err
	}
	defer release()
	row, err := s.tfrepo.GetWebAuthnCredential(ctx, userID, credentialID)
	if err != nil {
		return err
	}
	if row == nil {
		return ErrWebAuthnCredentialNotFound
	}
	enabled, _, err := s.tfrepo.GetTOTPState(ctx, userID)
	if err != nil {
		return err
	}
	if !enabled {
		keys, err := s.tfrepo.ListWebAuthnCredentials(ctx, userID)
		if err != nil {
			return err
		}
		if len(keys) <= 1 {
			if err := s.tfrepo.CreateRecoveryCodes(ctx, userID, nil); err != nil {
				return err
			}
		}
	}
	return s.tfrepo.DeleteWebAuthnCredential(ctx, userID, credentialID)
}

// AdminRegenerateRecoveryCodes issues a fresh batch of recovery codes for a user, replaces the
// stored set with their hashes, and returns the plaintext codes. Unlike the self-service
// RegenerateRecoveryCodes it takes no password and no second factor - it is for an instance admin acting on behalf
// of a user locked out of their account; the caller must have already checked admin authority.
// The codes only help someone who also has the account password (they bypass the 2FA step, not
// the password), so delivering them to the user by email is safe.
func AdminRegenerateRecoveryCodes(ctx context.Context, tfrepo TwoFactorRepository, userID int64) ([]string, error) {
	return regenerateRecoveryCodes(ctx, tfrepo, userID)
}

func (s *service) RegenerateRecoveryCodes(ctx context.Context, userID int64, proof StepUpInput) ([]string, error) {
	if _, err := s.confirmFactorChange(ctx, userID, proof); err != nil {
		return nil, err
	}
	return regenerateRecoveryCodes(ctx, s.tfrepo, userID)
}

func hasSecondFactor(ctx context.Context, repo TwoFactorRepository, userID int64) (bool, error) {
	enabled, _, err := repo.GetTOTPState(ctx, userID)
	if err != nil || enabled {
		return enabled, err
	}
	keys, err := repo.ListWebAuthnCredentials(ctx, userID)
	return len(keys) != 0, err
}

func regenerateRecoveryCodes(ctx context.Context, repo TwoFactorRepository, userID int64) ([]string, error) {
	ctx, release, err := repo.BeginFactorChange(ctx, userID)
	if err != nil {
		return nil, err
	}
	defer release()
	active, err := hasSecondFactor(ctx, repo, userID)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, ErrNoSecondFactor
	}
	return issueRecoveryCodes(ctx, repo, userID)
}

// Called under the settings lock, before saving the new factor. First enrollment
// always replaces any leftover codes from older versions. An additional factor
// keeps the current set unless every code has been used.
func prepareRecoveryCodes(ctx context.Context, repo TwoFactorRepository, userID int64) ([]string, error) {
	active, err := hasSecondFactor(ctx, repo, userID)
	if err != nil {
		return nil, err
	}
	if active {
		remaining, err := repo.CountUnusedRecoveryCodes(ctx, userID)
		if err != nil || remaining > 0 {
			return nil, err
		}
	}
	return issueRecoveryCodes(ctx, repo, userID)
}

func issueRecoveryCodes(ctx context.Context, tfrepo TwoFactorRepository, userID int64) ([]string, error) {
	codes, err := generateRecoveryCodes()
	if err != nil {
		return nil, err
	}
	hashes := make([]string, len(codes))
	for i, c := range codes {
		hashes[i] = hashRecoveryCode(c)
	}
	if err := tfrepo.CreateRecoveryCodes(ctx, userID, hashes); err != nil {
		return nil, err
	}
	return codes, nil
}

// confirmFactorChange is the check in front of every second-factor change, adding one
// included: the password and, when the account has a second factor, that too. Without the
// second half a stolen password could strip the factor, replace the recovery codes or enroll a
// passkey of its own, and then pass every other check that asks for one. Somebody who has lost
// all of it can still get new recovery codes from an instance administrator.
//
// Wrong passwords and codes count against the account's hourly budget, the one an email change
// and an account deletion use (verifyStepUp): the per-address limiter on the routes does not
// stop somebody who guesses from many addresses. Getting it right does not reset that budget -
// the same budget bounds guesses at a six-digit code, which a known password must not refill.
//
// It takes an SSO step-up token too (passwordMatches), and returns the uncached account row.
func (s *service) confirmFactorChange(ctx context.Context, userID int64, proof StepUpInput) (*User, error) {
	if proof.Password == "" {
		return nil, ErrFactorPasswordRequired
	}
	proof, err := proof.normalized()
	if err != nil {
		return nil, err
	}
	u, err := s.repo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrInvalidCredentials
	}
	if locked, err := s.reauthLocked(ctx, userID); err != nil {
		return nil, err
	} else if locked {
		return nil, ErrReauthLocked
	}
	real, err := passwordMatches(ctx, s.repo, u, proof.Password)
	if err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			s.countReauthFailure(ctx, userID)
		}
		return nil, err
	}
	if err := s.checkSecondFactor(ctx, real, proof); err != nil {
		return nil, err
	}
	return real, nil
}

// loadCredentials returns the account's passkeys that work at this address, and every stored
// row.
func (s *service) loadCredentials(ctx context.Context, userID int64) ([]webauthn.Credential, []WebAuthnCredentialRow, error) {
	rows, err := s.tfrepo.ListWebAuthnCredentials(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	return s.credentialsHere(rows), rows, nil
}

func decodeCredential(row WebAuthnCredentialRow) (webauthn.Credential, error) {
	var c webauthn.Credential
	if err := json.Unmarshal(row.Credential, &c); err != nil {
		return c, err
	}
	// Older versions saved CloneWarning. The library sets it on a bad
	// assertion but never clears it. Judge this assertion against the
	// stored counter without carrying over an earlier warning.
	c.Authenticator.CloneWarning = false
	return c, nil
}

// Use the exact stored bytes used for validation, including fields from older
// versions that would be lost by decoding and re-encoding the credential.
func (s *service) persistCredential(ctx context.Context, rows []WebAuthnCredentialRow, cred *webauthn.Credential) error {
	data, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	id := base64.RawURLEncoding.EncodeToString(cred.ID)
	for _, row := range rows {
		if row.CredentialID == id {
			return s.tfrepo.UpdateWebAuthnCredential(ctx, row, data, time.Now().UTC())
		}
	}
	return ErrInvalidWebAuthnResponse
}
