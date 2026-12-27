package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// ErrPasswordRequired is a step-up without the password.
var ErrPasswordRequired = errors.New("password required")

// StepUpInput is what a person confirms something with: the password and, when the account
// has a second factor, exactly one of a TOTP code, a recovery code and a passkey's answer to
// BeginPasskeyStepUp (the PublicKeyCredential as the browser produced it).
type StepUpInput struct {
	Password     string
	Code         string
	RecoveryCode string
	Passkey      json.RawMessage
}

// normalized trims the codes and refuses more than one second factor.
func (in StepUpInput) normalized() (StepUpInput, error) {
	in.Code, in.RecoveryCode = strings.TrimSpace(in.Code), strings.TrimSpace(in.RecoveryCode)
	if in.Passkey = bytes.TrimSpace(in.Passkey); bytes.Equal(in.Passkey, []byte("null")) {
		in.Passkey = nil
	}
	given := 0
	for _, has := range []bool{in.Code != "", in.RecoveryCode != "", len(in.Passkey) > 0} {
		if has {
			given++
		}
	}
	if given > 1 {
		return in, ErrStepUpBothCodes
	}
	return in, nil
}

// StepUp re-authenticates a session's person before something that cannot be undone
// (deleting the account): the password, and the second factor when the account has one -
// the same check, and the same hourly budget of failures, as an email change
// (verifyStepUp). u is the session user; the account is re-read uncached first. It
// returns that fresh row.
func (s *service) StepUp(ctx context.Context, u *User, in StepUpInput) (*User, error) {
	if in.Password == "" {
		return nil, ErrPasswordRequired
	}
	in, err := in.normalized()
	if err != nil {
		return nil, err
	}
	cur, err := s.freshUser(ctx, u)
	if err != nil {
		return nil, err
	}
	if locked, err := s.reauthLocked(ctx, cur.ID); err != nil {
		return nil, err
	} else if locked {
		return nil, ErrReauthLocked
	}
	return s.verifyStepUp(ctx, cur, in)
}

// StepUpErrorStatus is the HTTP status and code for an error StepUp returns (0, "" for any
// other error), for handlers outside this package.
func StepUpErrorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, ErrPasswordRequired), errors.Is(err, ErrStepUpBothCodes):
		return http.StatusBadRequest, "invalid_body"
	case errors.Is(err, ErrSecondFactorRequired):
		return http.StatusForbidden, "mfa_required"
	case errors.Is(err, ErrReauthLocked):
		return http.StatusTooManyRequests, "reauth_locked"
	}
	return twoFactorErrorStatus(err)
}
