package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/StrafeChat/equinox/internal/logger"
)

// ErrPasskeyStepUpExpired is a passkey answer to a challenge that was never given, was
// already used, or is too old.
var ErrPasskeyStepUpExpired = errors.New("this passkey check was not started or has expired - try again")

func (s *service) passkeyStepUpKey(userID int64) string {
	return s.redisPrefix + "webauthn:stepup:" + fmt.Sprint(userID)
}

// BeginPasskeyStepUp starts the passkey half of a step-up (StepUpInput.Passkey) for a
// signed-in person. It proves nothing yet: the answer goes with the password in the request
// it confirms, which is where both are checked.
func (s *service) BeginPasskeyStepUp(ctx context.Context, userID int64) (*protocol.CredentialAssertion, error) {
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
	raw, err := json.Marshal(sessionData)
	if err != nil {
		return nil, err
	}
	if st := s.ephemeral(); st != nil {
		err = st.Put(ctx, authNSWebAuthnStepUp, fmt.Sprint(userID), raw, mfaCeremonyTTL)
	} else {
		err = s.redis.Set(ctx, s.passkeyStepUpKey(userID), raw, mfaCeremonyTTL).Err()
	}
	if err != nil {
		return nil, err
	}
	return assertion, nil
}

// checkPasskeyStepUp verifies the answer to the challenge BeginPasskeyStepUp gave. The
// challenge is spent whatever comes of it, so an answer confirms one request.
func (s *service) checkPasskeyStepUp(ctx context.Context, u *User, body []byte) error {
	if s.webauthn == nil {
		return ErrWebAuthnNotConfigured
	}
	raw, err := s.takeMFAState(ctx, authNSWebAuthnStepUp, fmt.Sprint(u.ID), s.passkeyStepUpKey(u.ID))
	if errors.Is(err, ErrMFATokenInvalid) {
		return ErrPasskeyStepUpExpired
	}
	if err != nil {
		return err
	}
	return s.checkAssertion(ctx, u, raw, body)
}

// checkAssertion validates a passkey's answer against the stored ceremony and saves its
// counter. The caller has already taken the ceremony out of the store.
func (s *service) checkAssertion(ctx context.Context, u *User, ceremony, body []byte) error {
	var sessionData webauthn.SessionData
	if err := json.Unmarshal(ceremony, &sessionData); err != nil {
		return ErrInvalidWebAuthnResponse
	}
	creds, rows, err := s.loadCredentials(ctx, u.ID)
	if err != nil {
		return err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(bytes.NewReader(body))
	if err != nil {
		return ErrInvalidWebAuthnResponse
	}
	updated, err := s.webauthn.ValidateLogin(webauthnUser{user: u, credentials: creds}, sessionData, parsed)
	if err != nil || updated.Authenticator.CloneWarning {
		return ErrInvalidWebAuthnResponse
	}
	return s.persistCredential(ctx, rows, updated)
}

// passkeyWorksHere reports whether a browser can offer this passkey at the instance's present
// address. A passkey belongs for good to the hostname it was made on, so one from before the
// instance moved cannot answer, and offering it only leads to a prompt that finds nothing. It
// is still a second factor of the account: what no longer works is refused, never waived.
// A record too old to say where it was made is taken to work.
func (s *service) passkeyWorksHere(c *webauthn.Credential) bool {
	if s.webauthn == nil {
		return false
	}
	made := passkeyRPHash(c)
	if made == nil {
		return true
	}
	here := sha256.Sum256([]byte(s.webauthn.Config.RPID))
	return bytes.Equal(made, here[:])
}

// passkeyRPHash is the hash of the relying party ID the authenticator bound the passkey to.
func passkeyRPHash(c *webauthn.Credential) []byte {
	if len(c.Attestation.Object) == 0 {
		return nil
	}
	var att protocol.AttestationObject
	if webauthncbor.Unmarshal(c.Attestation.Object, &att) != nil || len(att.RawAuthData) < sha256.Size {
		return nil
	}
	return att.RawAuthData[:sha256.Size]
}

// passkeyMadeOn is the hostname the passkey was registered on, "" when not recorded.
func passkeyMadeOn(c *webauthn.Credential) string {
	var client struct {
		Origin string `json:"origin"`
	}
	if json.Unmarshal(c.Attestation.ClientDataJSON, &client) != nil {
		return ""
	}
	u, err := url.Parse(client.Origin)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// credentialsHere is the passkeys among the rows that work at this address. A row that cannot
// be read is left out like one of another address: it must not keep anybody from signing in
// with the factors that do work.
func (s *service) credentialsHere(rows []WebAuthnCredentialRow) []webauthn.Credential {
	here := make([]webauthn.Credential, 0, len(rows))
	for _, row := range rows {
		c, err := decodeCredential(row)
		if err != nil {
			logger.Err("auth", err, map[string]any{"stage": "passkey_decode", "user_id": row.UserID})
			continue
		}
		if s.passkeyWorksHere(&c) {
			here = append(here, c)
		}
	}
	return here
}

// passkeyView is a row of the person's passkey list.
func (s *service) passkeyView(row WebAuthnCredentialRow) WebAuthnCredentialView {
	v := WebAuthnCredentialView{ID: row.CredentialID, Name: row.Name, CreatedAt: row.CreatedAt, LastUsedAt: row.LastUsedAt}
	c, err := decodeCredential(row)
	if err != nil {
		return v
	}
	if v.Usable = s.passkeyWorksHere(&c); !v.Usable {
		v.MadeOn = passkeyMadeOn(&c)
	}
	return v
}

// undoFactor takes back a second factor whose enrollment failed in storage. Such an error does
// not say whether the write took effect, and a factor the person was told had failed, with
// recovery codes they never saw, would lock them out. The reverse write comes after the failed
// one, so it settles it either way.
func undoFactor(ctx context.Context, userID int64, undo func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := undo(ctx); err != nil && !errors.Is(err, ErrWebAuthnCredentialNotFound) {
		logger.Err("auth", err, map[string]any{"stage": "undo_factor", "user_id": userID})
	}
}
