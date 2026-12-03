package sso

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/logger"
)

// ErrUnavailable is the provider not answering discovery (yet): the button stays, sign-in
// answers 503 until it does.
var ErrUnavailable = errors.New("the single sign-on provider cannot be reached right now")

// rediscoverAfter is how soon a failed discovery may be tried again.
const rediscoverAfter = 30 * time.Second

// provider is the instance's OpenID Connect provider, discovered on first use and kept.
// Discovery failing at startup does not stop the instance (the provider may simply be
// starting too); each sign-in attempt retries it, at most every rediscoverAfter.
type provider struct {
	cfg         config.SSOConfig
	redirectURL string
	client      *http.Client

	mu       sync.Mutex
	p        *oidc.Provider
	verifier *oidc.IDTokenVerifier
	lastTry  time.Time
	lastErr  error
}

func newProvider(cfg config.SSOConfig, webURL string, client *http.Client) *provider {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &provider{cfg: cfg, redirectURL: webURL + "/auth/sso/callback", client: client}
}

// ctx carries the HTTP client every go-oidc and oauth2 call uses.
func (p *provider) ctx(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, p.client)
}

func (p *provider) get(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.p != nil {
		return p.p, p.verifier, nil
	}
	if !p.lastTry.IsZero() && time.Since(p.lastTry) < rediscoverAfter {
		return nil, nil, ErrUnavailable
	}
	p.lastTry = time.Now()
	dctx, cancel := context.WithTimeout(p.ctx(ctx), 15*time.Second)
	defer cancel()
	op, err := oidc.NewProvider(dctx, p.cfg.Issuer)
	if err != nil {
		if p.lastErr == nil || p.lastErr.Error() != err.Error() {
			logger.Err("sso", err, map[string]any{"stage": "discovery", "issuer": p.cfg.Issuer})
		}
		p.lastErr = err
		return nil, nil, ErrUnavailable
	}
	p.p = op
	p.verifier = op.Verifier(&oidc.Config{ClientID: p.cfg.ClientID})
	p.lastErr = nil
	logger.Info("sso", "provider discovered: %s", p.cfg.Issuer)
	return p.p, p.verifier, nil
}

func (p *provider) oauth2Config(op *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     p.cfg.ClientID,
		ClientSecret: p.cfg.ClientSecret,
		Endpoint:     op.Endpoint(),
		RedirectURL:  p.redirectURL,
		Scopes:       p.cfg.Scopes,
	}
}
