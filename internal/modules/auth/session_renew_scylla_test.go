package auth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// Renew against a real Scylla: it moves both rows' expiry, keeps a revoke, and never recreates
// a session that is gone. Runs when AUTH_TEST_SCYLLA names a node, in its own throwaway
// keyspace (equinox_test_renew_<unixnano>) like the other Scylla-backed auth tests.
func sessionTestRepo(t *testing.T) *scyllaSessionRepo {
	t.Helper()
	addr := os.Getenv("AUTH_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set AUTH_TEST_SCYLLA=host:port to run the Scylla-backed session renewal test")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	keyspace := fmt.Sprintf("equinox_test_renew_%d", time.Now().UnixNano())

	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 10 * time.Second
	cluster.ConnectTimeout = 10 * time.Second
	admin, err := cluster.CreateSession()
	if err != nil {
		t.Fatalf("scylla: %v", err)
	}
	create := "CREATE KEYSPACE " + keyspace + " WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}"
	if err := admin.Query(create + " AND tablets = {'enabled': false}").Exec(); err != nil {
		if err2 := admin.Query(create).Exec(); err2 != nil {
			admin.Close()
			t.Fatalf("create keyspace: %v / %v", err, err2)
		}
	}
	t.Cleanup(func() {
		_ = admin.Query("DROP KEYSPACE IF EXISTS " + keyspace).Exec()
		admin.Close()
	})
	for _, stmt := range []string{
		"CREATE TABLE " + keyspace + `.sessions_by_user (user_id bigint, session_id bigint, token_hash text,
			created_at timestamp, expires_at timestamp, ip_address text, user_agent text, device_name text,
			revoked_at timestamp, PRIMARY KEY ((user_id), session_id))`,
		"CREATE TABLE " + keyspace + `.sessions_by_token (token_hash text PRIMARY KEY, user_id bigint,
			session_id bigint, created_at timestamp, expires_at timestamp, ip_address text, user_agent text,
			device_name text, revoked_at timestamp)`,
	} {
		if err := admin.Query(stmt).Exec(); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	kc := gocql.NewCluster(host)
	kc.Port = port
	kc.Keyspace = keyspace
	kc.Timeout = 10 * time.Second
	sess, err := gocqlx.WrapSession(kc.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	return &scyllaSessionRepo{session: sess}
}

func TestSessionRenewScylla(t *testing.T) {
	repo := sessionTestRepo(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	s := &Session{UserID: 1, SessionID: 2, TokenHash: "abc", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := repo.Create(ctx, s); err != nil {
		t.Fatal(err)
	}
	later := now.Add(7 * 24 * time.Hour)
	if err := repo.Renew(ctx, s, later); err != nil {
		t.Fatalf("renew: %v", err)
	}
	got, err := repo.GetByTokenHash(ctx, "abc")
	if err != nil || got == nil || !got.ExpiresAt.Equal(later) {
		t.Fatalf("by token after renew: %+v %v", got, err)
	}
	byUser, err := repo.GetByUserSession(ctx, 1, 2)
	if err != nil || byUser == nil || !byUser.ExpiresAt.Equal(later) {
		t.Fatalf("by user after renew: %+v %v", byUser, err)
	}

	// A revoke stays a revoke.
	if err := repo.Revoke(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
	if err := repo.Renew(ctx, s, later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.GetByTokenHash(ctx, "abc"); got == nil || got.RevokedAt.IsZero() {
		t.Fatalf("renew undid a revoke: %+v", got)
	}

	// Gone stays gone.
	ghost := &Session{UserID: 9, SessionID: 9, TokenHash: "nope"}
	if err := repo.Renew(ctx, ghost, later); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("renewing a missing session: %v", err)
	}
	if got, _ := repo.GetByTokenHash(ctx, "nope"); got != nil {
		t.Fatalf("renew recreated a session: %+v", got)
	}
}

// Simulate a process dying after only the canonical row changed. Neither stale
// indexes nor orphaned token rows may revive a revoked/deleted session.
func TestSessionTokenIndexIsNotAuthorityScylla(t *testing.T) {
	repo := sessionTestRepo(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, name := range []string{"revoked", "deleted", "replaced"} {
		t.Run(name, func(t *testing.T) {
			s := &Session{UserID: 1, SessionID: 2, TokenHash: name, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
			if err := repo.Create(ctx, s); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "revoked":
				if err := repo.session.Session.Query("UPDATE sessions_by_user SET revoked_at = ? WHERE user_id = ? AND session_id = ?", now, s.UserID, s.SessionID).Exec(); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				if err := repo.session.Session.Query("DELETE FROM sessions_by_user WHERE user_id = ? AND session_id = ?", s.UserID, s.SessionID).Exec(); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				if err := repo.session.Session.Query("UPDATE sessions_by_user SET token_hash = ? WHERE user_id = ? AND session_id = ?", "different", s.UserID, s.SessionID).Exec(); err != nil {
					t.Fatal(err)
				}
			}
			got, err := repo.GetByTokenHash(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			if name == "revoked" {
				if got == nil || got.RevokedAt.IsZero() {
					t.Fatalf("stale token index hid canonical revocation: %+v", got)
				}
			} else if got != nil {
				t.Fatalf("orphaned index authorized a session: %+v", got)
			}
		})
	}
}

func TestSessionAuthorityUnavailableScylla(t *testing.T) {
	repo := sessionTestRepo(t)
	ctx := context.Background()
	s := &Session{UserID: 1, SessionID: 2, TokenHash: "valid-index", ExpiresAt: time.Now().Add(time.Hour)}
	if err := repo.Create(ctx, s); err != nil {
		t.Fatal(err)
	}
	// Remove only this test keyspace's canonical table. A readable token index is
	// not sufficient when authoritative session state cannot be read.
	if err := repo.session.Session.Query("DROP TABLE sessions_by_user").Exec(); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetByTokenHash(ctx, s.TokenHash)
	if err == nil || got != nil {
		t.Fatalf("index hid canonical read failure: %+v %v", got, err)
	}
}
