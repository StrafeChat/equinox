package spaces

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

func TestRetentionSetting(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t)
	listed := func() bool { return slices.Contains(w.rooms.writes, "retention on:"+id.Format(rfSpace)) }
	due := func() map[int64]bool {
		t.Helper()
		list, err := w.svc.RetentionRooms(ctx, rfSpace)
		if err != nil {
			t.Fatal(err)
		}
		out := map[int64]bool{}
		for _, room := range list {
			out[room.ID] = true
		}
		return out
	}
	for _, days := range []int{-1, rooms.MaxRetentionDays + 1} {
		if _, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{RetentionDays: &days}); !errors.Is(err, ErrInvalidRetention) {
			t.Errorf("a space keeping messages for %d days: %v", days, err)
		}
	}
	days, keep, week := 30, rooms.RetentionKeep, 7
	if _, err := w.svc.PatchSpace(ctx, rfPlainID, rfSpace, &PatchSpaceInput{RetentionDays: &days}); err == nil {
		t.Error("a plain member set it")
	}
	if err := w.svc.UpdateRoom(ctx, rfPlainID, rfSpace, roomPublic, &UpdateRoomInput{RetentionDays: &days}); err == nil {
		t.Error("a plain member set a room's")
	}
	if listed() {
		t.Error("the space is on the list with nothing set")
	}
	if sp, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{RetentionDays: &days}); err != nil || sp.RetentionDays != 30 || !listed() {
		t.Fatalf("setting it: %+v, %v", sp, err)
	}
	if got := due(); len(got) != 0 {
		t.Errorf("deleting from %v on the day it was set", got)
	}
	w.repo.spaces[rfSpace].RetentionAt = time.Now().Add(-25 * time.Hour)
	if got := due(); !got[roomPublic] {
		t.Errorf("a day later: %v", got)
	}
	// A room of its own mind, which also starts a day later.
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{RetentionDays: &keep}); err != nil {
		t.Fatal(err)
	}
	if got := due(); got[roomPublic] || len(got) == 0 {
		t.Errorf("one room keeps everything: %v", got)
	}
	if _, rule, err := w.svc.RoomRetention(ctx, roomPublic); err != nil || rule.Days != 0 {
		t.Errorf("its rule: %+v, %v", rule, err)
	}
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{RetentionDays: &week}); err != nil {
		t.Fatal(err)
	}
	if _, rule, err := w.svc.RoomRetention(ctx, roomPublic); err != nil || rule.Days != 7 || time.Since(rule.Since) > time.Minute {
		t.Errorf("its rule: %+v, %v", rule, err)
	}
	// Nothing set any more: listed for the day a change may take to be seen, then not.
	never := 0
	if _, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{RetentionDays: &never}); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{RetentionDays: &never}); err != nil {
		t.Fatal(err)
	}
	off := func() bool { return slices.Contains(w.rooms.writes, "retention off:"+id.Format(rfSpace)) }
	if due(); off() {
		t.Error("off the list at once")
	}
	old := time.Now().Add(-25 * time.Hour)
	w.repo.spaces[rfSpace].RetentionAt, w.rooms.byID[roomPublic].RetentionAt = old, &old
	if due(); !off() {
		t.Error("still on the list with nothing to do")
	}
}
