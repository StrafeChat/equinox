package rooms

import (
	"context"
	"errors"
	"testing"

	"github.com/gocql/gocql"
)

func TestLiveRoomPreviewSpaceReadCursor(t *testing.T) {
	for _, scenario := range []string{"first-write", "first-write-race", "existing-notify-prefs", "partial-and-caught-up", "newer-ack", "same-ack"} {
		t.Run(scenario, func(t *testing.T) {
			session := livePreview(t)
			ctx := context.Background()
			for _, q := range []string{
				"UPDATE rooms SET type=3,space_id=100,last_message_id=30 WHERE id=1",
				"CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_read_message_id bigint,joined_at timestamp,read_membership_revision uuid,read_gateway_dirty uuid,mention_count int,mention_count_baseline bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))",
				"CREATE TABLE room_mention_counts (user_id bigint,room_id bigint,count counter,PRIMARY KEY(user_id,room_id))",
				"UPDATE room_mention_counts SET count = count + 3 WHERE user_id = 7 AND room_id = 1",
			} {
				if err := session.ExecStmt(q); err != nil {
					t.Fatal(err)
				}
			}
			repository := NewRepository(session, WithMessagePreviewRecovery(true))
			spaceID := int64(100)
			room := &Room{ID: 1, Type: TypeSpaceText, SpaceID: &spaceID}

			switch scenario {
			case "first-write":
				mutation, receipt := BeginReadMutation(ctx, repository, room)
				if !receipt.HandlesMentionBaseline() {
					t.Fatal("flagged space receipt must handle mention baseline atomically")
				}
				if err := repository.UpdateReadState(mutation, 7, 1, 30); err != nil {
					t.Fatal(err)
				}
				var read, baseline int64
				var dirty *gocql.UUID
				if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline,read_gateway_dirty FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &dirty); err != nil {
					t.Fatal(err)
				}
				if read != 30 || baseline != 3 || dirty == nil || *dirty != receipt.revision {
					t.Fatalf("first space write: read=%d baseline=%d dirty=%v", read, baseline, dirty)
				}
				receipt.Complete(ctx, 7, 1, nil)
				if err := session.Session.Query("SELECT read_gateway_dirty FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&dirty); err != nil || dirty != nil {
					t.Fatalf("healthy space ACK left marker: %v %v", dirty, err)
				}

			case "first-write-race":
				b1, b2 := int64(2), int64(3)
				fired := false
				err := advanceSpaceReadCursor(ctx, session, 7, 1, 20, &b1, func() {
					if fired {
						return
					}
					fired = true
					if err := advanceSpaceReadCursor(ctx, session, 7, 1, 30, &b2, nil); err != nil {
						t.Fatal(err)
					}
				})
				if !errors.Is(err, ErrReadCursorUnchanged) {
					t.Fatalf("want ErrReadCursorUnchanged after losing first-write race, got %v", err)
				}
				var read, baseline int64
				if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline); err != nil {
					t.Fatal(err)
				}
				if read != 30 || baseline != 3 {
					t.Fatalf("first-write race damaged state: read=%d baseline=%d", read, baseline)
				}

			case "existing-notify-prefs":
				if err := session.ExecStmt("INSERT INTO rooms_by_user (user_id,room_id,muted,notify_mode) VALUES (7,1,true,2)"); err != nil {
					t.Fatal(err)
				}
				mutation, receipt := BeginReadMutation(ctx, repository, room)
				if err := repository.UpdateReadState(mutation, 7, 1, 30); err != nil {
					t.Fatal(err)
				}
				var read, baseline int64
				var dirty *gocql.UUID
				var muted bool
				var mode int
				if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline,read_gateway_dirty,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &dirty, &muted, &mode); err != nil {
					t.Fatal(err)
				}
				if read != 30 || baseline != 3 || dirty == nil || *dirty != receipt.revision || !muted || mode != 2 {
					t.Fatalf("space ACK damaged prefs: read=%d baseline=%d dirty=%v muted=%v mode=%d", read, baseline, dirty, muted, mode)
				}

			case "partial-and-caught-up":
				if err := session.ExecStmt("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,mention_count_baseline,muted,notify_mode) VALUES (7,1,10,1,true,2)"); err != nil {
					t.Fatal(err)
				}
				// Partial ACK (20 < 30) advances cursor without touching baseline.
				mutation, receipt := BeginReadMutation(ctx, repository, room)
				if err := repository.UpdateReadState(mutation, 7, 1, 20); err != nil {
					t.Fatal(err)
				}
				var read, baseline int64
				if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline); err != nil {
					t.Fatal(err)
				}
				if read != 20 || baseline != 1 {
					t.Fatalf("partial space ACK altered baseline: read=%d baseline=%d", read, baseline)
				}
				receipt.Complete(ctx, 7, 1, nil)
				// Caught-up ACK (30 >= 30) advances cursor and baseline atomically.
				mutation, receipt = BeginReadMutation(ctx, repository, room)
				if err := repository.UpdateReadState(mutation, 7, 1, 30); err != nil {
					t.Fatal(err)
				}
				if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline); err != nil {
					t.Fatal(err)
				}
				if read != 30 || baseline != 3 {
					t.Fatalf("caught-up space ACK failed: read=%d baseline=%d", read, baseline)
				}
				// Stale lower baseline cannot overwrite a concurrent higher baseline.
				stale := int64(2)
				fired := false
				if err := advanceSpaceReadCursor(ctx, session, 7, 1, 40, &stale, func() {
					if fired {
						return
					}
					fired = true
					if err := advanceSpaceMentionBaseline(ctx, session, 7, 1, 5, nil); err != nil {
						t.Fatal(err)
					}
				}); err != nil {
					t.Fatal(err)
				}
				if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline); err != nil {
					t.Fatal(err)
				}
				if read != 40 || baseline != 5 {
					t.Fatalf("stale space baseline overwrote concurrent higher baseline: read=%d baseline=%d", read, baseline)
				}

			case "newer-ack", "same-ack":
				if err := session.ExecStmt("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,mention_count_baseline,muted,notify_mode) VALUES (7,1,10,4,true,2)"); err != nil {
					t.Fatal(err)
				}
				fired := false
				target := int64(20)
				if scenario == "same-ack" {
					target = 10
				}
				err := advanceSpaceReadCursor(ctx, session, 7, 1, target, nil, func() {
					if fired || scenario != "newer-ack" {
						return
					}
					fired = true
					if err := advanceSpaceReadCursor(ctx, session, 7, 1, 30, nil, nil); err != nil {
						t.Fatal(err)
					}
				})
				if !errors.Is(err, ErrReadCursorUnchanged) {
					t.Fatalf("want ErrReadCursorUnchanged, got %v", err)
				}
				var read, baseline int64
				var muted bool
				var mode int
				if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &muted, &mode); err != nil {
					t.Fatal(err)
				}
				want := int64(10)
				if scenario == "newer-ack" {
					want = 30
				}
				if read != want || baseline != 4 || !muted || mode != 2 {
					t.Fatalf("state damaged: read=%d baseline=%d muted=%v mode=%d", read, baseline, muted, mode)
				}
			}
		})
	}
}

func TestLiveRoomPreviewSpaceMentionBaseline(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	for _, q := range []string{
		"UPDATE rooms SET type=3,space_id=100,last_message_id=30 WHERE id=1",
		"CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_read_message_id bigint,joined_at timestamp,read_membership_revision uuid,read_gateway_dirty uuid,mention_count int,mention_count_baseline bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))",
	} {
		if err := session.ExecStmt(q); err != nil {
			t.Fatal(err)
		}
	}
	repository := NewRepository(session, WithMessagePreviewRecovery(true))
	// Zero baseline on absent row is a no-op and does not create a row.
	if err := repository.SetMentionCountBaseline(ctx, 7, 1, 0); !errors.Is(err, ErrMentionBaselineUnchanged) {
		t.Fatalf("want ErrMentionBaselineUnchanged for zero baseline, got %v", err)
	}
	var dummy int64
	if err := session.Session.Query("SELECT room_id FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&dummy); err != gocql.ErrNotFound {
		t.Fatalf("zero baseline created row: %v", err)
	}
	// First non-zero baseline creates row and captures read_gateway_dirty.
	if err := repository.SetMentionCountBaseline(ctx, 7, 1, 3); err != nil {
		t.Fatal(err)
	}
	var baseline int64
	var dirty *gocql.UUID
	if err := session.Session.Query("SELECT mention_count_baseline,read_gateway_dirty FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&baseline, &dirty); err != nil || baseline != 3 || dirty == nil {
		t.Fatalf("first baseline write: baseline=%d dirty=%v err=%v", baseline, dirty, err)
	}
	// Stale lower or equal baseline is refused.
	if err := repository.SetMentionCountBaseline(ctx, 7, 1, 2); !errors.Is(err, ErrMentionBaselineUnchanged) {
		t.Fatalf("stale lower baseline accepted: %v", err)
	}
	if err := repository.SetMentionCountBaseline(ctx, 7, 1, 3); !errors.Is(err, ErrMentionBaselineUnchanged) {
		t.Fatalf("same baseline accepted: %v", err)
	}
	// Concurrent higher baseline wins cleanly.
	fired := false
	err := advanceSpaceMentionBaseline(ctx, session, 7, 1, 5, func() {
		if fired {
			return
		}
		fired = true
		if err := advanceSpaceMentionBaseline(ctx, session, 7, 1, 8, nil); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, ErrMentionBaselineUnchanged) {
		t.Fatalf("want ErrMentionBaselineUnchanged on concurrent higher baseline, got %v", err)
	}
	if err := session.Session.Query("SELECT mention_count_baseline FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&baseline); err != nil || baseline != 8 {
		t.Fatalf("concurrent higher baseline lost: baseline=%d err=%v", baseline, err)
	}
}
