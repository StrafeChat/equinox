package auth

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

type factorSettingsService struct{ Service }

func (factorSettingsService) TwoFactorStatus(context.Context, int64) (*TwoFactorStatus, error) {
	return &TwoFactorStatus{}, nil
}
func (factorSettingsService) SetupTOTP(context.Context, int64, StepUpInput) (string, string, error) {
	return "example", "example", nil
}

func TestTwoFactorSettingsSession(t *testing.T) {
	h := NewHandler(factorSettingsService{})
	routes := []struct {
		method, path string
		handler      fiber.Handler
	}{
		{"GET", "", h.TwoFactorStatus},
		{"POST", "/totp/setup", h.SetupTOTP},
		{"POST", "/totp/enable", h.EnableTOTP},
		{"POST", "/totp/disable", h.DisableTOTP},
		{"POST", "/webauthn/register/begin", h.BeginWebAuthnRegistration},
		{"POST", "/webauthn/register/finish", h.FinishWebAuthnRegistration},
		{"DELETE", "/webauthn/key", h.DeleteWebAuthnCredential},
		{"POST", "/recovery_codes/regenerate", h.RegenerateRecoveryCodes},
	}
	for _, tc := range []struct {
		name      string
		user      *User
		sessionID int64
		want      int
	}{
		{"bot token", &User{ID: 8, Bot: true}, 0, 403},
		{"bot with session", &User{ID: 8, Bot: true}, 8, 403},
		{"system account", &User{ID: 8, System: true}, 8, 403},
		{"no session", &User{ID: 8}, 0, 403},
		{"wrong account", &User{ID: 8}, 9, 403},
		{"unauthenticated", nil, 0, 401},
		{"person", &User{ID: 8}, 8, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, route := range routes {
				if tc.want == 200 && route.path != "" && route.path != "/totp/setup" {
					continue
				}
				app := fiber.New()
				path := "/users/@me/2fa" + route.path
				app.Add([]string{route.method}, path, func(c fiber.Ctx) error {
					if tc.user != nil {
						c.Locals(LocalsKeyUser, tc.user)
					}
					if tc.sessionID != 0 {
						c.Locals(LocalsKeySession, &Session{UserID: tc.sessionID, SessionID: 1})
					}
					return route.handler(c)
				})
				resp, err := app.Test(httptest.NewRequest(route.method, path, nil))
				if err != nil {
					t.Fatal(err)
				}
				var out struct {
					Code string `json:"code"`
				}
				err = json.NewDecoder(resp.Body).Decode(&out)
				resp.Body.Close()
				if err != nil || resp.StatusCode != tc.want || tc.want == 403 && (out.Code != "session_required" || resp.Header.Get("Cache-Control") != "no-store") {
					t.Fatalf("%s: HTTP %d, code %q, err %v", path, resp.StatusCode, out.Code, err)
				}
			}
		})
	}
}
