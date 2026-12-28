package announcements

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// Upgrade real 057 rows without inventing actors, and check the queue's query against Scylla.
// ANNOUNCEMENTS_TEST_SCYLLA=host:port; never use or migrate an application keyspace.
func TestLiveFollowerActorUpgrade(t *testing.T) {
	addr := os.Getenv("ANNOUNCEMENTS_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set ANNOUNCEMENTS_TEST_SCYLLA=host:port")
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 60 * time.Second
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	// Deliberately omit IF NOT EXISTS: never claim or drop someone else's keyspace.
	ks := fmt.Sprintf("equinox_test_ann_%d", time.Now().UnixNano())
	if err := admin.ExecStmt("CREATE KEYSPACE " + ks + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.ExecStmt("DROP KEYSPACE " + ks); err != nil {
			t.Errorf("drop %s: %v", ks, err)
		}
	})
	cluster.Keyspace = ks
	session, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)

	migrate := func(filename, prefix string) {
		t.Helper()
		raw, err := os.ReadFile("../../../migrations/" + filename)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(raw), "\n")
		for i, line := range lines {
			lines[i], _, _ = strings.Cut(line, "--")
		}
		for _, stmt := range strings.Split(strings.Join(lines, "\n"), ";") {
			if stmt = strings.TrimSpace(stmt); strings.HasPrefix(stmt, prefix) {
				if err := session.ExecStmt(stmt); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatalf("%s: missing %s", filename, prefix)
	}
	migrate("057_announcements_and_forwarding.cql", "CREATE TABLE IF NOT EXISTS announcement_followers ")
	ctx := t.Context()
	f := newFixture()
	local, err := f.svc.Follow(ctx, userBob, annRoom, target)
	if err != nil {
		t.Fatal(err)
	}
	const peer = "peer.example"
	for domain, hook := range map[string]int64{"": local.WebhookID, peer: 5} {
		if err := session.Session.Query("INSERT INTO announcement_followers (source_room_id,domain,webhook_id) VALUES (?,?,?)", annRoom, domain, hook).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	migrate("092_announcement_follower_actor.cql", "ALTER TABLE announcement_followers ")
	f.svc.repo = NewRepository(session)
	rows, err := f.svc.repo.ListFollowers(ctx, annRoom)
	if err != nil || len(rows) != 2 {
		t.Fatalf("migrated rows: %+v, %v", rows, err)
	}
	room, err := f.svc.rooms.GetByID(ctx, annRoom)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		ok, err := f.svc.mayReceive(ctx, room, row)
		if row.ActorID != 0 || err != nil || ok != (row.Domain == "") {
			t.Fatalf("legacy row %+v: allowed=%v, err=%v", row, ok, err)
		}
	}
	for domain, hook := range map[string]int64{peer: 6, "other.example": 7} {
		if err := f.svc.RemoteFollow(ctx, domain, userBob, annRoom, hook); err != nil {
			t.Fatal(err)
		}
	}
	queued := []int64{5, 6, 7}
	got, err := f.svc.AllowedRemoteHooks(ctx, annRoom, peer, queued)
	if err != nil || len(got) != 1 || got[0] != 6 {
		t.Fatalf("post-upgrade queue recipients: %v, %v", got, err)
	}
	delete(f.sp.perms, [2]int64{bob, annRoom})
	if got, err := f.svc.AllowedRemoteHooks(ctx, annRoom, peer, queued); err != nil || len(got) != 0 {
		t.Fatalf("after access ended: %v, %v", got, err)
	}
}
