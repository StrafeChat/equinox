package rooms

import (
	"context"
	"encoding/json"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/gocql/gocql"
	"strings"
	"testing"
)

type privateSidebarRepo struct {
	Repository
	room    *Room
	row     RoomRow
	members []int64
}

func (r *privateSidebarRepo) ListByUser(context.Context, int64) ([]RoomRow, error) {
	return []RoomRow{r.row}, nil
}
func (r *privateSidebarRepo) GetByIDs(context.Context, []int64) ([]*Room, error) {
	return []*Room{r.room}, nil
}
func (r *privateSidebarRepo) GetParticipants(context.Context, int64) ([]int64, error) {
	return r.members, nil
}
func (r *privateSidebarRepo) GetMentionCounts(context.Context, int64) (map[int64]int, error) {
	return map[int64]int{1: 9}, nil
}

func TestPrivateSidebarUsesCanonicalPreviewAndPreservesPersonalState(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		canonical                *int64
		stamped, enabled, member bool
		want                     *int64
	}{
		{"current", int64ptr(20), true, true, true, int64ptr(20)},
		{"empty", nil, true, true, true, nil},
		{"legacy", int64ptr(20), false, true, true, int64ptr(99)},
		{"disabled", int64ptr(20), true, false, true, int64ptr(99)},
		{"removed", int64ptr(20), true, true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &privateSidebarRepo{room: &Room{ID: 1, Type: TypeGroupPM, LastMessageID: tc.canonical}, row: RoomRow{UserID: 7, RoomID: 1, LastMessageID: int64ptr(99), LastReadMessageID: int64ptr(7), MentionCountBaseline: int64ptr(4), Muted: true, NotifyMode: 2}, members: []int64{7, 8}}
			if tc.stamped {
				revision := gocql.TimeUUID()
				r.room.LastMessageRevision = &revision
			}
			if !tc.member {
				r.members = []int64{8}
			}
			cfg := &config.Config{}
			cfg.Stargate.RoomPreviewRecovery = tc.enabled
			list, err := NewService(r, grantUsers{}, nil, cfg, nil, nil).ListRooms(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.member {
				if len(list) != 0 {
					t.Fatal("removed member retained recovered private room")
				}
				return
			}
			if len(list) != 1 {
				t.Fatal("missing private room")
			}
			got := list[0]
			if (got.LastMessageID == nil) != (tc.want == nil) || (tc.want != nil && *got.LastMessageID != *tc.want) {
				t.Fatalf("wrong preview: %v", got.LastMessageID)
			}
			if got.LastReadMessageID == nil || *got.LastReadMessageID != 7 || !got.Muted || got.NotifyMode != 2 || got.MentionCount != 5 || *r.row.LastMessageID != 99 {
				t.Fatal("personal state or cached row changed")
			}
			raw, _ := json.Marshal(got)
			if strings.Contains(string(raw), "last_message_revision") {
				t.Fatal("internal revision leaked")
			}
		})
	}
}
func int64ptr(value int64) *int64 { return &value }
