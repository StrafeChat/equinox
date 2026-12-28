package spaces

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// Two old bans under two thousand newer entries. The filter used to look at the newest 200
// only, so neither could be found.
func TestLiveAuditFilterReachesOldEntries(t *testing.T) {
	addr := os.Getenv("SPACES_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set SPACES_TEST_SCYLLA=host:port")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cluster := gocql.NewCluster(host)
	cluster.Port, err = strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	cluster.Timeout = 10 * time.Second
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	keyspace := fmt.Sprintf("equinox_audit_test_%d", time.Now().UnixNano())
	if err := admin.ExecStmt("CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"); err != nil {
		t.Fatal(err)
	}
	defer admin.ExecStmt("DROP KEYSPACE " + keyspace)
	cluster.Keyspace = keyspace
	session, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.ExecStmt("CREATE TABLE space_audit_log (space_id bigint, id bigint, action_type text, user_id bigint, target_id text, changes text, reason text, created_at timestamp, PRIMARY KEY (space_id, id)) WITH CLUSTERING ORDER BY (id DESC)"); err != nil {
		t.Fatal(err)
	}
	r := NewRepository(session)
	ctx := t.Context()
	const newest = 2000
	add := func(space, id int64, action string) {
		t.Helper()
		if err := r.InsertAuditEntry(ctx, &SpaceAuditEntry{SpaceID: space, ID: id, ActionType: action, UserID: 1, TargetID: "2", CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	for id := int64(1); id <= newest; id++ {
		action := AuditRoomUpdate
		if id == 3 || id == 5 || id == newest {
			action = AuditMemberBanAdd
		}
		add(42, id, action)
	}
	add(43, 4, AuditMemberBanAdd) // another space's

	list := func(before int64, limit int, action string) string {
		t.Helper()
		rows, err := r.ListAuditEntries(ctx, 42, before, limit, action)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, e := range rows {
			ids = append(ids, e.ID)
		}
		return fmt.Sprint(ids)
	}
	for _, c := range []struct {
		before int64
		limit  int
		action string
		want   string
	}{
		{0, 50, AuditMemberBanAdd, "[2000 5 3]"},
		{0, 2, AuditMemberBanAdd, "[2000 5]"},
		{5, 2, AuditMemberBanAdd, "[3]"},
		{3, 50, AuditMemberBanAdd, "[]"},
		{0, 3, "", "[2000 1999 1998]"},
		{3, 50, "", "[2 1]"},
	} {
		if got := list(c.before, c.limit, c.action); got != c.want {
			t.Errorf("before %d, limit %d, action %q: %s, want %s", c.before, c.limit, c.action, got, c.want)
		}
	}
}
