package voice

import (
	"context"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// A permission change reaches people already in the call: losing Speak suppresses them,
// getting it back lifts that, and losing Connect disconnects them. Before, all three only
// took effect on the next join.
func TestPermissionChangeAppliesToConnectedMembers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	carol := w.put(w.state(wLounge, wCarol, "c1"))
	w.put(w.state(wLounge, wAlice, "a1"))

	lookup := func(uid int64) *State {
		t.Helper()
		st, err := w.store.GetState(ctx, wLounge, uid)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	setOverrides := func(o ...spaces.SpaceRoomRoleOverride) {
		w.repo.mu.Lock()
		w.repo.overs[wLounge] = o
		w.repo.mu.Unlock()
	}

	// @everyone loses Speak here; Staff keeps it.
	setOverrides(
		spaces.SpaceRoomRoleOverride{SpaceID: wSpace, RoomID: wLounge, RoleID: wEveryone, Deny: permissions.PermSpeak},
		spaces.SpaceRoomRoleOverride{SpaceID: wSpace, RoomID: wLounge, RoleID: wStaff, Allow: permissions.PermSpeak},
	)
	w.svc.OnSpacePermissionsChanged(ctx, wSpace)
	if st := lookup(wCarol); st == nil || !st.Suppress {
		t.Fatalf("carol after Speak denied: %+v, want suppressed", st)
	}
	if st := lookup(wAlice); st == nil || st.Suppress {
		t.Fatalf("alice (Staff allowed Speak): %+v, want not suppressed", st)
	}

	// Speak comes back.
	setOverrides()
	w.svc.OnSpacePermissionsChanged(ctx, wSpace)
	if st := lookup(wCarol); st == nil || st.Suppress {
		t.Fatalf("carol after Speak restored: %+v, want not suppressed", st)
	}

	// Connect goes: Carol is disconnected, LiveKit told to drop her; Alice stays.
	setOverrides(spaces.SpaceRoomRoleOverride{SpaceID: wSpace, RoomID: wLounge, RoleID: wEveryone, Deny: permissions.PermConnect},
		spaces.SpaceRoomRoleOverride{SpaceID: wSpace, RoomID: wLounge, RoleID: wStaff, Allow: permissions.PermConnect})
	w.svc.OnSpacePermissionsChanged(ctx, wSpace)
	if st := lookup(wCarol); st != nil {
		t.Fatalf("carol after Connect denied still connected: %+v", st)
	}
	if st := lookup(wAlice); st == nil {
		t.Fatal("alice (Staff allowed Connect) was disconnected")
	}
	w.lk.mu.Lock()
	removed := append([]string(nil), w.lk.removed...)
	w.lk.mu.Unlock()
	found := false
	for _, ident := range removed {
		if ident == carol.Identity() {
			found = true
		}
	}
	if !found {
		t.Fatalf("LiveKit removals %v, want %s", removed, carol.Identity())
	}
}

// A mirror does not act on its copy: the origin's LiveKit hosts the call and it decides.
func TestPermissionChangeLeavesMirrorAlone(t *testing.T) {
	w := newWorld(t).mirror()
	ctx := context.Background()
	w.put(w.state(wLounge, wCarol, "c1"))
	w.repo.mu.Lock()
	w.repo.overs[wLounge] = []spaces.SpaceRoomRoleOverride{{SpaceID: wSpace, RoomID: wLounge, RoleID: wEveryone, Deny: permissions.PermConnect | permissions.PermSpeak}}
	w.repo.mu.Unlock()
	w.svc.OnSpacePermissionsChanged(ctx, wSpace)
	st, err := w.store.GetState(ctx, wLounge, wCarol)
	if err != nil {
		t.Fatal(err)
	}
	if st == nil || st.Suppress {
		t.Fatalf("mirror changed its copy: %+v", st)
	}
}
