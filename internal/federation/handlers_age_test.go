package federation

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// What is said in another instance's age-restricted room is not kept where the operator has none.
func TestNoCopyOfWhatThisInstanceDoesNotShow(t *testing.T) {
	yes, space := true, int64(7)
	marked := &rooms.Room{ID: 1, Type: rooms.TypeSpaceText, SpaceID: &space, AgeRestricted: &yes}
	for _, tc := range []struct {
		name    string
		on      bool
		sc      roomScope
		refused bool
	}{
		{"off", false, roomScope{room: marked, spaceID: space, fromOrigin: true}, true},
		{"on", true, roomScope{room: marked, spaceID: space, fromOrigin: true}, false},
		{"a PM", false, roomScope{room: &rooms.Room{ID: 2, Type: rooms.TypePM}}, false},
	} {
		cfg := &config.Config{}
		cfg.Flags.AgeRestricted = tc.on
		s := &Service{cfg: cfg, spaceSvc: spaces.NewService(nil, nil, nil, nil, cfg)}
		if err := s.keepsContent(context.Background(), &tc.sc); errors.Is(err, errNotKept) != tc.refused || (err != nil) != tc.refused {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
