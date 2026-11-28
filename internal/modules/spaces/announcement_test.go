package spaces

import (
	"context"
	"errors"
	"testing"
)

type recAnnounce struct{ changed, removed []int64 }

func (r *recAnnounce) AnnouncementChanged(_ context.Context, _, roomID int64, on bool) {
	if !on {
		r.changed = append(r.changed, -roomID)
		return
	}
	r.changed = append(r.changed, roomID)
}
func (r *recAnnounce) RoomRemoved(_ context.Context, _, roomID int64) {
	r.removed = append(r.removed, roomID)
}

func TestAnnouncementRoomsArePlaintext(t *testing.T) {
	w := privateWorld(t)
	rec := &recAnnounce{}
	w.svc.SetAnnouncementHooks(rec)
	ctx := context.Background()
	on, off := true, false
	if err := w.svc.UpdateRoom(ctx, rfOwnerID, rfSpace, roomStaff, &UpdateRoomInput{Announcement: &on}); err != nil {
		t.Fatal(err)
	}
	if !w.rooms.byID[roomStaff].IsAnnouncement() || len(rec.changed) != 1 || rec.changed[0] != roomStaff {
		t.Fatalf("announcement %v hooks %v", w.rooms.byID[roomStaff].Announcement, rec.changed)
	}
	// Encryption is refused while it is an announcement room, and the other way round.
	if err := w.svc.UpdateRoom(ctx, rfOwnerID, rfSpace, roomStaff, &UpdateRoomInput{E2EEEnabled: &on}); !errors.Is(err, ErrAnnouncementEncrypted) {
		t.Fatalf("e2ee on an announcement room: %v", err)
	}
	if w.rooms.byID[roomStaff].E2EEOn() {
		t.Fatal("encryption was turned on anyway")
	}
	// Both in one request: off first is fine.
	if err := w.svc.UpdateRoom(ctx, rfOwnerID, rfSpace, roomStaff, &UpdateRoomInput{Announcement: &off, E2EEEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	if len(rec.changed) != 2 || rec.changed[1] != -roomStaff {
		t.Fatalf("hooks %v", rec.changed)
	}
	if err := w.svc.UpdateRoom(ctx, rfOwnerID, rfSpace, roomStaff, &UpdateRoomInput{Announcement: &on}); !errors.Is(err, ErrAnnouncementEncrypted) {
		t.Fatalf("announcement on an encrypted room: %v", err)
	}
}
