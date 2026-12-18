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
	last, handled, err := repairSpaceMessagePreview(ctx, session, 1, 100, func() {
		if interrupted {
			return
		}
		interrupted = true
		if err := session.ExecStmt("INSERT INTO messages (room_id,id) VALUES (1,30)"); err != nil {
			t.Fatal(err)
		}
		if latest, ok, err := RepairSpaceMessagePreview(ctx, session, 1); err != nil || !ok || latest == nil || *latest != 30 {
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
	last, handled, err := repairSpaceMessagePreview(ctx, session, 1, 100, func() {
		if interrupted {
			return
		}
		interrupted = true
		if err := session.Session.Query("UPDATE messages SET deleted_at = ? WHERE room_id = 1 AND id = 20", time.Now()).Exec(); err != nil {
			t.Fatal(err)
		}
		// Pointer was 10 before and is 10 afterwards; only its revision changes.
		if latest, ok, err := RepairSpaceMessagePreview(ctx, session, 1); err != nil || !ok || latest == nil || *latest != 10 {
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
	if _, _, err := repairSpaceMessagePreview(ctx, session, 1, 1, nil); err == nil {
		t.Fatal("scan budget silently cleared preview")
	}
	latest, ok, err := RepairSpaceMessagePreview(ctx, session, 1)
	if err != nil || !ok || latest != nil {
		t.Fatalf("empty projection: %v %v", latest, err)
	}
	if err := session.ExecStmt("INSERT INTO federated_spaces (space_id) VALUES (100)"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := RepairSpaceMessagePreview(ctx, session, 1); err != nil || ok {
		t.Fatal("mirror entered local repair")
	}
	if err := session.ExecStmt("UPDATE rooms SET type=1,space_id=null WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := RepairSpaceMessagePreview(ctx, session, 1); err != nil || ok {
		t.Fatal("PM entered space repair")
	}
}

func TestLiveRoomPreviewCannotRecreateDeletedRoom(t *testing.T) {
	session := livePreview(t)
	deleted := false
	_, _, err := repairSpaceMessagePreview(context.Background(), session, 1, 100, func() {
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
