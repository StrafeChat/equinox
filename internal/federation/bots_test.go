package federation

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func seededSigner(b byte) *Signer {
	seed := make([]byte, ed25519.SeedSize)
	seed[0] = b
	priv := ed25519.NewKeyFromSeed(seed)
	return &Signer{KeyID: KeyID, Public: priv.Public().(ed25519.PublicKey), private: priv}
}

func TestBotTicketBindsInstanceSpaceAndBot(t *testing.T) {
	s, now := seededSigner(1), time.Now()
	ticket := s.botTicket("y.test", "10", 20, now)
	if !s.validBotTicket(ticket, "y.test", "10", 20, now) {
		t.Fatal("a fresh ticket must be valid")
	}
	if !s.validBotTicket(ticket, "y.test", "10", 20, now.Add(outboxTTL)) {
		t.Fatal("a ticket must outlast the outbox")
	}
	for name, ok := range map[string]bool{
		"another instance": s.validBotTicket(ticket, "z.test", "10", 20, now),
		"another space":    s.validBotTicket(ticket, "y.test", "11", 20, now),
		"another bot":      s.validBotTicket(ticket, "y.test", "10", 21, now),
		"expired":          s.validBotTicket(ticket, "y.test", "10", 20, now.Add(botTicketTTL+time.Minute)),
		"another signer":   seededSigner(2).validBotTicket(ticket, "y.test", "10", 20, now),
		"later expiry":     s.validBotTicket("99999999999"+ticket[strings.IndexByte(ticket, '.'):], "y.test", "10", 20, now),
		"empty":            s.validBotTicket("", "y.test", "10", 20, now),
	} {
		if ok {
			t.Errorf("%s: ticket accepted", name)
		}
	}
}

type botApps struct {
	applications.Repository
	apps map[int64]*applications.Application
}

func (r botApps) GetByID(_ context.Context, id int64) (*applications.Application, error) {
	return r.apps[id], nil
}

type botUsers struct {
	auth.UserRepository
	users map[int64]*auth.User
}

func (r botUsers) GetByID(_ context.Context, id int64) (*auth.User, error) { return r.users[id], nil }

func botHome(t *testing.T) *fiber.App {
	t.Helper()
	deleted := time.Now()
	s := &Service{
		fcfg:   config.FederationConfig{Domain: "x.test"},
		signer: seededSigner(1),
		apps: botApps{apps: map[int64]*applications.Application{
			1: {ID: 1, Name: "Public", BotUserID: 1, BotPublic: true},
			2: {ID: 2, Name: "Private", BotUserID: 2},
			3: {ID: 3, Name: "No bot", BotPublic: true},
			4: {ID: 4, Name: "Deleted", BotUserID: 4, BotPublic: true},
		}},
		users: botUsers{users: map[int64]*auth.User{
			1: {ID: 1, Username: "public", Bot: true},
			2: {ID: 2, Username: "private", Bot: true},
			4: {ID: 4, Bot: true, DeletedAt: &deleted},
			9: {ID: 9, Username: "person"},
		}},
	}
	h := NewHandler(s)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals(localsKeyDomain, "y.test"); return c.Next() })
	app.Get("/bots/:id", h.BotGet)
	app.Post("/bots/accept", h.BotAccept)
	app.Post("/bots/installed", h.BotInstalled)
	return app
}

func botReq(t *testing.T, app *fiber.App, method, path, body string) int {
	t.Helper()
	res, err := app.Test(httptest.NewRequest(method, path, strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode
}

func TestBotHomeVouchesOnlyForPublicBots(t *testing.T) {
	app := botHome(t)
	for appID, want := range map[string]int{"1": 200, "2": 404, "3": 404, "4": 404, "5": 404, "x": 404} {
		if got := botReq(t, app, "GET", "/bots/"+appID, ""); got != want {
			t.Errorf("GET /bots/%s = %d, want %d", appID, got, want)
		}
		body := `{"space":{"origin_domain":"y.test","origin_space_id":"10"},"application_id":"` + appID + `"}`
		if got := botReq(t, app, "POST", "/bots/accept", body); got != want {
			t.Errorf("accept %s = %d, want %d", appID, got, want)
		}
	}
	// Only a space's own origin can ask for it.
	if got := botReq(t, app, "POST", "/bots/accept", `{"space":{"origin_domain":"z.test","origin_space_id":"10"},"application_id":"1"}`); got != 400 {
		t.Errorf("accept for another instance's space = %d, want 400", got)
	}
}

func TestBotInstalledNeedsItsTicket(t *testing.T) {
	app := botHome(t)
	other := seededSigner(1).botTicket("y.test", "11", 1, time.Now())
	for name, ticket := range map[string]string{"none": "", "made up": "99999999999.AAAA", "another space's": other} {
		body := `{"space":{"origin_domain":"y.test","origin_space_id":"10"},"bot":"@1:x.test","ticket":"` + ticket + `"}`
		if got := botReq(t, app, "POST", "/bots/installed", body); got != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, got)
		}
	}
}

func TestBotHomeErrorTellsAnOldInstanceFromAMissingBot(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"no such bot", &StatusError{Status: 404, Body: `{"error":"x","code":"bot_not_found"}`}, errNoSuchBot},
		{"no such route", &StatusError{Status: 404, Body: "Not Found"}, errBotHomeTooOld},
	} {
		if got := botHomeError(tc.err, "x.test", "/bots/1"); !errors.Is(got, tc.want) {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
	var oe *spaces.OriginError
	if err := botHomeError(ErrPeerNotAllowed, "x.test", "/bots/1"); !errors.As(err, &oe) || oe.Status != http.StatusForbidden {
		t.Errorf("blocked peer: %v", err)
	}
	if err := botHomeError(ErrRemoteUnavailable, "x.test", "/bots/1"); !errors.As(err, &oe) || oe.Status != http.StatusBadGateway {
		t.Errorf("unreachable: %v", err)
	}
}
