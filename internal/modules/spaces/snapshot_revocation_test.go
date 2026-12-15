package spaces

import (
	"context"
	"testing"
)

// A failed invalidation or a late fill must not make another operation reuse revoked
// permissions. Seed a previously permissive snapshot, then revoke without Redis cleanup.
func TestSnapshotRevocationWithoutCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	w := newVisWorld()
	w.rooms.add(textRoom(roomPublic, "public"))
	before, err := w.svc.Snapshot(ctx, rfSpace)
	if err != nil {
		t.Fatal(err)
	}
	if !before.CanViewRoom(roomPublic, rfPlainID, nil, nil) {
		t.Fatal("fixture is not public")
	}
	other := NewService(w.repo, w.rooms, w.users, w.svc.redis, w.svc.cfg)
	w.deny(roomPublic, rfEveryone)
	for _, svc := range []*Service{w.svc, other} {
		after, err := svc.Snapshot(ctx, rfSpace)
		if err != nil {
			t.Fatal(err)
		}
		if after.CanViewRoom(roomPublic, rfPlainID, nil, nil) {
			t.Fatal("revoked access survived in a later operation")
		}
	}
}
