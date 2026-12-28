package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// The checks StepUp makes before reading anything: a missing password and two codes at once.
func TestStepUpRefusesBadInputFirst(t *testing.T) {
	s := &service{}
	u := &User{ID: 1}
	if _, err := s.StepUp(context.Background(), u, StepUpInput{}); !errors.Is(err, ErrPasswordRequired) {
		t.Errorf("no password: %v", err)
	}
	if _, err := s.StepUp(context.Background(), u, StepUpInput{Password: "pw", Code: "123456", RecoveryCode: "ABCD-EFGH"}); !errors.Is(err, ErrStepUpBothCodes) {
		t.Errorf("both codes: %v", err)
	}
}

func TestStepUpErrorStatus(t *testing.T) {
	cases := map[error]int{
		ErrPasswordRequired:        http.StatusBadRequest,
		ErrStepUpBothCodes:         http.StatusBadRequest,
		ErrSecondFactorRequired:    http.StatusForbidden,
		ErrReauthLocked:            http.StatusTooManyRequests,
		ErrInvalidWebAuthnResponse: http.StatusUnauthorized,
		ErrPasskeyStepUpExpired:    http.StatusConflict,
		ErrInvalidCredentials:      http.StatusUnauthorized,
		ErrInvalidTOTPCode:         http.StatusUnauthorized,
		ErrInvalidRecoveryCode:     http.StatusUnauthorized,
	}
	for err, want := range cases {
		if got, _ := StepUpErrorStatus(err); got != want {
			t.Errorf("%v: %d, want %d", err, got, want)
		}
	}
	if got, _ := StepUpErrorStatus(errors.New("other")); got != 0 {
		t.Errorf("other error mapped to %d", got)
	}
}
