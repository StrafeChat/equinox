package rooms

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gocql/gocql"
)

func TestLiveRoomPreviewAtomicCursorAndMentionBaseline(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	for _, q := range []string{
		"UPDATE rooms SET type=1,space_id=null,last_message_id=30 WHERE id=1",
		"CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_message_id bigint,last_read_message_id bigint,joined_at timestamp,read_membership_revision uuid,read_gateway_dirty uuid,mention_count int,mention_count_baseline bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))",
		"CREATE TABLE room_mention_counts (user_id bigint,room_id bigint,count counter,PRIMARY KEY(user_id,room_id))",
		"UPDATE room_mention_counts SET count = count + 3 WHERE user_id = 7 AND room_id = 1",
	} {
		if err := session.ExecStmt(q); err != nil {
			t.Fatal(err)
		}
	}
	joined := time.Now().UTC().Truncate(time.Millisecond)
	if err := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,joined_at,read_membership_revision,mention_count_baseline,muted,notify_mode) VALUES (7,1,10,?,?,1,true,2)", joined, gocql.TimeUUID()).Exec(); err != nil {
		t.Fatal(err)
	}
	repository := NewRepository(session, WithMessagePreviewRecovery(true))
	room := &Room{ID: 1, Type: TypePM}

	// Partial ACK (20 < last_message_id 30) advances cursor and captures gateway dirty
	// without advancing mention_count_baseline, preserving newer unread mentions.
	mutation, receipt := BeginReadMutation(ctx, repository, room)
	if !receipt.HandlesMentionBaseline() {
		t.Fatal("flagged private receipt must handle mention baseline atomically")
	}
	if err := repository.UpdateReadState(mutation, 7, 1, 20); err != nil {
		t.Fatal(err)
	}
	var read, baseline int64
	var dirty *gocql.UUID
	var muted bool
	var mode int
	if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline,read_gateway_dirty,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &dirty, &muted, &mode); err != nil {
		t.Fatal(err)
	}
	if read != 20 || baseline != 1 || dirty == nil || *dirty != receipt.revision || !muted || mode != 2 {
		t.Fatalf("partial ACK damaged state: read=%d baseline=%d dirty=%v muted=%v mode=%d", read, baseline, dirty, muted, mode)
	}
	receipt.Complete(ctx, 7, 1, nil)

	// Caught-up ACK (30 >= last_message_id 30) advances cursor, mention_count_baseline (1 -> 3),
	// and read_gateway_dirty in one LWT.
	mutation, receipt = BeginReadMutation(ctx, repository, room)
	if err := repository.UpdateReadState(mutation, 7, 1, 30); err != nil {
		t.Fatal(err)
	}
	if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline,read_gateway_dirty,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &dirty, &muted, &mode); err != nil {
		t.Fatal(err)
	}
	if read != 30 || baseline != 3 || dirty == nil || *dirty != receipt.revision || !muted || mode != 2 {
		t.Fatalf("caught-up ACK failed atomic commit: read=%d baseline=%d dirty=%v muted=%v mode=%d", read, baseline, dirty, muted, mode)
	}

	// Advancing cursor with a stale lower targetBaseline cannot move baseline backwards
	// when a concurrent writer already raised mention_count_baseline.
	staleBaseline := int64(2)
	fired := false
	err := advancePrivateReadCursor(ctx, session, 7, 1, 40, &staleBaseline, func() {
		if fired {
			return
		}
		fired = true
		if err := advancePrivateMentionBaseline(ctx, session, 7, 1, 5, nil); err != nil {
			t.Fatal(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Session.Query("SELECT last_read_message_id,mention_count_baseline FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline); err != nil {
		t.Fatal(err)
	}
	if read != 40 || baseline != 5 {
		t.Fatalf("stale baseline overwrote concurrent higher baseline: read=%d baseline=%d", read, baseline)
	}
}

func TestLiveRoomPreviewMentionBaselineGuards(t *testing.T) {
	for _, scenario := range []string{"newer-baseline", "stale-lower", "same-baseline", "removed", "rejoined", "same-time-rejoin", "missing-generation", "advance-with-dirty"} {
		t.Run(scenario, func(t *testing.T) {
			session := livePreview(t)
			ctx := context.Background()
			if err := session.ExecStmt("CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_read_message_id bigint,joined_at timestamp,read_membership_revision uuid,read_gateway_dirty uuid,mention_count int,mention_count_baseline bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))"); err != nil {
				t.Fatal(err)
			}
			joined := time.Now().UTC().Truncate(time.Millisecond)
			generation := &joined
			if scenario == "missing-generation" {
				generation = nil
			}
			if err := session.Session.Query("INSERT INTO rooms_by_user (user_id,room_id,last_read_message_id,joined_at,read_membership_revision,mention_count_baseline,muted,notify_mode) VALUES (7,1,10,?,?,4,true,2)", generation, gocql.TimeUUID()).Exec(); err != nil {
				t.Fatal(err)
			}
			fired := false
			hook := func() {
				if fired {
					return
				}
				fired = true
				switch scenario {
				case "newer-baseline":
					if err := advancePrivateMentionBaseline(ctx, session, 7, 1, 8, nil); err != nil {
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
			target := int64(6)
			if scenario == "stale-lower" {
				target = 2
			}
			if scenario == "same-baseline" {
				target = 4
			}
			err := advancePrivateMentionBaseline(ctx, session, 7, 1, target, hook)
			switch scenario {
			case "newer-baseline", "stale-lower", "same-baseline":
				if !errors.Is(err, ErrMentionBaselineUnchanged) {
					t.Fatalf("want ErrMentionBaselineUnchanged, got %v", err)
				}
			case "removed", "rejoined", "same-time-rejoin", "missing-generation":
				if !errors.Is(err, ErrNotParticipant) {
					t.Fatalf("want ErrNotParticipant, got %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			var read *int64
			var baseline int64
			var dirty *gocql.UUID
			var muted bool
			var mode int
			err = session.Session.Query("SELECT last_read_message_id,mention_count_baseline,read_gateway_dirty,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&read, &baseline, &dirty, &muted, &mode)
			if scenario == "removed" {
				if err != gocql.ErrNotFound {
					t.Fatalf("removed row resurrected or read failed: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "rejoined" || scenario == "same-time-rejoin" {
				if read == nil || *read != 5 || baseline != 9 || muted || mode != 3 {
					t.Fatal("stale baseline write damaged rejoined membership")
				}
				return
			}
			wantBaseline := int64(4)
			if scenario == "newer-baseline" {
				wantBaseline = 8
			}
			if scenario == "advance-with-dirty" {
				wantBaseline = 6
				if dirty == nil {
					t.Fatal("baseline advance did not capture read_gateway_dirty")
				}
			}
			if read == nil || *read != 10 || baseline != wantBaseline || !muted || mode != 2 {
				t.Fatalf("state damaged: read=%v baseline=%d (want %d) muted=%v mode=%d", read, baseline, wantBaseline, muted, mode)
			}
		})
	}
}

func TestLiveRoomPreviewGroupRejoinSeedsMentionBaseline(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	for _, q := range []string{
		"DROP TABLE rooms",
		"CREATE TABLE rooms (id bigint PRIMARY KEY,type int,space_id bigint,parent_id bigint,name text,topic text,slowmode_seconds int,position int,creator_id bigint,e2ee_enabled boolean,last_message_id bigint,last_message_revision uuid,user_limit int,bitrate int,permissions_synced boolean,created_at timestamp,updated_at timestamp,thread_archived boolean,thread_archived_at timestamp,thread_auto_archive_minutes int,thread_locked boolean,thread_private boolean,thread_invitable boolean,thread_last_active_at timestamp,thread_starter_message_id bigint,announcement boolean,link_url text,forum text,post text,stage boolean,age_restricted boolean,spoiler boolean,retention_days int,retention_at timestamp)",
		"INSERT INTO rooms (id,type,space_id,last_message_id) VALUES (1,2,null,20)",
		"CREATE TABLE room_participants (room_id bigint,user_id bigint,joined_at timestamp,PRIMARY KEY(room_id,user_id))",
		"CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_message_id bigint,last_read_message_id bigint,joined_at timestamp,read_membership_revision uuid,read_gateway_dirty uuid,mention_count int,mention_count_baseline bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))",
		"CREATE TABLE room_mention_counts (user_id bigint,room_id bigint,count counter,PRIMARY KEY(user_id,room_id))",
		"UPDATE room_mention_counts SET count = count + 4 WHERE user_id = 7 AND room_id = 1",
	} {
		if err := session.ExecStmt(q); err != nil {
			t.Fatal(err)
		}
	}
	repository := NewRepository(session, WithMessagePreviewRecovery(true))
	if err := repository.AddParticipant(ctx, 1, 7); err != nil {
		t.Fatal(err)
	}
	var baseline *int64
	var rev *gocql.UUID
	if err := session.Session.Query("SELECT mention_count_baseline,read_membership_revision FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&baseline, &rev); err != nil {
		t.Fatal(err)
	}
	if baseline == nil || *baseline != 4 || rev == nil {
		t.Fatalf("rejoin did not seed mention baseline from counter: baseline=%v rev=%v", baseline, rev)
	}
	// Calling SetMentionCountBaseline on a departed participant must not resurrect rooms_by_user.
	if err := repository.RemoveParticipant(ctx, 1, 7); err != nil {
		t.Fatal(err)
	}
	if err := repository.SetMentionCountBaseline(ctx, 7, 1, 10); !errors.Is(err, ErrNotParticipant) {
		t.Fatalf("want ErrNotParticipant for departed member, got %v", err)
	}
	var checkRoom int64
	if err := session.Session.Query("SELECT room_id FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&checkRoom); err != gocql.ErrNotFound {
		t.Fatalf("SetMentionCountBaseline resurrected removed membership: %v", err)
	}
}
