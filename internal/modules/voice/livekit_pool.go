package voice

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/livekit/protocol/livekit"

	"github.com/StrafeChat/equinox/internal/config"
)

// ErrVoiceRegionUnavailable is returned when a room is placed in a region that
// is not configured on this API instance.
var ErrVoiceRegionUnavailable = errors.New("voice region is not configured on this instance")

// LiveKitPool manages one or more regional LiveKit SFU clients for the same
// Strafe instance. In single-region mode it wraps the single LiveKit client.
type LiveKitPool struct {
	defaultRegion string
	defaultLK     *LiveKit
	byRegion      map[string]*LiveKit
}

// NewLiveKitPool builds a pool from cfg.Voice and the local region name.
func NewLiveKitPool(cfg config.VoiceConfig, localRegion string) *LiveKitPool {
	if localRegion == "" {
		localRegion = "default"
	}
	p := &LiveKitPool{
		defaultRegion: localRegion,
		byRegion:      make(map[string]*LiveKit),
	}
	for reg, rc := range cfg.Regions {
		p.byRegion[reg] = NewLiveKit(config.VoiceConfig{
			Enabled:     true,
			PublicURL:   rc.PublicURL,
			InternalURL: rc.InternalURL,
			APIKey:      rc.APIKey,
			APISecret:   rc.APISecret,
		})
	}
	if cfg.PublicURL != "" && cfg.APIKey != "" && cfg.APISecret != "" {
		lk := NewLiveKit(cfg)
		p.defaultLK = lk
		if _, exists := p.byRegion[localRegion]; !exists {
			p.byRegion[localRegion] = lk
		}
	}
	if p.defaultLK == nil {
		if lk, ok := p.byRegion[localRegion]; ok {
			p.defaultLK = lk
		} else {
			for reg, lk := range p.byRegion {
				p.defaultRegion = reg
				p.defaultLK = lk
				break
			}
		}
	}
	return p
}

// Default returns the local/default LiveKit client.
func (p *LiveKitPool) Default() *LiveKit {
	if p == nil {
		return nil
	}
	return p.defaultLK
}

// ForRegion returns the LiveKit client for region, or false if unconfigured.
func (p *LiveKitPool) ForRegion(region string) (*LiveKit, bool) {
	if p == nil {
		return nil, false
	}
	if region == "" {
		return p.defaultLK, p.defaultLK != nil
	}
	if lk, ok := p.byRegion[region]; ok {
		return lk, true
	}
	// Single-region fallback when LIVEKIT_REGIONS_JSON is not used.
	if len(p.byRegion) <= 1 && p.defaultLK != nil {
		return p.defaultLK, true
	}
	return nil, false
}

// ReceiveWebhook verifies a LiveKit webhook against all configured regional key
// pairs (trying the local default first).
func (p *LiveKitPool) ReceiveWebhook(r *http.Request) (*livekit.WebhookEvent, error) {
	if p == nil {
		return nil, ErrDisabled
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	try := func(lk *LiveKit) (*livekit.WebhookEvent, error) {
		clone := r.Clone(r.Context())
		clone.Body = io.NopCloser(bytes.NewReader(body))
		return lk.ReceiveWebhook(clone)
	}
	var lastErr error
	if p.defaultLK != nil {
		ev, err := try(p.defaultLK)
		if err == nil {
			return ev, nil
		}
		lastErr = err
	}
	for _, lk := range p.byRegion {
		if lk == p.defaultLK {
			continue
		}
		ev, err := try(lk)
		if err == nil {
			return ev, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = ErrDisabled
	}
	return nil, lastErr
}
