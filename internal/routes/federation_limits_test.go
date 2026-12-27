package routes

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/federation"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// Three local instances share an IP. Requests go through discovery, signature
// verification, replay protection and the actual federation routes.
func TestFederationReadLimits(t *testing.T) {
	hosts := map[string]string{}
	clients := map[string]*federation.Client{}
	for _, domain := range []string{"origin.example", "one.example", "two.example"} {
		app := fiber.New(fiber.Config{BodyLimit: 8 << 20})
		server := httptest.NewUnstartedServer(adaptor.FiberApp(app))
		base := "http://" + server.Listener.Addr().String()
		hosts[domain] = base
		cfg := &config.Config{Federation: config.FederationConfig{Enabled: true, Domain: domain, PublicURL: base, AllowInsecure: true, StaticPeers: hosts, KeyFile: t.TempDir() + "/key"}}
		rdb, _ := redistest.New()
		t.Cleanup(func() { rdb.Close() })
		d := Deps{App: app, Config: cfg, Redis: rdb}
		svc, err := federation.New(cfg, d.Scylla, rdb)
		if err != nil {
			t.Fatal(err)
		}
		d.Federation = svc
		SetupFederationRoutes(d)
		server.Start()
		t.Cleanup(server.Close)
		signer, err := federation.LoadExistingSigner(cfg.Federation)
		if err != nil {
			t.Fatal(err)
		}
		clients[domain] = federation.NewClient(cfg.Federation, signer, federation.NewDiscovery(cfg.Federation))
	}
	check := func(peer, method, path string, body any, want int) {
		t.Helper()
		status, err := clients[peer].Do(t.Context(), "origin.example", method, path, body, nil)
		if status != want {
			t.Fatalf("%s %s got %d, want %d: %v", peer, path, status, want, err)
		}
	}
	for range 60 {
		check("one.example", "GET", "/discover", nil, 200)
	}
	check("one.example", "GET", "/discover", nil, 429)
	check("two.example", "GET", "/discover", nil, 200)
	// A different read still reaches its handler, which requires a username.
	check("one.example", "GET", "/users/lookup", nil, 400)
	// Encoding a JSON string adds two bytes. The search handler rejects
	// strings as invalid input, but only the larger one hits the size limit.
	check("one.example", "POST", "/spaces/messages/search", strings.Repeat("a", (4<<20)-2), 400)
	check("one.example", "POST", "/spaces/messages/search", strings.Repeat("a", (4<<20)-1), 413)
	check("one.example", "POST", "/rooms/messages", strings.Repeat("a", 4<<20), 400)
	check("one.example", "POST", "/to_device", strings.Repeat("a", 4<<20), 400)
}
