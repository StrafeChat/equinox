package rooms

import (
	"context"
	"fmt"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Only a fresh test keyspace, never application migrations or existing data.
func livePreview(t *testing.T) gocqlx.Session {
	t.Helper()
	address := os.Getenv("ROOM_PREVIEW_TEST_SCYLLA")
	if address == "" {
		t.Skip("set ROOM_PREVIEW_TEST_SCYLLA=host:port")
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 10 * time.Second
	cluster.Consistency = gocql.Quorum
	cluster.SerialConsistency = gocql.Serial
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	keyspace := fmt.Sprintf("equinox_test_preview_%d", time.Now().UnixNano())
	statement := "CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1} AND tablets = {'enabled':false}"
	err = admin.ExecStmt(statement)
	if err != nil && strings.Contains(err.Error(), "Unknown property 'tablets'") {
		err = admin.ExecStmt(strings.TrimSuffix(statement, " AND tablets = {'enabled':false}"))
	}
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.ExecStmt("DROP KEYSPACE " + keyspace); admin.Close() })
	cluster.Keyspace = keyspace
	session, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	for _, statement := range []string{
		"CREATE TABLE rooms (id bigint PRIMARY KEY,type int,space_id bigint,last_message_id bigint,last_message_revision uuid,updated_at timestamp)",
		"CREATE TABLE messages (room_id bigint,id bigint,deleted_at timestamp,PRIMARY KEY(room_id,id)) WITH CLUSTERING ORDER BY (id DESC)",
		"CREATE TABLE federated_spaces (space_id bigint PRIMARY KEY)",
		"CREATE TABLE federated_rooms (room_id bigint PRIMARY KEY)",
		"INSERT INTO rooms (id,type,space_id,last_message_id) VALUES (1,3,100,10)",
		"INSERT INTO messages (room_id,id) VALUES (1,10)",
		"INSERT INTO messages (room_id,id) VALUES (1,20)",
	} {
		if err := session.ExecStmt(statement); err != nil {
			t.Fatal(err)
		}
	}
	return session
}

func TestLiveRoomPreviewStaleRepairCannotUndoNewerProjection(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	interrupted := false
	last, handled, err := repairMessagePreview(ctx, session, 1, 100, func() {
		if interrupted {
			return
		}
		interrupted = true
		if err := session.ExecStmt("INSERT INTO messages (room_id,id) VALUES (1,30)"); err != nil {
			t.Fatal(err)
		}
		if latest, ok, err := RepairMessagePreview(ctx, session, 1); err != nil || !ok || latest == nil || *latest != 30 {
			t.Fatalf("new writer: %v %v", latest, err)
		}
	})
	if err != nil || !handled || last == nil || *last != 30 {
		t.Fatalf("stale repair overwrote newer message: %v %v", last, err)
	}
}

func TestLiveRoomPreviewRevisionPreventsSamePointerABA(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	interrupted := false
	last, handled, err := repairMessagePreview(ctx, session, 1, 100, func() {
		if interrupted {
			return
		}
		interrupted = true
		if err := session.Session.Query("UPDATE messages SET deleted_at = ? WHERE room_id = 1 AND id = 20", time.Now()).Exec(); err != nil {
			t.Fatal(err)
		}
		// Pointer was 10 before and is 10 afterwards; only its revision changes.
		if latest, ok, err := RepairMessagePreview(ctx, session, 1); err != nil || !ok || latest == nil || *latest != 10 {
			t.Fatalf("delete projection: %v %v", latest, err)
		}
	})
	if err != nil || !handled || last == nil || *last != 10 {
		t.Fatalf("stale repair resurrected deleted preview: %v %v", last, err)
	}
}

func TestLiveRoomPreviewEmptyBoundsAndUnsupportedRooms(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	for _, id := range []int64{10, 20} {
		if err := session.Session.Query("UPDATE messages SET deleted_at = ? WHERE room_id = 1 AND id = ?", time.Now(), id).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := repairMessagePreview(ctx, session, 1, 1, nil); err == nil {
		t.Fatal("scan budget silently cleared preview")
	}
	latest, ok, err := RepairMessagePreview(ctx, session, 1)
	if err != nil || !ok || latest != nil {
		t.Fatalf("empty projection: %v %v", latest, err)
	}
	if err := session.ExecStmt("INSERT INTO federated_spaces (space_id) VALUES (100)"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := RepairMessagePreview(ctx, session, 1); err != nil || ok {
		t.Fatal("mirror entered local repair")
	}
	if err := session.ExecStmt("UPDATE rooms SET type=6,space_id=null WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := RepairMessagePreview(ctx, session, 1); err != nil || ok {
		t.Fatal("thread entered preview repair")
	}
}

func TestLiveRoomPreviewCannotRecreateDeletedRoom(t *testing.T) {
	session := livePreview(t)
	deleted := false
	_, _, err := repairMessagePreview(context.Background(), session, 1, 100, func() {
		if !deleted {
			deleted = true
			if err := session.ExecStmt("DELETE FROM rooms WHERE id=1"); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err == nil {
		t.Fatal("deleted room was certified")
	}
	var roomID int64
	if err := session.Session.Query("SELECT id FROM rooms WHERE id=1").Scan(&roomID); err != gocql.ErrNotFound {
		t.Fatalf("deleted room was recreated: %v", err)
	}
}

func TestLiveRoomPreviewPrivateFanoutPreservesRowsAndRemoval(t *testing.T) {
	session := livePreview(t)
	ctx := context.Background()
	for _, statement := range []string{
		"UPDATE rooms SET type=2,space_id=null WHERE id=1",
		"CREATE TABLE rooms_by_user (user_id bigint,room_id bigint,last_message_id bigint,last_read_message_id bigint,muted boolean,notify_mode int,PRIMARY KEY(user_id,room_id))",
		"INSERT INTO rooms_by_user (user_id,room_id,last_message_id,last_read_message_id,muted,notify_mode) VALUES (7,1,99,7,true,2)",
	} {
		if err := session.ExecStmt(statement); err != nil {
			t.Fatal(err)
		}
	}
	r := NewRepository(session, WithMessagePreviewRecovery(true))
	if err := r.UpdateLastMessageID(ctx, 1, []int64{7, 8}, 20); err != nil {
		t.Fatal(err)
	}
	var last, read int64
	var muted bool
	var notify int
	if err := session.Session.Query("SELECT last_message_id,last_read_message_id,muted,notify_mode FROM rooms_by_user WHERE user_id=7 AND room_id=1").Scan(&last, &read, &muted, &notify); err != nil || last != 99 || read != 7 || !muted || notify != 2 {
		t.Fatal("private state was overwritten")
	}
	if err := session.Session.Query("SELECT room_id FROM rooms_by_user WHERE user_id=8 AND room_id=1").Scan(&last); err != gocql.ErrNotFound {
		t.Fatal("removed member row recreated")
	}
	for _, id := range []int64{10, 20} {
		if err := session.Session.Query("UPDATE messages SET deleted_at=? WHERE room_id=1 AND id=?", time.Now(), id).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.ClearLastMessageID(ctx, 1, []int64{7, 8}); err != nil {
		t.Fatal(err)
	}
	var canonical *int64
	var revision *gocql.UUID
	if err := session.Session.Query("SELECT last_message_id,last_message_revision FROM rooms WHERE id=1").Scan(&canonical, &revision); err != nil || canonical != nil || revision == nil {
		t.Fatal("empty private preview not stamped")
	}
	if err := session.ExecStmt("INSERT INTO federated_rooms (room_id) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	mapped := &Room{ID: 1, Type: TypeGroupPM, LastMessageRevision: revision}
	if err := r.(*repo).excludeMappedPrivatePreviews(ctx, []*Room{mapped}); err != nil || mapped.LastMessageRevision != nil {
		t.Fatal("mapped PM kept local projection trust")
	}
	if _, ok, err := RepairMessagePreview(ctx, session, 1); err != nil || ok {
		t.Fatal("mapped private room entered local repair")
	}
}

func TestLiveRoomPreviewPrivateRevisionRejectsStaleProjection(t *testing.T) {
	for _, kind := range []int{TypePM, TypeGroupPM} {
		t.Run(fmt.Sprint(kind), func(t *testing.T) {
			session := livePreview(t)
			ctx := context.Background()
			if err := session.Session.Query("UPDATE rooms SET type=?,space_id=null WHERE id=1", kind).Exec(); err != nil {
				t.Fatal(err)
			}
			changed := false
			latest, handled, err := repairMessagePreview(ctx, session, 1, 100, func() {
				if changed {
					return
				}
				changed = true
				if err := session.Session.Query("UPDATE messages SET deleted_at=? WHERE room_id=1 AND id=20", time.Now()).Exec(); err != nil {
					t.Fatal(err)
				}
				if latest, handled, err := RepairMessagePreview(ctx, session, 1); err != nil || !handled || latest == nil || *latest != 10 {
					t.Fatal("private delete projection failed")
				}
			})
			if err != nil || !handled || latest == nil || *latest != 10 {
				t.Fatalf("stale private projection accepted: %v", err)
			}
		})
	}
}
