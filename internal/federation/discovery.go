package federation

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/safehttp"
)

// InstanceInfo is what an instance publishes at /.well-known/strafe (and mirrors at
// /federation/v1/instance): enough for a peer to find its federation endpoint and verify
// its signatures, and for a client to discover where to connect.
type InstanceInfo struct {
	Domain        string       `json:"domain"`
	Version       int          `json:"version"`
	APIURL        string       `json:"api_url"`
	GatewayURL    string       `json:"gateway_url,omitempty"`
	FederationURL string       `json:"federation_url"`
	KeyID         string       `json:"key_id"`
	PublicKey     string       `json:"public_key"`
	Software      SoftwareInfo `json:"software"`
}

type SoftwareInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// WellKnownPath is where InstanceInfo is served, relative to https://<domain>.
const WellKnownPath = "/.well-known/strafe"

const (
	// Keep failed lookups and refresh cooldowns separate so unknown names
	// cannot push known peers out of the instance document cache.
	maxDiscoveryPeers    = 512
	maxDiscoveryAttempts = 1024
	maxDiscoveryFetches  = 32
	discoveryTTL         = time.Hour
	// discoveryNegativeTTL is how long a failed lookup is remembered. The peer domain on
	// an inbound request is attacker-controlled until its signature verifies, so without
	// this every unauthenticated request could make us open a fresh outbound connection.
	discoveryNegativeTTL = time.Minute
)

// domainRe is a hostname (RFC 1123 labels) with an optional port - the only shape a
// peer domain may take before it is used to build a URL.
var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?)*(:[0-9]{1,5})?$`)

// ValidPeerDomain reports whether a domain may be looked up at all. With AllowInsecure
// off (production) it also refuses IP literals and loopback/link-local names, so a
// forged X-Strafe-Instance header cannot point discovery at this host's own network
// (cloud metadata endpoints, internal services).
func ValidPeerDomain(cfg config.FederationConfig, domain string) bool {
	if len(domain) > 253 || !domainRe.MatchString(domain) {
		return false
	}
	if cfg.AllowInsecure {
		return true
	}
	if _, ok := cfg.StaticPeers[domain]; ok {
		return true
	}
	host := domain
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	if net.ParseIP(host) != nil {
		return false
	}
	switch {
	case host == "localhost", strings.HasSuffix(host, ".localhost"),
		strings.HasSuffix(host, ".local"), strings.HasSuffix(host, ".internal"),
		strings.HasSuffix(host, ".home.arpa"):
		return false
	}
	return true
}

type cachedInfo struct {
	info      *InstanceInfo
	fetchedAt time.Time
}

type discoveryFetch struct {
	done chan struct{}
	info *InstanceInfo
	err  error
}

// Called under d.mu only on writes. Expiry follows insertion time, so the
// oldest entry is always the first to expire, regardless of how often it is read.
func cacheDiscovery[T any](entries map[string]T, domain string, value T, limit int, at func(T) time.Time) {
	if _, exists := entries[domain]; !exists && len(entries) >= limit {
		var oldest string
		for name, entry := range entries {
			if oldest == "" || at(entry).Before(at(entries[oldest])) {
				oldest = name
			}
		}
		delete(entries, oldest)
	}
	entries[domain] = value
}

func rememberAttempt(entries map[string]time.Time, domain string) {
	cacheDiscovery(entries, domain, time.Now(), maxDiscoveryAttempts, func(t time.Time) time.Time { return t })
}

// Discovery resolves a peer domain to its InstanceInfo, with an in-memory cache.
type Discovery struct {
	cfg        config.FederationConfig
	http       *http.Client
	staticHTTP *http.Client
	mu         sync.Mutex
	c          map[string]cachedInfo
	failed     map[string]time.Time
	// forced: when each domain was last re-fetched on demand (a signature failure).
	forced  map[string]time.Time
	pending map[string]*discoveryFetch
}

func newFederationHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := safehttp.NewDialer(timeout)
	if allowPrivate {
		dialer = &net.Dialer{Timeout: timeout}
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          10,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   timeout,
			ExpectContinueTimeout: time.Second,
		},
		// Federation requests must not follow redirects: a redirect could steer signed
		// traffic or discovery fetches to an arbitrary URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func NewDiscovery(cfg config.FederationConfig) *Discovery {
	return &Discovery{
		cfg:        cfg,
		http:       newFederationHTTPClient(10*time.Second, cfg.AllowInsecure),
		staticHTTP: newFederationHTTPClient(10*time.Second, true),
		c:          map[string]cachedInfo{},
		failed:     map[string]time.Time{},
		forced:     map[string]time.Time{},
		pending:    map[string]*discoveryFetch{},
	}
}

func (d *Discovery) httpClientFor(domain string) *http.Client {
	if _, ok := d.cfg.StaticPeers[domain]; ok {
		return d.staticHTTP
	}
	return d.http
}

// wellKnownURL is where a peer's /.well-known/strafe lives: normally https://<domain>,
// overridable per domain through FEDERATION_STATIC_PEERS for local development.
func (d *Discovery) wellKnownURL(domain string) string {
	if base, ok := d.cfg.StaticPeers[domain]; ok {
		return base + WellKnownPath
	}
	return "https://" + domain + WellKnownPath
}

// Lookup returns the peer's instance info, from cache unless `force` (used after a
// signature failure, in case the peer rotated its key).
func (d *Discovery) Lookup(ctx context.Context, domain string, force bool) (*InstanceInfo, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" || !ValidPeerDomain(d.cfg, domain) {
		return nil, ErrInvalidFID
	}
	d.mu.Lock()
	if force {
		// A forced refresh is what a failed signature asks for, and a failed signature
		// costs its sender nothing: without a brake, garbage requests naming a peer would
		// each become an outbound fetch to it. One re-fetch per peer per minute covers a
		// key rotation; inside the minute the request is judged on the cached key.
		if at, ok := d.forced[domain]; ok && time.Since(at) < discoveryNegativeTTL {
			force = false
		}
	}
	if !force {
		if hit, ok := d.c[domain]; ok && time.Since(hit.fetchedAt) < discoveryTTL {
			d.mu.Unlock()
			return hit.info, nil
		}
		if at, ok := d.failed[domain]; ok && time.Since(at) < discoveryNegativeTTL {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: %s (recent lookup failed)", ErrRemoteUnavailable, domain)
		}
	}
	if existing := d.pending[domain]; existing != nil {
		d.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-existing.done:
			return existing.info, existing.err
		}
	}
	if len(d.pending) >= maxDiscoveryFetches {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: too many peer lookups", ErrRemoteUnavailable)
	}
	// A domain may point into Fiber's request buffer. Only retain our own copy.
	domain = strings.Clone(domain)
	if force {
		rememberAttempt(d.forced, domain)
	}
	call := &discoveryFetch{done: make(chan struct{})}
	d.pending[domain] = call
	d.mu.Unlock()

	call.info, call.err = d.fetch(ctx, domain)
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pending, domain)
	defer close(call.done)
	if call.err != nil {
		// A caller going away says nothing about the peer.
		if ctx.Err() == nil {
			rememberAttempt(d.failed, domain)
		} else if force {
			delete(d.forced, domain)
		}
		return nil, call.err
	}
	delete(d.failed, domain)
	cacheDiscovery(d.c, domain, cachedInfo{info: call.info, fetchedAt: time.Now()}, maxDiscoveryPeers, func(c cachedInfo) time.Time { return c.fetchedAt })
	return call.info, nil
}

func (d *Discovery) fetch(ctx context.Context, domain string) (*InstanceInfo, error) {
	url := d.wellKnownURL(domain)
	if !d.cfg.AllowInsecure && !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("federation: refusing insecure discovery URL %s", url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := d.httpClientFor(domain).Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRemoteUnavailable, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s returned %s", ErrRemoteUnavailable, url, res.Status)
	}
	var info InstanceInfo
	if err := json.NewDecoder(io.LimitReader(res.Body, 64*1024)).Decode(&info); err != nil {
		return nil, fmt.Errorf("federation: bad instance document from %s: %w", domain, err)
	}
	info.Domain = strings.ToLower(strings.TrimSpace(info.Domain))
	if info.Domain != domain {
		return nil, fmt.Errorf("federation: %s claims to be %q", domain, info.Domain)
	}
	info.FederationURL = strings.TrimRight(strings.TrimSpace(info.FederationURL), "/")
	if info.FederationURL == "" || info.PublicKey == "" {
		return nil, fmt.Errorf("federation: %s publishes an incomplete instance document", domain)
	}
	if !d.validFederationURL(domain, info.FederationURL) {
		return nil, fmt.Errorf("federation: %s advertises a disallowed federation URL", domain)
	}
	return &info, nil
}

func isApexOfPeer(host, peer string) bool {
	if host == "" || peer == "" || host == peer {
		return false
	}
	if !strings.HasSuffix(peer, "."+host) {
		return false
	}
	// Require at least a two-label apex (e.g. example.com) so bare TLDs never match.
	return strings.Count(host, ".") >= 1
}

// validFederationURL binds the base used for signed requests to the peer that
// answered discovery. Compare the escaped path because the client appends the
// operation directly to this URL.
func (d *Discovery) validFederationURL(domain, raw string) bool {
	u, err := neturl.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || strings.ContainsAny(raw, "?#") {
		return false
	}
	if u.Scheme != "https" && !(d.cfg.AllowInsecure && u.Scheme == "http") {
		return false
	}
	if path := u.EscapedPath(); path != BasePath && path != "/api"+BasePath {
		return false
	}
	if base, ok := d.cfg.StaticPeers[domain]; ok {
		// Static peers can use a private dialer. Only the operator can choose
		// the destination, including the port of a local development proxy.
		pinned, err := neturl.Parse(base)
		return err == nil && u.Scheme == pinned.Scheme && strings.EqualFold(u.Host, pinned.Host)
	}
	if !ValidPeerDomain(d.cfg, strings.ToLower(u.Host)) {
		return false
	}
	peer, port, _ := strings.Cut(domain, ":")
	host := strings.ToLower(u.Hostname())
	apexAllowed := isApexOfPeer(host, peer)
	if host != peer && !strings.HasSuffix(host, "."+peer) && !apexAllowed {
		return false
	}
	// Use the discovery port, treating implicit and explicit defaults alike.
	defaultPort := "443"
	if u.Scheme == "http" {
		defaultPort = "80"
	}
	if port == "" {
		port = defaultPort
	}
	return u.Port() == port || (u.Port() == "" && port == defaultPort)
}
