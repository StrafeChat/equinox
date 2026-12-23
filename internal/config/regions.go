package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// Region is one place this instance can be reached directly, advertised on GET / so people
// can choose where their client connects instead of taking whatever the operator's routing
// picks. It names an address, never a different instance: every region serves the same
// accounts and data.
type Region struct {
	// ID matches STARGATE_REGION of the processes running there.
	ID   string `json:"id"`
	Name string `json:"name"`
	// APIURL and GatewayURL are browser-facing and must always reach this region, so not an
	// address the routing layer may send elsewhere.
	APIURL     string `json:"api_url"`
	GatewayURL string `json:"gateway_url"`
	// Lat and Lon place it on the client's map.
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// parseRegions reads REGIONS_JSON, an object keyed by region id. It is the same value on
// every region. Empty means the instance runs in one place and clients offer no choice.
func parseRegions(raw string) ([]Region, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var parsed map[string]Region
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("REGIONS_JSON: %w", err)
	}
	out := make([]Region, 0, len(parsed))
	for id, r := range parsed {
		r.ID = strings.TrimSpace(id)
		r.Name = strings.TrimSpace(r.Name)
		r.APIURL = strings.TrimRight(strings.TrimSpace(r.APIURL), "/")
		r.GatewayURL = strings.TrimRight(strings.TrimSpace(r.GatewayURL), "/")
		if r.ID == "" {
			return nil, fmt.Errorf("REGIONS_JSON contains an empty region id")
		}
		if r.Name == "" {
			r.Name = r.ID
		}
		if !hasScheme(r.APIURL, "http", "https") {
			return nil, fmt.Errorf("REGIONS_JSON[%s].api_url must be an http:// or https:// URL", r.ID)
		}
		if !hasScheme(r.GatewayURL, "ws", "wss") {
			return nil, fmt.Errorf("REGIONS_JSON[%s].gateway_url must be a ws:// or wss:// URL", r.ID)
		}
		if r.Lat < -90 || r.Lat > 90 || r.Lon < -180 || r.Lon > 180 {
			return nil, fmt.Errorf("REGIONS_JSON[%s] lat/lon is not a place on Earth", r.ID)
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func hasScheme(raw string, schemes ...string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	for _, s := range schemes {
		if u.Scheme == s {
			return true
		}
	}
	return false
}
