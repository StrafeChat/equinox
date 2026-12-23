package middleware

import (
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestRedactPathKeepsWebhookTokensOutOfLogs(t *testing.T) {
	cases := map[string]string{
		"/webhooks/123/swh_secret":              "/webhooks/123/[token]",
		"/webhooks/123/swh_secret/messages/456": "/webhooks/123/[token]/messages/456",
		"/webhooks/123/swh_secret/github":       "/webhooks/123/[token]/github",
		"/api/webhooks/123/swh_secret":          "/api/webhooks/123/[token]",
		"/webhooks/123":                         "/webhooks/123",
		"/webhooks/123/token":                   "/webhooks/123/token",
		"/webhooks/123/messages/456":            "/webhooks/123/messages/456",
		"/rooms/1/webhooks":                     "/rooms/1/webhooks",
		"/rooms/1/messages":                     "/rooms/1/messages",
		"/voice/webhook":                        "/voice/webhook",
		"/exports/one-time":                     "/exports/[ticket]",
		"/api/Exports/one-time/":                "/api/Exports/[ticket]",
		"/users/@me/export":                     "/users/@me/export",
	}
	for in, want := range cases {
		if got := RedactPath(in); got != want {
			t.Errorf("RedactPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// Fiber routes case-insensitively and without strict slashes by default, so a token reaches
// the execute route through /WEBHOOKS/<id>/<token> too; the log must not keep it either.
func TestRedactPathIgnoresCase(t *testing.T) {
	app := fiber.New()
	app.Post("/webhooks/:id/:token", func(c fiber.Ctx) error { return c.SendString(c.Params("token")) })
	resp, err := app.Test(httptest.NewRequest("POST", "/WebHooks/123/swh_secret", nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("route did not match case-insensitively (%d): the redaction case is moot", resp.StatusCode)
	}
	cases := map[string]string{
		"/WebHooks/123/swh_secret":              "/WebHooks/123/[token]",
		"/WEBHOOKS/123/swh_secret/messages/456": "/WEBHOOKS/123/[token]/messages/456",
		"/webhooks/123/swh_secret/":             "/webhooks/123/[token]/",
		"/Webhooks/123/TOKEN":                   "/Webhooks/123/TOKEN",
		"/webhooks/123/Messages/456":            "/webhooks/123/Messages/456",
	}
	for in, want := range cases {
		if got := RedactPath(in); got != want {
			t.Errorf("RedactPath(%q) = %q, want %q", in, got, want)
		}
	}
}
