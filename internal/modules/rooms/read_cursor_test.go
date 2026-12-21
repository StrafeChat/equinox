package rooms

import (
	"context"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

type allowSpaceChecker struct{}

func (allowSpaceChecker) IsMember(context.Context, int64, int64) (bool, error) { return true, nil }
func (allowSpaceChecker) EffectiveChannelPermissions(context.Context, int64, int64, int64) (int64, error) {
	return permissions.PermViewRoom, nil
}

type ackCursorRepo struct {
	Repository
	room                   *Room
	row                    *RoomRow
	result                 error
	updates, baselineReads int
}

func (r *ackCursorRepo) GetByID(context.Context, int64) (*Room, error) { return r.room, nil }
func (r *ackCursorRepo) GetParticipants(context.Context, int64) ([]int64, error) {
	return []int64{7, 8}, nil
}
func (r *ackCursorRepo) GetRoomRow(context.Context, int64, int64) (*RoomRow, error) {
	return r.row, nil
}
func (r *ackCursorRepo) UpdateReadState(context.Context, int64, int64, int64) error {
	r.updates++
	return r.result
}
func (r *ackCursorRepo) GetMentionCount(context.Context, int64, int64) (int, error) {
	r.baselineReads++
	return 99, nil
}
func (r *ackCursorRepo) SetMentionCountBaseline(context.Context, int64, int64, int64) error {
	return errors.New("unexpected baseline write")
}

func TestAckReadCursorNoOpDoesNotClearNewerMentions(t *testing.T) {
	for _, scenario := range []string{"empty", "stale", "partial", "lost-race", "storage-error"} {
		t.Run(scenario, func(t *testing.T) {
			r := &ackCursorRepo{room: &Room{ID: 1, Type: TypePM, LastMessageID: int64ptr(30)}, row: &RoomRow{LastReadMessageID: int64ptr(10)}}
			target := int64(20)
			switch scenario {
			case "empty":
				r.room.LastMessageID = nil
				target = 999
			case "stale":
				target = 5
			case "partial":
				// Advancing to 20 while room.LastMessageID is 30 must not clear unread mentions from 30.
				target = 20
			case "lost-race":
				r.result = ErrReadCursorUnchanged
			case "storage-error":
				r.result = errors.New("unavailable")
			}
			cfg := &config.Config{}
			cfg.Stargate.RoomPreviewRecovery = true
			err := NewService(r, grantUsers{}, nil, cfg, nil, nil).Ack(context.Background(), 7, 1, target)
			if scenario == "storage-error" {
				if !errors.Is(err, r.result) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if r.baselineReads != 0 {
				t.Fatal("no-op or partial ACK acknowledged unread mentions")
			}
			if (scenario == "empty" || scenario == "stale") && r.updates != 0 {
				t.Fatal("no-op wrote read state")
			}
			if scenario == "partial" && r.updates != 1 {
				t.Fatalf("partial ACK did not advance cursor: updates=%d", r.updates)
			}
		})
	}
}

func TestSpaceAckEmptyAndPartialProtectMentions(t *testing.T) {
	spaceID := int64(42)
	for _, scenario := range []string{"empty", "stale", "partial", "lost-race"} {
		t.Run(scenario, func(t *testing.T) {
			r := &ackCursorRepo{
				room: &Room{ID: 1, Type: TypeSpaceText, SpaceID: &spaceID, LastMessageID: int64ptr(30)},
				row:  &RoomRow{LastReadMessageID: int64ptr(10)},
			}
			target := int64(20)
			switch scenario {
			case "empty":
				r.room.LastMessageID = nil
				target = 999
			case "stale":
				target = 5
			case "lost-race":
				r.result = ErrReadCursorUnchanged
			}
			cfg := &config.Config{}
			cfg.Stargate.RoomPreviewRecovery = true
			svc := NewService(r, grantUsers{}, nil, cfg, nil, allowSpaceChecker{})
			if err := svc.Ack(context.Background(), 7, 1, target); err != nil {
				t.Fatal(err)
			}
			if r.baselineReads != 0 {
				t.Fatal("empty/stale/partial/lost-race space ACK cleared unread mentions")
			}
			if (scenario == "empty" || scenario == "stale") && r.updates != 0 {
				t.Fatal("empty/stale space ACK wrote read state")
			}
			if scenario == "partial" && r.updates != 1 {
				t.Fatalf("partial space ACK did not advance cursor: updates=%d", r.updates)
			}
		})
	}
}
