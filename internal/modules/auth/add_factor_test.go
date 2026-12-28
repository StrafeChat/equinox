package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gofiber/fiber/v3"
	"github.com/pquerna/otp/totp"

	"github.com/StrafeChat/equinox/internal/redistest"
)

// totpUsers and totpFactors keep the authenticator state the way the users row does: a secret
// that is pending until it is switched on.
type totpState struct {
	cipher  string
	enabled bool
}

type totpUsers struct {
	*memUsers
	st *totpState
}

func (u totpUsers) SetTOTP(_ context.Context, _ int64, cipher string, enabled bool) error {
	*u.st = totpState{cipher, enabled}
	return nil
}

type totpFactors struct {
	*memTwoFactor
	st *totpState
}

func (f totpFactors) GetTOTPState(context.Context, int64) (bool, string, error) {
	return f.st.enabled, f.st.cipher, nil
}

const (
	factorUID  = 101
	factorPass = "test password"
)

func addFactorService(t *testing.T, backend string) (*service, *totpState) {
	t.Helper()
	s, users := ssoTestService(t, "off")
	addPasswordUser(t, users, factorUID, "person@example.org", factorPass)
	st := &totpState{}
	s.repo, s.tfrepo = totpUsers{users, st}, totpFactors{newMemTwoFactor(), st}
	s.cfg.TwoFactor.TOTPEncryptionKey = strings.Repeat("ab", 32)
	s.redis, _ = redistest.New()
	t.Cleanup(func() { s.redis.Close() })
	if backend == "regional" {
		s.authState = newMemEphemeralStore()
	}
	var err error
	s.webauthn, err = webauthn.New(&webauthn.Config{RPID: "chat.example.org", RPDisplayName: "Test", RPOrigins: []string{"https://chat.example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	return s, st
}

func codeFor(t *testing.T, secret string) string {
	t.Helper()
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestAddingAFactorNeedsThePassword(t *testing.T) {
	for _, backend := range []string{"Redis", "regional"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			s, st := addFactorService(t, backend)
			for _, tc := range []struct {
				password string
				want     error
			}{{"", ErrFactorPasswordRequired}, {"wrong", ErrInvalidCredentials}} {
				if _, _, err := s.SetupTOTP(ctx, factorUID, StepUpInput{Password: tc.password}); !errors.Is(err, tc.want) {
					t.Errorf("app with %q: %v, want %v", tc.password, err, tc.want)
				}
				if _, err := s.BeginWebAuthnRegistration(ctx, factorUID, StepUpInput{Password: tc.password}); !errors.Is(err, tc.want) {
					t.Errorf("passkey with %q: %v, want %v", tc.password, err, tc.want)
				}
			}
			if st.cipher != "" {
				t.Fatal("a refused setup stored a secret")
			}
			if _, err := s.FinishWebAuthnRegistration(ctx, factorUID, "key", nil); !errors.Is(err, ErrMFATokenInvalid) {
				t.Errorf("finishing a passkey nobody started: %v", err)
			}

			secret, _, err := s.SetupTOTP(ctx, factorUID, StepUpInput{Password: factorPass})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.EnableTOTP(ctx, factorUID, "000000x"); !errors.Is(err, ErrInvalidTOTPCode) {
				t.Fatalf("a mistyped code: %v", err)
			}
			codes, err := s.EnableTOTP(ctx, factorUID, codeFor(t, secret))
			if err != nil || len(codes) == 0 || !st.enabled {
				t.Fatalf("the right code after a mistyped one: %d codes, enabled %v, %v", len(codes), st.enabled, err)
			}
		})
	}
}

// A secret put in the row without the password (by a session alone, before the password was
// asked for) can never be switched on, even by whoever knows it.
func TestPlantedAuthenticatorSecretCannotBeEnabled(t *testing.T) {
	for _, backend := range []string{"Redis", "regional"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			s, st := addFactorService(t, backend)
			key, err := totp.Generate(totp.GenerateOpts{Issuer: "x", AccountName: "x"})
			if err != nil {
				t.Fatal(err)
			}
			planted, err := encryptTOTPSecret(s.cfg.TwoFactor.TOTPEncryptionKey, key.Secret())
			if err != nil {
				t.Fatal(err)
			}
			st.cipher = planted
			if _, err := s.EnableTOTP(ctx, factorUID, codeFor(t, key.Secret())); !errors.Is(err, ErrTOTPNotSetUp) {
				t.Fatalf("no setup was started: %v", err)
			}
			// Nor by riding on a setup the owner has open.
			if _, _, err := s.SetupTOTP(ctx, factorUID, StepUpInput{Password: factorPass}); err != nil {
				t.Fatal(err)
			}
			st.cipher = planted
			if _, err := s.EnableTOTP(ctx, factorUID, codeFor(t, key.Secret())); !errors.Is(err, ErrTOTPNotSetUp) || st.enabled {
				t.Fatalf("somebody else's setup: %v", err)
			}
		})
	}
}

// Wrong passwords use up the account's hourly budget whichever change they are tried on, and
// a right one does not refill it.
func TestFactorPasswordGuessesAreCounted(t *testing.T) {
	ctx := context.Background()
	s, _ := addFactorService(t, "Redis")
	if _, _, err := s.SetupTOTP(ctx, factorUID, StepUpInput{Password: factorPass}); err != nil {
		t.Fatal(err)
	}
	tries := []func(string) error{
		func(p string) error { _, _, err := s.SetupTOTP(ctx, factorUID, StepUpInput{Password: p}); return err },
		func(p string) error {
			_, err := s.BeginWebAuthnRegistration(ctx, factorUID, StepUpInput{Password: p})
			return err
		},
		func(p string) error { return s.DisableTOTP(ctx, factorUID, StepUpInput{Password: p}) },
		func(p string) error {
			return s.DeleteWebAuthnCredential(ctx, factorUID, "key", StepUpInput{Password: p})
		},
		func(p string) error {
			_, err := s.RegenerateRecoveryCodes(ctx, factorUID, StepUpInput{Password: p})
			return err
		},
	}
	for i := range emailChangeReauthMax {
		if i == emailChangeReauthMax-1 {
			if err := tries[0](factorPass); err != nil {
				t.Fatalf("the right password before the budget is used up: %v", err)
			}
		}
		if err := tries[i%len(tries)]("wrong"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	for i, try := range tries {
		if err := try(factorPass); !errors.Is(err, ErrReauthLocked) {
			t.Errorf("change %d after %d wrong guesses: %v", i, emailChangeReauthMax, err)
		}
	}
	if _, err := s.StepUp(ctx, &User{ID: factorUID, Email: "person@example.org"}, StepUpInput{Password: factorPass}); !errors.Is(err, ErrReauthLocked) {
		t.Errorf("the other password checks share the budget: %v", err)
	}
}

func TestAddFactorOverHTTP(t *testing.T) {
	s, _ := addFactorService(t, "Redis")
	h := NewHandler(s)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(LocalsKeyUser, &User{ID: factorUID})
		c.Locals(LocalsKeySession, &Session{UserID: factorUID, SessionID: 1})
		return c.Next()
	})
	app.Post("/totp/setup", h.SetupTOTP)
	app.Post("/webauthn/register/begin", h.BeginWebAuthnRegistration)
	for _, path := range []string{"/totp/setup", "/webauthn/register/begin"} {
		for _, tc := range []struct {
			body   string
			status int
			code   string
		}{
			{"", 400, "password_required"}, // what an app from before this sends
			{`{"password":""}`, 400, "password_required"},
			{`{"password":"wrong"}`, 401, "invalid_password"},
			{`{"password":"test password"}`, 200, ""},
		} {
			res, err := app.Test(httptest.NewRequest("POST", path, strings.NewReader(tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Code string `json:"code"`
			}
			_ = json.NewDecoder(res.Body).Decode(&out)
			res.Body.Close()
			if res.StatusCode != tc.status || out.Code != tc.code {
				t.Errorf("%s %s: HTTP %d %q, want %d %q", path, tc.body, res.StatusCode, out.Code, tc.status, tc.code)
			}
		}
	}
}
