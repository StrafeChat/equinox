package spaces

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

type failingParentRooms struct {
	*visRooms
	parent  int64
	missing bool
}

func (r *failingParentRooms) GetByIDs(ctx context.Context, ids []int64) ([]*rooms.Room, error) {
	for _, id := range ids {
		if id == r.parent {
			if r.missing {
				return []*rooms.Room{nil}, nil
			}
			return nil, errRoomRead
		}
	}
	return r.visRooms.GetByIDs(ctx, ids)
}

// A thread inherits its parent room's synced section. Losing the read of that
// parent's metadata must not replace the section deny with an empty override set.
func TestSnapshotRefusesUnknownThreadParent(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "read_failed"
		if missing {
			name = "parent_missing"
		}
		t.Run(name, func(t *testing.T) {
			w := newVisWorld()
			parent, section, thread := int64(910), int64(920), int64(930)
			yes := true
			w.rooms.add(rooms.Room{ID: parent, Type: rooms.TypeSpaceText, ParentID: &section, PermissionsSynced: &yes})
			w.rooms.add(rooms.Room{ID: section, Type: rooms.TypeRoomSection})
			w.rooms.add(rooms.Room{ID: thread, Type: rooms.TypeThread, ParentID: &parent})
			w.deny(section, rfEveryone)
			deps := &failingParentRooms{visRooms: w.rooms, parent: parent, missing: missing}
			svc := NewService(w.repo, deps, w.users, w.svc.redis, w.svc.cfg)
			snap, err := svc.permissionSnapshot(context.Background(), rfSpace, thread)
			if err == nil {
				t.Fatalf("unknown parent produced permissions: can_view=%v", snap.CanViewRoom(thread, rfPlainID, nil, nil))
			}
			if !missing && !errors.Is(err, errRoomRead) {
				t.Fatalf("read error lost: %v", err)
			}
		})
	}
}

type interruptedOverrides struct{ Repository }

func (r interruptedOverrides) ListRoomRoleOverrides(context.Context, int64, int64) ([]SpaceRoomRoleOverride, error) {
	panic("override reader interrupted")
}

func TestSnapshotRefusesInterruptedOverrideRead(t *testing.T) {
	w := newVisWorld()
	w.rooms.add(textRoom(roomPublic, "public"))
	svc := NewService(interruptedOverrides{w.repo}, w.rooms, w.users, w.svc.redis, w.svc.cfg)
	snap, err := svc.permissionSnapshot(context.Background(), rfSpace, roomPublic)
	if err == nil || snap != nil {
		t.Fatal("recovered override-reader panic produced an authoritative snapshot")
	}
}
