package oauth

import (
	"context"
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

// Exercises the actual grant writes and reads rather than the in-memory
// fake. This opt-in test only touches a newly created, disposable keyspace.
func TestLiveRefreshRotation(t *testing.T) {
	addr := os.Getenv("OAUTH_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set OAUTH_TEST_SCYLLA=host:port on a disposable Scylla instance")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cfg := gocql.NewCluster(host)
	cfg.Port, err = strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeout = 30 * time.Second
	admin, err := gocqlx.WrapSession(cfg.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	keyspace := fmt.Sprintf("equinox_test_oauth_%d", time.Now().UnixNano())
	base := "CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"
	if err := admin.ExecStmt(base + " AND tablets = {'enabled':false}"); err != nil {
		if !strings.Contains(err.Error(), "Unknown property 'tablets'") {
			t.Fatal(err)
		}
		if err := admin.ExecStmt(base); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if err := admin.ExecStmt("DROP KEYSPACE " + keyspace); err != nil {
			t.Errorf("drop %s: %v", keyspace, err)
		}
	})
	cfg.Keyspace = keyspace
	session, err := gocqlx.WrapSession(cfg.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	// Load the real table definitions, not an approximation of the schema.
	for _, f := range []string{"031_applications_oauth.cql", "033_oauth_bots.cql"} {
		raw, err := os.ReadFile("../../../migrations/" + f)
		if err != nil {
			t.Fatal(err)
		}
		var sql strings.Builder
		for line := range strings.SplitSeq(string(raw), "\n") {
			line, _, _ = strings.Cut(line, "--")
			sql.WriteString(line + "\n")
		}
		for stmt := range strings.SplitSeq(sql.String(), ";") {
			stmt = strings.TrimSpace(stmt)
			if strings.HasPrefix(stmt, "CREATE TABLE IF NOT EXISTS oauth_") {
				if err := session.ExecStmt(stmt); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	ctx := context.Background()
	r := NewRepository(session)
	s, secret := newRefreshTest(r)
	pair, err := s.issue(ctx, 7, 42, []string{ScopeIdentify}, "")
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.Refresh(ctx, 42, secret, pair.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Introspect(ctx, next.AccessToken); err != nil {
		t.Fatal(err)
	}
	if current, err := r.GrantTokenHash(ctx, 7, 42); err != nil || current != hashToken(next.AccessToken) {
		t.Fatalf("wrong grant after rotation: %v", err)
	}
	// Verify the storage contract with two conditional replacements of the
	// same grant. The test only uses opaque synthetic hashes in a scratch DB.
	type claim struct {
		hash    string
		applied bool
		err     error
	}
	out := make(chan claim, 2)
	for _, h := range []string{"new-version-a", "new-version-b"} {
		go func() {
			ok, err := r.SwapGrant(ctx, 7, 42, hashToken(next.AccessToken), h, []string{ScopeIdentify}, time.Now())
			out <- claim{h, ok, err}
		}()
	}
	var winner string
	for range 2 {
		res := <-out
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.applied {
			if winner != "" {
				t.Fatal("two conditional swaps succeeded")
			}
			winner = res.hash
		}
	}
	if current, err := r.GrantTokenHash(ctx, 7, 42); err != nil || winner == "" || current != winner {
		t.Fatalf("wrong grant after conditional swap: %v", err)
	}
	if err := s.RevokeGrant(ctx, 7, 42); err != nil {
		t.Fatal(err)
	}
	if current, err := r.GrantTokenHash(ctx, 7, 42); err != nil || current != "" {
		t.Fatalf("grant not removed: %v", err)
	}
}
