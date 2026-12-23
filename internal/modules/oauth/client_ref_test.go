package oauth

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

func TestParseClientRef(t *testing.T) {
	for raw, want := range map[string]ClientRef{
		"12":             {ID: 12},
		"12@x.test":      {ID: 12, Domain: "x.test"},
		" 12@X.Test:80 ": {ID: 12, Domain: "x.test:80"},
		"12@me.test":     {ID: 12},
	} {
		if got, err := ParseClientRef(raw, "me.test"); err != nil || got != want {
			t.Errorf("%q = %+v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "x", "12@", "12@a/b", "12@a b", "12@a@b", "@x.test"} {
		if got, err := ParseClientRef(raw, "me.test"); err == nil {
			t.Errorf("%q accepted as %+v", raw, got)
		}
	}
}

func TestRemoteApplicationOnlyInstallsItsBot(t *testing.T) {
	s := &Service{}
	remote := ClientRef{ID: 1, Domain: "x.test"}
	for _, tc := range []struct{ scope, redirect string }{{"identify", ""}, {"bot identify", ""}, {"bot", "https://e.com"}} {
		if _, err := s.validateRequest(context.Background(), 1, remote, tc.redirect, tc.scope, 0); !errors.Is(err, ErrRemoteBotOnly) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	if _, err := s.validateRequest(context.Background(), 1, remote, "", "bot", 0); !errors.Is(err, spaces.ErrFederationOff) {
		t.Errorf("without federation: %v", err)
	}
}
