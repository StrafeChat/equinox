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

// Only the invite tables, in a disposable keyspace. Every contender starts
// with the same observed use count, as on separate API replicas.
func TestLiveSpaceInvite(t *testing.T) {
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
	keyspace := fmt.Sprintf("equinox_invite_test_%d", time.Now().UnixNano())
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
	for table, key := range map[string]string{"space_invite_by_code": "code", "space_invites": "space_id, code"} {
		if err := session.ExecStmt("CREATE TABLE " + table + " (space_id bigint, code text, inviter_id bigint, max_uses int, current_uses int, expires_at timestamp, created_at timestamp, PRIMARY KEY (" + key + "))"); err != nil {
			t.Fatal(err)
		}
	}
	r := NewRepository(session)
	ctx := t.Context()
	for _, limit := range []int{1, 3} {
		inv := &SpaceInvite{Code: fmt.Sprint("join", limit), SpaceID: 42, InviterID: 1, MaxUses: limit, CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
		if err := r.CreateInvite(ctx, inv); err != nil {
			t.Fatal(err)
		}
		svc := &Service{repo: r}
		results := make(chan error, 6)
		for range cap(results) {
			go func() { results <- svc.consumeInvite(ctx, inv) }()
		}
		winners := 0
		for range cap(results) {
			switch err := <-results; err {
			case nil:
				winners++
			case ErrInviteNotFound:
			default:
				t.Error(err)
			}
		}
		if winners != limit {
			t.Errorf("%d-use invite admitted %d", limit, winners)
		}
		if left, err := r.ListInvites(ctx, 42); err != nil || len(left) != 0 {
			t.Errorf("remaining invites: %+v, %v", left, err)
		}
	}
	inv := &SpaceInvite{Code: "unlimited", SpaceID: 42, InviterID: 1, CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
	if err := r.CreateInvite(ctx, inv); err != nil {
		t.Fatal(err)
	}
	if applied, err := r.TakeInviteUse(ctx, inv); err != nil || !applied {
		t.Fatalf("claim: %v %v", applied, err)
	}
	if left, err := r.ListInvites(ctx, 42); err != nil || len(left) != 1 || left[0].CurrentUses != 1 {
		t.Errorf("listing: %+v, %v", left, err)
	}
}
