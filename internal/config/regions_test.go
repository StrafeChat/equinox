package config

import "testing"

func TestParseRegions(t *testing.T) {
	got, err := parseRegions(`{"stlouis":{"name":"St. Louis","api_url":"https://us.example.com/api/","gateway_url":"wss://us.example.com/gateway/events","lat":38.6,"lon":-90.2},
		"germany":{"name":"Germany","api_url":"https://eu.example.com/api","gateway_url":"wss://eu.example.com/gateway/events","lat":51,"lon":10.2}}`)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if got[0].ID != "germany" || got[1].APIURL != "https://us.example.com/api" {
		t.Fatalf("not sorted or not trimmed: %+v", got)
	}
	if r, err := parseRegions("  "); err != nil || r != nil {
		t.Fatalf("empty: %+v, %v", r, err)
	}
	for _, bad := range []string{
		`[`,
		`{"":{"api_url":"https://a/api","gateway_url":"wss://a/g"}}`,
		`{"x":{"api_url":"javascript:alert(1)","gateway_url":"wss://a/g"}}`,
		`{"x":{"api_url":"https://a/api"}}`,
		`{"x":{"api_url":"https://u:p@a/api","gateway_url":"wss://a/g"}}`,
		`{"x":{"api_url":"https://a/api","gateway_url":"wss://a/g","lat":91}}`,
	} {
		if _, err := parseRegions(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
