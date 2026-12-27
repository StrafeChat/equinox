package auth

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestRemoveLastFactor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		totp       bool
		keys       int
		removeTOTP bool
		want       int
	}{
		{"last TOTP", true, 0, true, 0},
		{"last passkey", false, 1, false, 0},
		{"TOTP remains", true, 1, false, 1},
		{"passkey remains", true, 1, true, 1},
		{"second passkey remains", false, 2, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, users := ssoTestService(t, "off")
			addPasswordUser(t, users, 101, "person@example.org", "test password")
			tf := s.tfrepo.(*memTwoFactor)
			if tc.totp {
				tf.totp[101] = "enabled"
			}
			tf.passkeys[101] = tc.keys
			if err := tf.CreateRecoveryCodes(ctx, 101, []string{hashRecoveryCode("AAAAA-11111"), hashRecoveryCode("BBBBB-22222")}); err != nil {
				t.Fatal(err)
			}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals(LocalsKeyUser, &User{ID: 101})
				c.Locals(LocalsKeySession, &Session{UserID: 101, SessionID: 1})
				return c.Next()
			})
			h := NewHandler(s)
			app.Post("/totp/disable", h.DisableTOTP)
			app.Delete("/webauthn/:credential_id", h.DeleteWebAuthnCredential)
			method, path := "DELETE", "/webauthn/key"
			if tc.removeTOTP {
				method, path = "POST", "/totp/disable"
			}
			res, err := app.Test(httptest.NewRequest(method, path, strings.NewReader(`{"password":"test password","recovery_code":"AAAAA-11111"}`)))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 200 {
				t.Fatalf("HTTP %d", res.StatusCode)
			}
			if n, err := tf.CountUnusedRecoveryCodes(ctx, 101); err != nil || n != tc.want {
				t.Fatalf("remaining codes %d, want %d: %v", n, tc.want, err)
			}
		})
	}
}
