package rooms

import (
	"context"
	"errors"
	"github.com/gocql/gocql"
	"testing"
	"time"
)

func TestLiveRoomPreviewReadCursor(t *testing.T) {
	for _, scenario := range []string{"newer-ack", "removed", "rejoined", "null-cursor", "same-ack", "missing-generation", "same-time-rejoin"} {
		t.Run(scenario, func(t *testing.T) {
			session := livePreview(t)
			ctx := context.Background()
			if err := session.ExecStmt("CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_read_message_id bigint,joined_at timestamp,read_membership_revision uuid,read_gateway_dirty uuid,mention_count int,mention_count_baseline bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))"); err != nil {
				t.Fatal(err)
			}
			joined := time.Now().UTC().Truncate(time.Millisecond)
			var cursor *int64 = int64ptr(10)
			var generation *time.Time = &joined
			if scenario == "null-cursor" {
				cursor = nil
			}
			if scenario == "missing-generation" {
				generation = nil
			}
			if err := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,joined_at,mention_count_baseline,muted,notify_mode) VALUES (7,1,?,?,4,true,2)", cursor, generation).Exec(); err != nil {
				t.Fatal(err)
			}
			fired := false
			hook := func() {
				if fired {
					return
				}
				fired = true
				switch scenario {
				case "newer-ack":
					if err := advancePrivateReadCursor(ctx, session, 7, 1, 30, nil, nil); err != nil {
						t.Fatal(err)
					}
				case "removed", "rejoined", "same-time-rejoin":
					if err := session.ExecStmt("DELETE FROM rooms_by_user WHERE user_id=7 AND room_id=1"); err != nil {
						t.Fatal(err)
					}
					if scenario == "rejoined" || scenario == "same-time-rejoin" {
						nextJoin := joined.Add(time.Second)
						if scenario == "same-time-rejoin" {
							nextJoin = joined
						}
						if err := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,joined_at,read_membership_revision,mention_count_baseline,muted,notify_mode) VALUES (7,1,5,?,?,9,false,3)", nextJoin, gocql.TimeUUID()).Exec(); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			target := int64(20)
			if scenario == "same-ack" {
				target = 10
			}
			err := advancePrivateReadCursor(ctx, session, 7, 1, target, nil, hook)
			switch scenario {
			case "newer-ack", "same-ack":
				if !errors.Is(err, ErrReadCursorUnchanged) {
					t.Fatalf("want no-op, got %v", err)
				}
			case "removed", "rejoined", "same-time-rejoin", "missing-generation":
				if !errors.Is(err, ErrNotParticipant) {
					t.Fatalf("want membership refusal, got %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			var read *int64
			var baseline int64
			var muted bool
			var mode int
			err = session.Session.Query("SELECT last_read_message_id,mention_count_baseline,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &muted, &mode)
			if scenario == "removed" {
				if err != gocql.ErrNotFound {
					t.Fatalf("removed row resurrected or read failed: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := int64(10)
			if scenario == "newer-ack" {
				want = 30
			}
			if scenario == "null-cursor" {
				want = 20
			}
			if scenario == "rejoined" || scenario == "same-time-rejoin" {
				if read == nil || *read != 5 || baseline != 9 || muted || mode != 3 {
					t.Fatal("old ACK changed rejoined membership")
				}
				return
			}
			if read == nil || *read != want || baseline != 4 || !muted || mode != 2 {
				t.Fatalf("cursor or preferences damaged: %v %d %v %d", read, baseline, muted, mode)
			}
		})
	}
}
