package messages

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// oldMessages is a repository that lists by id like the real one, and really deletes.
type oldMessages struct {
	*fakeMessages
	failAt int64
}

func (f oldMessages) ListOlder(_ context.Context, _, afterID, beforeID int64, limit int) ([]Message, error) {
	var out []Message
	for msgID, m := range f.stored {
		if msgID > afterID && msgID < beforeID && m.DeletedAt == nil {
			out = append(out, *m)
		}
	}
	slices.SortFunc(out, func(a, b Message) int { return int(a.ID>>22 - b.ID>>22) })
	return out[:min(limit, len(out))], nil
}

func (f oldMessages) SoftDelete(ctx context.Context, roomID, msgID int64) (bool, error) {
	if msgID == f.failAt {
		return false, errors.New("scylla: no")
	}
	now := time.Now()
	f.stored[msgID].DeletedAt = &now
	return f.fakeMessages.SoftDelete(ctx, roomID, msgID)
}

type retentionAuth struct {
	SpaceChannelAuth
	rooms *fakeRooms
	rule  rooms.Retention
	asked int
	offAt int // the rule is off from this look on
}

func (a *retentionAuth) RetentionRooms(context.Context, int64) ([]*rooms.Room, error) {
	return []*rooms.Room{a.rooms.room}, nil
}

func (a *retentionAuth) RoomRetention(context.Context, int64) (*rooms.Room, rooms.Retention, error) {
	a.asked++
	rule := a.rule
	if a.offAt > 0 && a.asked >= a.offAt {
		rule.Days = 0
	}
	return a.rooms.room, rule, nil
}

type retentionRooms struct {
	*fakeRooms
	progress map[int64]rooms.RetentionProgress
	dropped  []int64
}

func (r *retentionRooms) ListRetentionSpaces(context.Context) ([]int64, error) {
	return []int64{mirrorSpace}, nil
}

func (r *retentionRooms) RetentionProgress(context.Context, int64) (map[int64]rooms.RetentionProgress, error) {
	out := map[int64]rooms.RetentionProgress{}
	for k, v := range r.progress {
		out[k] = v
	}
	return out, nil
}

func (r *retentionRooms) SaveRetentionProgress(_ context.Context, _, roomID int64, p rooms.RetentionProgress) error {
	r.progress[roomID] = p
	return nil
}

func (r *retentionRooms) DropRetentionProgress(_ context.Context, _, roomID int64) error {
	r.dropped = append(r.dropped, roomID)
	delete(r.progress, roomID)
	return nil
}

func TestRetentionSweep(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	newWorld := func() (*mirrorWorld, *retentionAuth, *retentionRooms) {
		w := newMirrorWorld()
		w.svc.federator = nil
		a := &retentionAuth{rooms: w.rooms, rule: rooms.Retention{Days: 7, Since: now.Add(-48 * time.Hour)}}
		r := &retentionRooms{fakeRooms: w.rooms, progress: map[int64]rooms.RetentionProgress{}}
		w.svc.repo, w.svc.spaceAuth, w.svc.rooms = oldMessages{fakeMessages: w.repo}, a, r
		clear(w.repo.stored)
		return w, a, r
	}
	say := func(w *mirrorWorld, daysAgo int, n int64, pinned bool) int64 {
		at := now.AddDate(0, 0, -daysAgo)
		m := &Message{ID: firstIDAt(at) + n<<22, RoomID: mirrorRoom, SenderID: alice, Plaintext: "x", CreatedAt: at, UpdatedAt: at}
		if pinned {
			m.PinnedAt = &at
		}
		w.repo.stored[m.ID] = m
		w.rooms.room.LastMessageID = &m.ID
		return m.ID
	}

	w, _, r := newWorld()
	r.progress[999] = rooms.RetentionProgress{DoneID: 1} // a room that is no longer there
	var old []int64
	for i := range int64(120) { // more than one batch
		old = append(old, say(w, 30, i, false))
	}
	pinned, fresh := say(w, 20, 0, true), say(w, 3, 0, false)
	w.svc.sweepRetention(ctx, 0)
	if !slices.Equal(w.repo.softDeleted, old) {
		t.Fatalf("deleted %d of %d, in order %v", len(w.repo.softDeleted), len(old), slices.IsSorted(w.repo.softDeleted))
	}
	p := r.progress[mirrorRoom]
	if !slices.Equal(p.Kept, []int64{pinned}) || p.DoneID < pinned || p.DoneID >= fresh || !slices.Equal(r.dropped, []int64{999}) {
		t.Fatalf("progress %+v, dropped %v", p, r.dropped)
	}
	// Unpinned later, it goes too.
	w.svc.sweepRetention(ctx, 0)
	if w.repo.stored[pinned].DeletedAt != nil {
		t.Error("deleted a pinned message")
	}
	w.repo.stored[pinned].PinnedAt = nil
	w.svc.sweepRetention(ctx, 0)
	if w.repo.stored[pinned].DeletedAt == nil || w.repo.stored[fresh].DeletedAt != nil || len(r.progress[mirrorRoom].Kept) != 0 {
		t.Errorf("after unpinning: %+v", r.progress[mirrorRoom])
	}

	// Turned off while it works: it stops at the next batch.
	w, a, _ := newWorld()
	for i := range int64(120) {
		say(w, 30, i, false)
	}
	a.offAt = 2
	w.svc.sweepRetention(ctx, 0)
	if n := len(w.repo.softDeleted); n != retentionBatch {
		t.Errorf("deleted %d after it was turned off", n)
	}

	// A deletion that fails is tried again, and nothing before it.
	w, _, r = newWorld()
	first, second := say(w, 30, 0, false), say(w, 30, 1, false)
	w.svc.repo = oldMessages{fakeMessages: w.repo, failAt: second}
	w.svc.sweepRetention(ctx, 0)
	if !slices.Equal(w.repo.softDeleted, []int64{first}) || r.progress[mirrorRoom].DoneID != first {
		t.Errorf("after a failure: deleted %v, progress %+v", w.repo.softDeleted, r.progress[mirrorRoom])
	}
	w.svc.repo = oldMessages{fakeMessages: w.repo}
	w.svc.sweepRetention(ctx, 0)
	if !slices.Equal(w.repo.softDeleted, []int64{first, second}) {
		t.Errorf("the next round deleted %v", w.repo.softDeleted)
	}
}
