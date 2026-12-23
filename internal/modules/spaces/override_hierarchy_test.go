package spaces

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

func TestOverrideHierarchy(t *testing.T) {
	ctx := context.Background()
	w := privateWorld(t)
	s := w.svc
	in := &PutRoomRoleOverrideInput{Deny: permissions.Full(permissions.PermViewRoom)}
	for _, role := range []int64{rfMod, rfAdmin} {
		w.allow(roomPublic, role)
		if err := s.PutRoomRoleOverride(ctx, rfModID, rfSpace, roomPublic, role, in); !errors.Is(err, ErrRoleHierarchy) {
			t.Errorf("put role %d: %v", role, err)
		}
		if err := s.DeleteRoomRoleOverride(ctx, rfModID, rfSpace, roomPublic, role); !errors.Is(err, ErrRoleHierarchy) {
			t.Errorf("delete role %d: %v", role, err)
		}
	}
	if err := s.assertCanClearOverrides(ctx, rfModID, rfSpace, roomPublic); !errors.Is(err, ErrRoleHierarchy) {
		t.Errorf("sync: %v", err)
	}
	if err := s.DeleteRoomRoleOverride(ctx, rfAdminID, rfSpace, roomPublic, rfAdmin); !errors.Is(err, ErrRoleHierarchy) {
		t.Errorf("admin deleting own role override: %v", err)
	}
	if err := s.PutRoomUserOverride(ctx, rfModID, rfSpace, roomPublic, rfAdminID, &PutRoomUserOverrideInput{Deny: in.Deny}); !errors.Is(err, ErrRoleHierarchy) {
		t.Errorf("targeting staff directly: %v", err)
	}
	if w.repo.overrideWrites != 0 {
		t.Errorf("unexpected writes: %d", w.repo.overrideWrites)
	}
	if err := s.DeleteRoomRoleOverride(ctx, rfOwnerID, rfSpace, roomPublic, rfAdmin); err != nil {
		t.Fatal(err)
	}
	for _, role := range []int64{rfMember, rfEveryone} {
		if err := s.PutRoomRoleOverride(ctx, rfModID, rfSpace, roomPublic, role, in); err != nil {
			t.Errorf("put lower role %d: %v", role, err)
		}
	}
}

func TestOverrideHierarchyHTTP(t *testing.T) {
	w := privateWorld(t)
	h := &roleHTTP{as: rfModID}
	h.app = rolesApp(w.svc, &h.as)
	handler := NewHandler(w.svc, nil)
	h.app.Put("/spaces/:id/rooms/:roomId/overrides/:roleId", handler.PutRoomOverride)
	h.app.Delete("/spaces/:id/rooms/:roomId/overrides/users/:userId", handler.DeleteRoomUserOverride)
	if err := w.svc.PutRoomUserOverride(context.Background(), rfOwnerID, rfSpace, roomPublic, rfAdminID, &PutRoomUserOverrideInput{Allow: permissions.Full(permissions.PermViewRoom)}); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do(t, "PUT", "/spaces/500/rooms/1002/overrides/53", `{"allow":"0","deny":"1"}`); code != 403 || errorOf(body) != ErrRoleHierarchy.Error() {
		t.Errorf("put: %d %s", code, body)
	}
	if code, body := h.do(t, "DELETE", "/spaces/500/rooms/1002/overrides/users/2", ""); code != 403 || errorOf(body) != ErrRoleHierarchy.Error() {
		t.Errorf("delete: %d %s", code, body)
	}
}

func TestThreadOverrideHTTP(t *testing.T) {
	w := privateWorld(t)
	h := &roleHTTP{as: rfOwnerID}
	h.app = rolesApp(w.svc, &h.as)
	handler := NewHandler(w.svc, nil)
	h.app.Put("/spaces/:id/rooms/:roomId/overrides/:roleId", handler.PutRoomOverride)
	h.app.Put("/spaces/:id/rooms/:roomId/overrides/users/:userId", handler.PutRoomUserOverride)
	for _, target := range []string{"51", "users/4"} {
		if code, body := h.do(t, "PUT", "/spaces/500/rooms/1004/overrides/"+target, `{"allow":"0","deny":"1"}`); code != 400 || errorOf(body) != ErrInvalidRoomType.Error() {
			t.Errorf("put %s: %d %s", target, code, body)
		}
	}
	if w.repo.overrideWrites != 0 || len(w.repo.audits) != 0 {
		t.Errorf("thread overrides wrote %d rows and %d audits", w.repo.overrideWrites, len(w.repo.audits))
	}
}
