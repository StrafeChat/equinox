package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
)

func TestDiscoveryCacheBounds(t *testing.T) {
	app := fiber.New()
	calls := 0
	app.Get(WellKnownPath, func(c fiber.Ctx) error {
		calls++
		domain := c.Hostname()
		if strings.HasPrefix(domain, "missing") {
			return c.SendStatus(404)
		}
		return c.JSON(InstanceInfo{Domain: domain, FederationURL: "https://" + domain + BasePath, PublicKey: "test"})
	})
	d := NewDiscovery(config.FederationConfig{})
	d.http.Transport = appTransport{app}
	lookup := func(domain string, force, wantOK bool) {
		t.Helper()
		got, err := d.Lookup(t.Context(), domain, force)
		if (err == nil) != wantOK || wantOK && got.Domain != domain {
			t.Fatalf("%s: %+v, %v", domain, got, err)
		}
	}
	for i := range maxDiscoveryPeers + 1 {
		lookup(fmt.Sprintf("peer%d.example", i), false, true)
	}
	if len(d.c) > maxDiscoveryPeers || d.c["peer0.example"].info != nil {
		t.Fatalf("successful cache did not evict oldest: %d", len(d.c))
	}
	for i := range maxDiscoveryAttempts + 1 {
		lookup(fmt.Sprintf("missing%d.example", i), true, false)
	}
	if len(d.failed) > maxDiscoveryAttempts || len(d.forced) > maxDiscoveryAttempts {
		t.Fatalf("failure and refresh caches grew to %d and %d", len(d.failed), len(d.forced))
	}
	before := calls
	lookup(fmt.Sprintf("peer%d.example", maxDiscoveryPeers), false, true)
	lookup(fmt.Sprintf("missing%d.example", maxDiscoveryAttempts), true, false)
	if calls != before {
		t.Fatal("failed lookups evicted a valid peer or bypassed refresh cooldown")
	}
}

func TestDiscoverySharesPendingLookup(t *testing.T) {
	var requests atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(entered)
		}
		<-release
		fmt.Fprintf(w, `{"domain":"peer.example","public_key":"test","federation_url":"http://%s%s"}`, r.Host, BasePath)
	}))
	defer server.Close()
	d := NewDiscovery(config.FederationConfig{AllowInsecure: true, StaticPeers: map[string]string{"peer.example": server.URL}})
	done := make(chan error, 1)
	go func() { _, err := d.Lookup(t.Context(), "peer.example", false); done <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first request never arrived")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := d.Lookup(ctx, "PEER.EXAMPLE", false)
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting caller: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("received %d discovery requests, want 1", requests.Load())
	}
}

func TestDiscoveryBusyStillServesCachedPeers(t *testing.T) {
	d := NewDiscovery(config.FederationConfig{})
	d.c["cached.example"] = cachedInfo{info: &InstanceInfo{Domain: "cached.example"}, fetchedAt: time.Now()}
	for i := range maxDiscoveryFetches {
		d.pending[fmt.Sprintf("busy%d.example", i)] = &discoveryFetch{done: make(chan struct{})}
	}
	d.http.Transport = appTransport{fiber.New()}
	if _, err := d.Lookup(t.Context(), "later.example", true); !errors.Is(err, ErrRemoteUnavailable) || len(d.failed) != 0 || len(d.forced) != 0 {
		t.Fatalf("busy lookup affected peer caches: %v", err)
	}
	if info, err := d.Lookup(t.Context(), "cached.example", false); err != nil || info.Domain != "cached.example" {
		t.Fatalf("cache unavailable: %v", err)
	}
}
