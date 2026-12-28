package federation

import (
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
)

func TestValidPeerDomain(t *testing.T) {
	strict := config.FederationConfig{Enabled: true, Domain: "here.example"}
	dev := config.FederationConfig{Enabled: true, Domain: "a.local", AllowInsecure: true,
		StaticPeers: map[string]string{"b.local": "http://127.0.0.1:4100"}}

	cases := []struct {
		cfg    config.FederationConfig
		domain string
		want   bool
	}{
		{strict, "chat.example.com", true},
		{strict, "chat.example.com:8443", true},
		{strict, "sub-domain.example.co.uk", true},
		// Shapes that could never be a public instance but would make discovery open a
		// connection to this host's own network.
		{strict, "127.0.0.1", false},
		{strict, "169.254.169.254", false},
		{strict, "10.0.0.5:4000", false},
		{strict, "localhost", false},
		{strict, "scylla.internal", false},
		{strict, "printer.local", false},
		// Not a hostname at all.
		{strict, "", false},
		{strict, "evil.example/path", false},
		{strict, "user@evil.example", false},
		{strict, "-bad.example", false},
		{strict, "UPPER.example", false},
		// Development: static peers and insecure names are explicitly allowed.
		{dev, "b.local", true},
		{dev, "localhost:4100", true},
	}
	for _, c := range cases {
		if got := ValidPeerDomain(c.cfg, c.domain); got != c.want {
			t.Errorf("ValidPeerDomain(%q) = %v, want %v", c.domain, got, c.want)
		}
	}
}

func TestClampProfile(t *testing.T) {
	long := make([]rune, 0, 300)
	for i := 0; i < 300; i++ {
		long = append(long, 'x')
	}
	p := clampProfile(Profile{
		FID:         "@1:other.example",
		Username:    string(long),
		DisplayName: "  padded  ",
		Bio:         strings.Repeat("x", 8200),
		Avatar:      "javascript:alert(1)",
		Banner:      "https://cdn.other.example/v1/banners/1/x.png",
	})
	if len([]rune(p.Username)) != 32 || len([]rune(p.Bio)) != 8000 {
		t.Errorf("username/bio not clamped: %d/%d", len([]rune(p.Username)), len([]rune(p.Bio)))
	}
	if p.DisplayName != "padded" {
		t.Errorf("display name not trimmed: %q", p.DisplayName)
	}
	if p.Avatar != "" {
		t.Errorf("non-http avatar kept: %q", p.Avatar)
	}
	if p.Banner == "" {
		t.Error("https banner dropped")
	}
}

func TestDiscoveryFederationURL(t *testing.T) {
	strict := config.FederationConfig{}
	dev := config.FederationConfig{AllowInsecure: true, StaticPeers: map[string]string{"b.local": "http://127.0.0.1:4100"}}
	for _, tc := range []struct {
		cfg            config.FederationConfig
		peer, endpoint string
		want           bool
	}{
		{strict, "b.example", "https://b.example/federation/v1", true},
		{strict, "b.example", "https://API.b.example:443/api/federation/v1/", true},
		{strict, "b.example:8443", "https://api.b.example:8443/api/federation/v1", true},
		{strict, "app.example.org", "https://example.org/api/federation/v1", false},
		{strict, "tenant.example.co.uk", "https://co.uk/api/federation/v1", false},
		{strict, "b.example", "https://unrelated.example/api/federation/v1", false},
		{strict, "b.example", "https://otherb.example/api/federation/v1", false},
		{strict, "b.example", "https://b.example.other.example/api/federation/v1", false},
		{strict, "b.example", "https://b.example:8443/api/federation/v1", false},
		{strict, "b.example", "http://b.example/api/federation/v1", false},
		{strict, "b.example", "https://name@b.example/api/federation/v1", false},
		{strict, "b.example", "https://b.example/api/federation/v1?q=x", false},
		{strict, "b.example", "https://b.example/api/federation/v1?", false},
		{strict, "b.example", "https://b.example/api/federation/v1#fragment", false},
		{strict, "b.example", "https://b.example/other/federation/v1", false},
		{strict, "b.example", "https://b.example/api%2Ffederation/v1", false},
		{dev, "b.local", "http://127.0.0.1:4100/federation/v1", true},
		{dev, "b.local", "http://127.0.0.1:4101/federation/v1", false},
		{dev, "b.local", "http://other.local/federation/v1", false},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			app := fiber.New()
			app.Get(WellKnownPath, func(c fiber.Ctx) error {
				return c.JSON(InstanceInfo{Domain: tc.peer, PublicKey: "test", FederationURL: tc.endpoint})
			})
			d := NewDiscovery(tc.cfg)
			d.httpClientFor(tc.peer).Transport = appTransport{app}
			info, err := d.Lookup(t.Context(), tc.peer, false)
			if (err == nil) != tc.want {
				t.Fatalf("Lookup(%s) = %+v, %v; want success %v", tc.peer, info, err, tc.want)
			}
			if !tc.want && d.c[tc.peer].info != nil {
				t.Fatal("cached a rejected endpoint")
			}
		})
	}
}

func TestDiscoveryWithParentAPI(t *testing.T) {
	cfg := config.FederationConfig{
		Domain: "app.example.org", PublicURL: "https://example.org/api",
		GatewayURL: "wss://example.org/gateway",
	}
	s := &Service{cfg: &config.Config{}, fcfg: cfg, signer: testSigner(t)}
	app := fiber.New()
	app.Get(WellKnownPath, NewHandler(s).Instance)
	d := NewDiscovery(config.FederationConfig{})
	d.httpClientFor(cfg.Domain).Transport = appTransport{app}
	info, err := d.Lookup(t.Context(), cfg.Domain, false)
	if err != nil {
		t.Fatal(err)
	}
	if info.FederationURL != "https://app.example.org/api"+BasePath ||
		info.APIURL != cfg.PublicURL || info.GatewayURL != cfg.GatewayURL ||
		info.Domain != cfg.Domain || info.PublicKey != s.signer.PublicKeyBase64() {
		t.Fatalf("unexpected discovery document: %+v", info)
	}
}

func TestAdvertisedFederationURL(t *testing.T) {
	for _, tc := range []struct {
		domain, api string
		insecure    bool
		want        string
	}{
		{"app.example.org:8443", "https://EXAMPLE.org", false, "https://app.example.org:8443"},
		{"example.org", "https://example.org/api", false, "https://example.org/api"},
		{"example.org", "https://api.example.org", false, "https://api.example.org"},
		{"myexample.org", "https://example.org", false, "https://example.org"},
		{"app.example.org", "http://example.org:4100", true, "http://example.org:4100"},
	} {
		cfg := config.FederationConfig{Domain: tc.domain, PublicURL: tc.api, AllowInsecure: tc.insecure}
		if got := advertisedFederationURL(cfg); got != tc.want+BasePath {
			t.Errorf("domain %s, API %s: got %s, want %s", tc.domain, tc.api, got, tc.want+BasePath)
		}
	}
}
