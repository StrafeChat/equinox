package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

// ErrPasswordRequired is a step-up without the password.
var ErrPasswordRequired = errors.New("password required")

// StepUp re-authenticates a session's person before something that cannot be undone
// (deleting the account): the password, and a TOTP code or a recovery code when the account
// has a second factor - the same check, and the same hourly budget of failures, as an email
// change (verifyStepUp). u is the session user; the account is re-read uncached first. It
// returns that fresh row.
func (s *service) StepUp(ctx context.Context, u *User, password, code, recovery string) (*User, error) {
	if password == "" {
		return nil, ErrPasswordRequired
	}
	code, recovery = strings.TrimSpace(code), strings.TrimSpace(recovery)
	if code != "" && recovery != "" {
		return nil, ErrStepUpBothCodes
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
	return s.verifyStepUp(ctx, cur, password, code, recovery)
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
