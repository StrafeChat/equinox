package users

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type mutualUsers map[int64]*auth.User

func (m mutualUsers) GetByID(_ context.Context, id int64) (*auth.User, error) { return m[id], nil }

type mutualSpaces map[int64][]int64

func (m mutualSpaces) SpaceIDsOf(_ context.Context, userID int64) ([]int64, error) {
	return m[userID], nil
}

func TestComputeMutuals(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	users := mutualUsers{
		1: {ID: 1, Relationships: []int64{2, 3, 4}},
		2: {ID: 2, Relationships: []int64{1, 3, 5}},
		3: {ID: 3, Relationships: []int64{1, 2}},
		6: {ID: 6, Relationships: []int64{3}, Blocks: []int64{1}},
		7: {ID: 7, Relationships: []int64{3}, DeletedAt: &now},
	}
	spaces := mutualSpaces{1: {10, 20, 30}, 2: {20, 30, 40}, 6: {10}, 7: {10}}
	join := func(m *Mutuals) string { return strings.Join(m.Friends, ",") + "|" + strings.Join(m.Spaces, ",") }
	get := func(viewer, target int64) string {
		t.Helper()
		m, err := ComputeMutuals(ctx, users, spaces, users[viewer], target)
		if err != nil {
			t.Fatal(err)
		}
		return join(m)
	}
	// 1 and 2 are friends with 3 in common (not each other, not 4 or 5); they share 20 and 30.
	if got := get(1, 2); got != "3|20,30" {
		t.Errorf("1 → 2: %q", got)
	}
	if got := get(2, 1); got != "3|20,30" {
		t.Errorf("2 → 1: %q", got)
	}
	if got := get(1, 1); got != "|" {
		t.Errorf("oneself: %q", got)
	}
	// A block either way shows nothing; so does a deleted account or an unknown one.
	if got := get(1, 6); got != "|" {
		t.Errorf("blocked by the target: %q", got)
	}
	users[1].Blocks = []int64{3}
	if got := get(1, 3); got != "|" {
		t.Errorf("the viewer blocked the target: %q", got)
	}
	users[1].Blocks = nil
	if got := get(1, 7); got != "|" {
		t.Errorf("deleted: %q", got)
	}
	if got := get(1, 99); got != "|" {
		t.Errorf("unknown: %q", got)
	}
	// The viewer's own row is read fresh: a friendship newer than the session counts.
	stale := &auth.User{ID: 1, Relationships: nil}
	m, _ := ComputeMutuals(ctx, users, spaces, stale, 2)
	if join(m) != "3|20,30" {
		t.Errorf("stale session copy: %q", join(m))
	}
}
