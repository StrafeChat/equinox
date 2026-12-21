package voice

import (
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
)

func TestLiveKitPoolRegionalLookup(t *testing.T) {
	cfg := config.VoiceConfig{
		Enabled: true,
		Regions: map[string]config.VoiceRegionConfig{
			"dallas": {
				PublicURL:   "wss://dallas-lk.example.test",
				InternalURL: "http://dallas-lk:7880",
				APIKey:      "dallas-key",
				APISecret:   "dallas-secret-0123456789abcdef0123456789",
			},
			"germany": {
				PublicURL:   "wss://germany-lk.example.test",
				InternalURL: "http://germany-lk:7880",
				APIKey:      "germany-key",
				APISecret:   "germany-secret-0123456789abcdef012345678",
			},
		},
	}

	pool := NewLiveKitPool(cfg, "dallas")
	if pool.Default() == nil || pool.Default().PublicURL() != "wss://dallas-lk.example.test" {
		t.Fatalf("unexpected default LiveKit: %+v", pool.Default())
	}
	lkD, ok := pool.ForRegion("dallas")
	if !ok || lkD.PublicURL() != "wss://dallas-lk.example.test" {
		t.Fatalf("ForRegion(dallas): ok=%v lk=%v", ok, lkD)
	}
	lkG, ok := pool.ForRegion("germany")
	if !ok || lkG.PublicURL() != "wss://germany-lk.example.test" {
		t.Fatalf("ForRegion(germany): ok=%v lk=%v", ok, lkG)
	}
	if _, ok := pool.ForRegion("tokyo"); ok {
		t.Fatalf("expected unconfigured region to return ok=false")
	}
}
