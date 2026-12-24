package oauth

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/gofiber/fiber/v3"
)

type consentApps struct{ applications.Repository }

func (consentApps) GetByID(context.Context, int64) (*applications.Application, error) {
	return &applications.Application{ID: 42, BotUserID: 42, BotPublic: true, InstallPermissions: 3}, nil
}

type consentUsers struct{ auth.UserRepository }

func (consentUsers) GetByID(context.Context, int64) (*auth.User, error) {
	return &auth.User{ID: 42, Bot: true}, nil
}

type consentInstaller struct{ Installer }

func (consentInstaller) BotInstallTargets(context.Context, int64, *auth.User) ([]spaces.InstallTarget, error) {
	return nil, nil
}

func TestBotConsentPermissions(t *testing.T) {
	s := NewService(nil, consentApps{}, consentUsers{})
	s.SetInstaller(consentInstaller{})
	app := fiber.New()
	app.Get("/oauth2/authorize/info", func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: 7})
		return NewHandler(s, "").Info(c)
	})
	for query, want := range map[string]int64{"": 3, "&permissions=0": 0, "&permissions=1": 1} {
		resp, err := app.Test(httptest.NewRequest("GET", "/oauth2/authorize/info?response_type=code&client_id=42&scope=bot"+query, nil))
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Permissions *int64 `json:"permissions"`
		}
		err = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != 200 || err != nil || out.Permissions == nil {
			t.Fatalf("query %q: HTTP %d, %v, %+v", query, resp.StatusCode, err, out)
		}
		if *out.Permissions != want {
			t.Errorf("query %q: got %d, want %d", query, *out.Permissions, want)
		}
	}
}
