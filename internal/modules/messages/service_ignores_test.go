package messages

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/redistest"
)

// A mention by someone the recipient ignores moves no badge, and deleting that message takes
// none back - also once the ignore is gone, and only for the people it was not counted for.
func TestIgnoredSenderMentionsAreNotCounted(t *testing.T) {
	const sender, ignorer, other, msgID = int64(7), int64(8), int64(9), int64(500)
	ctx := context.Background()
	rdb, _ := redistest.New()
	rows := map[int64]*auth.User{
		sender:  {ID: sender},
		ignorer: {ID: ignorer, Ignores: []int64{sender}},
		other:   {ID: other, Ignores: []int64{ignorer}},
	}
	fr := &fakeRooms{totals: map[int64]int{ignorer: 1, other: 1}, baselines: map[int64]int64{}, readTo: map[int64]int64{}}
	s := &Service{userRepo: deletionUsers{rows: rows}, rooms: fr, redis: rdb, cfg: &config.Config{}}

	if got := s.withoutIgnorers(ctx, sender, msgID, []int64{ignorer, other}); !slices.Equal(got, []int64{other}) {
		t.Fatalf("counted for %v, want only %d", got, other)
	}
	// The ignore is lifted before the delete: the ignorer's one badge is another message's.
	rows[ignorer].Ignores = nil
	s.rollbackDeletedMentionsSync(ctx, &rooms.Room{ID: 10, Type: rooms.TypeGroupPM}, []int64{sender, ignorer, other},
		&Message{ID: msgID, SenderID: sender, Mentions: []int64{ignorer, other}})
	if !slices.Equal(fr.decremented, []int64{other}) {
		t.Errorf("rolled back for %v, want only %d", fr.decremented, other)
	}

	s.userRepo = deletionUsers{err: errors.New("scylla down")}
	if got := s.withoutIgnorers(ctx, sender, msgID+1, []int64{ignorer}); !slices.Equal(got, []int64{ignorer}) {
		t.Errorf("a failed lookup dropped a mention: %v", got)
	}
}
