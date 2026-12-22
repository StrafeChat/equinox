package spaces

import (
	"slices"
	"testing"
)

func TestPingableRoles(t *testing.T) {
	snap := &Snapshot{EveryoneRoleID: 1, Roles: []SpaceRole{{ID: 1, Mentionable: true}, {ID: 2, Mentionable: true}, {ID: 3}}}
	asked := []int64{3, 1, 2, 2, 0, 99}
	if got := pingableRoles(snap, asked, false); !slices.Equal(got, []int64{2}) {
		t.Errorf("without Mention Everyone: %v", got)
	}
	if got := pingableRoles(snap, asked, true); !slices.Equal(got, []int64{3, 2}) {
		t.Errorf("with Mention Everyone: %v", got)
	}
}
