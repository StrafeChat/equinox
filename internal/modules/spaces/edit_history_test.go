package spaces

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestKeepingEditsIsASettingThatForgetsWhenTurnedOff(t *testing.T) {
	ctx := context.Background()
	w := ageWorld(t)
	forgotten := func() (n int) {
		for _, what := range w.rooms.writes {
			if strings.HasPrefix(what, "forget edits:") {
				n++
			}
		}
		return n
	}
	if on, err := w.svc.KeepsEdits(ctx, rfSpace); on || err != nil {
		t.Fatalf("on before anyone chose it: %v", err)
	}
	if sp, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{EditHistory: boolp(true)}); err != nil || !sp.EditHistory || forgotten() != 0 {
		t.Fatalf("turning it on: %+v, %v, forgot %d", sp, err, forgotten())
	}
	if on, err := w.svc.KeepsEdits(ctx, rfSpace); !on || err != nil {
		t.Fatalf("not on: %v", err)
	}
	if err := w.svc.UpdateRoom(ctx, rfAdminID, rfSpace, roomPublic, &UpdateRoomInput{E2EEEnabled: boolp(true)}); err != nil || forgotten() != 1 {
		t.Errorf("encrypting a room forgot %d, %v", forgotten(), err)
	}
	rows, _ := w.rooms.ListBySpace(ctx, rfSpace)
	w.rooms.writes = nil
	if _, err := w.svc.PatchSpace(ctx, rfAdminID, rfSpace, &PatchSpaceInput{EditHistory: boolp(false)}); err != nil || forgotten() != len(rows) {
		t.Errorf("turning it off forgot %d of %d rooms, %v: %v", forgotten(), len(rows), err, slices.Clone(w.rooms.writes))
	}
	if _, err := w.svc.PatchSpace(ctx, rfPlainID, rfSpace, &PatchSpaceInput{EditHistory: boolp(true)}); err == nil {
		t.Error("a plain member turned it on")
	}
}
