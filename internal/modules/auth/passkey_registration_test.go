package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/StrafeChat/equinox/internal/redistest"
)

func TestPasskeyRegistration(t *testing.T) {
	for _, backend := range []string{"Redis", "regional"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			s, users := ssoTestService(t, "off")
			const uid = 101
			addPasswordUser(t, users, uid, "tester@example.org", "test password")
			if backend == "Redis" {
				s.redis, _ = redistest.New()
				defer s.redis.Close()
			} else {
				s.authState = newMemEphemeralStore()
			}
			var err error
			s.webauthn, err = webauthn.New(&webauthn.Config{RPID: "chat.example.org", RPDisplayName: "Test", RPOrigins: []string{"https://chat.example.org"}})
			if err != nil {
				t.Fatal(err)
			}
			begin := func() error {
				_, err := s.BeginWebAuthnRegistration(ctx, uid, StepUpInput{Password: "test password", RecoveryCode: "AAAAA-11111"})
				return err
			}
			finish := func() error {
				_, err := s.FinishWebAuthnRegistration(ctx, uid, "key", nil)
				return err
			}
			if err := begin(); err != nil {
				t.Fatal(err)
			}
			if err := finish(); !errors.Is(err, ErrInvalidWebAuthnResponse) {
				t.Fatalf("invalid response: %v", err)
			}
			if err := finish(); !errors.Is(err, ErrMFATokenInvalid) {
				t.Errorf("reused ceremony: %v", err)
			}
			if err := begin(); err != nil {
				t.Fatal(err)
			}
			// Another enrollment reached the limit between begin and finish.
			tf := s.tfrepo.(*memTwoFactor)
			tf.passkeys[uid] = 20
			if err := tf.CreateRecoveryCodes(ctx, uid, []string{hashRecoveryCode("AAAAA-11111")}); err != nil {
				t.Fatal(err)
			}
			for _, op := range []func() error{finish, begin} {
				err := op()
				if status, code := twoFactorErrorStatus(err); status != 409 || code != "passkey_limit" {
					t.Errorf("at limit: %v (%d %s)", err, status, code)
				}
			}
			tf.passkeys[uid] = 0
			if err := begin(); err != nil {
				t.Fatalf("after removal: %v", err)
			}
		})
	}
}
