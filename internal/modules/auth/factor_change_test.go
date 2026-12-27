package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

// factorChanges are all five ways to change an account's second factors.
func factorChanges(s *service, passkey string) map[string]func(StepUpInput) error {
	ctx := context.Background()
	return map[string]func(StepUpInput) error{
		"add app":        func(p StepUpInput) error { _, _, err := s.SetupTOTP(ctx, factorUID, p); return err },
		"add passkey":    func(p StepUpInput) error { _, err := s.BeginWebAuthnRegistration(ctx, factorUID, p); return err },
		"remove app":     func(p StepUpInput) error { return s.DisableTOTP(ctx, factorUID, p) },
		"remove passkey": func(p StepUpInput) error { return s.DeleteWebAuthnCredential(ctx, factorUID, passkey, p) },
		"new codes":      func(p StepUpInput) error { _, err := s.RegenerateRecoveryCodes(ctx, factorUID, p); return err },
	}
}

// Somebody with a session and the password must not get around the second factor by taking it
// off, replacing its recovery codes, or adding one of their own.
func TestChangingAFactorNeedsTheFactor(t *testing.T) {
	for _, backend := range []string{"Redis", "regional"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			s, rows, st := passkeyService(t, backend)
			key, codes := enroll(t, s, keyHost, "key-one")
			id := rows.rows[0].CredentialID
			for name, try := range factorChanges(s, id) {
				if err := try(StepUpInput{Password: factorPass}); !errors.Is(err, ErrSecondFactorRequired) {
					t.Errorf("%s with the password alone: %v", name, err)
				}
				if err := try(StepUpInput{Password: factorPass, RecoveryCode: codes[0], Code: "123456"}); !errors.Is(err, ErrStepUpBothCodes) {
					t.Errorf("%s with two factors: %v", name, err)
				}
				// The password is checked first, so this spends no code.
				if err := try(StepUpInput{Password: "wrong", RecoveryCode: codes[0]}); !errors.Is(err, ErrInvalidCredentials) {
					t.Errorf("%s with a wrong password: %v", name, err)
				}
			}
			if n, _ := s.tfrepo.CountUnusedRecoveryCodes(ctx, factorUID); n != len(codes) || len(rows.rows) != 1 || st.cipher != "" {
				t.Fatalf("something changed: %d codes, %d passkeys, app %+v", n, len(rows.rows), st)
			}

			prove := func() StepUpInput {
				a, err := s.BeginPasskeyStepUp(ctx, factorUID)
				if err != nil {
					t.Fatal(err)
				}
				return StepUpInput{Password: factorPass, Passkey: key.answer(a)}
			}
			enroll(t, s, keyHost, "key-two", prove())
			secret, _, err := s.SetupTOTP(ctx, factorUID, prove())
			if err != nil {
				t.Fatal(err)
			}
			code := codeFor(t, secret)
			if _, err := s.EnableTOTP(ctx, factorUID, code); err != nil {
				t.Fatal(err)
			}
			// The code that switched the app on is spent.
			if err := s.DisableTOTP(ctx, factorUID, StepUpInput{Password: factorPass, Code: code}); !errors.Is(err, ErrInvalidTOTPCode) {
				t.Errorf("the same code again: %v", err)
			}
			fresh, err := s.RegenerateRecoveryCodes(ctx, factorUID, prove())
			if err != nil || len(fresh) == 0 {
				t.Fatalf("new codes: %d, %v", len(fresh), err)
			}
			if err := s.DisableTOTP(ctx, factorUID, StepUpInput{Password: factorPass, RecoveryCode: codes[0]}); !errors.Is(err, ErrInvalidRecoveryCode) {
				t.Errorf("a replaced recovery code: %v", err)
			}
			if err := s.DisableTOTP(ctx, factorUID, StepUpInput{Password: factorPass, RecoveryCode: fresh[0]}); err != nil || st.enabled {
				t.Errorf("remove the app: %v, still on %v", err, st.enabled)
			}
			for len(rows.rows) > 0 {
				if err := s.DeleteWebAuthnCredential(ctx, factorUID, rows.rows[len(rows.rows)-1].CredentialID, prove()); err != nil {
					t.Fatal(err)
				}
			}
			// With nothing left, the password is enough to start again.
			if err := factorChanges(s, id)["add passkey"](StepUpInput{Password: factorPass}); err != nil {
				t.Errorf("starting again: %v", err)
			}
		})
	}
}

// Codes can be guessed here too, so they are counted, and getting one right refills nothing.
func TestFactorChangeCodeGuessesAreCounted(t *testing.T) {
	s, rows, _ := passkeyService(t, "Redis")
	_, codes := enroll(t, s, keyHost, "key-one")
	changes := factorChanges(s, rows.rows[0].CredentialID)
	guess := func(n int) {
		for range n {
			if err := changes["new codes"](StepUpInput{Password: factorPass, RecoveryCode: "AAAAA-11111"}); !errors.Is(err, ErrInvalidRecoveryCode) {
				t.Fatalf("a guess: %v", err)
			}
		}
	}
	guess(emailChangeReauthMax - 1)
	if err := changes["add passkey"](StepUpInput{Password: factorPass, RecoveryCode: codes[0]}); err != nil {
		t.Fatal(err)
	}
	guess(1)
	for name, try := range changes {
		if err := try(StepUpInput{Password: factorPass, RecoveryCode: codes[1]}); !errors.Is(err, ErrReauthLocked) {
			t.Errorf("%s after %d guesses: %v", name, emailChangeReauthMax, err)
		}
	}
}

func TestFactorChangeOverHTTP(t *testing.T) {
	s, _, _ := passkeyService(t, "Redis")
	key, codes := enroll(t, s, keyHost, "key-one")
	h := NewHandler(s)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(LocalsKeyUser, &User{ID: factorUID})
		c.Locals(LocalsKeySession, &Session{UserID: factorUID, SessionID: 1})
		return c.Next()
	})
	app.Post("/codes", h.RegenerateRecoveryCodes)
	a, err := s.BeginPasskeyStepUp(context.Background(), factorUID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body   map[string]any
		status int
		code   string
	}{
		{map[string]any{"password": factorPass}, 403, "mfa_required"}, // what an app from before this sends
		{map[string]any{"password": factorPass, "code": "123456", "recovery_code": codes[0]}, 400, "invalid_body"},
		{map[string]any{"password": factorPass, "recovery_code": "AAAAA-11111"}, 401, "invalid_recovery_code"},
		{map[string]any{"password": factorPass, "passkey": key.answer(a)}, 200, ""},
		{map[string]any{"password": factorPass, "recovery_code": codes[0]}, 401, "invalid_recovery_code"}, // replaced by the last one
	} {
		body, _ := json.Marshal(tc.body)
		res, err := app.Test(httptest.NewRequest("POST", "/codes", strings.NewReader(string(body))))
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if res.StatusCode != tc.status || out.Code != tc.code {
			t.Errorf("%s: HTTP %d %q, want %d %q", body, res.StatusCode, out.Code, tc.status, tc.code)
		}
	}
}
