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

	"github.com/StrafeChat/equinox/internal/automod"
)

// liveRepo is the repository over an empty keyspace of its own with those tables, dropped again
// after the test. It skips without SPACES_TEST_SCYLLA.
func liveRepo(t *testing.T, name string, tables ...string) (Repository, gocqlx.Session) {
	t.Helper()
	addr := os.Getenv("SPACES_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set SPACES_TEST_SCYLLA=host:port")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cluster := gocql.NewCluster(host)
	if cluster.Port, err = strconv.Atoi(port); err != nil {
		t.Fatal(err)
	}
	cluster.Timeout = 10 * time.Second
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	keyspace := fmt.Sprintf("equinox_%s_test_%d", name, time.Now().UnixNano())
	if err := admin.ExecStmt("CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1} AND tablets = {'enabled': false}"); err != nil {
		// Scylla before tablets.
		if err := admin.ExecStmt("CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = admin.ExecStmt("DROP KEYSPACE " + keyspace)
		admin.Close()
	})
	cluster.Keyspace = keyspace
	session, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range tables {
		if err := session.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return NewRepository(session), session
}

func TestLiveTemporaryBansAndTimeouts(t *testing.T) {
	r, session := liveRepo(t, "timeouts",
		"CREATE TABLE space_bans (space_id bigint, user_id bigint, reason text, banned_by bigint, created_at timestamp, expires_at timestamp, appeal_text text, appeal_status text, appeal_at timestamp, appeal_decided_by bigint, appeal_decided_at timestamp, PRIMARY KEY (space_id, user_id))",
		"CREATE TABLE space_timeouts (space_id bigint, user_id bigint, until timestamp, by_id bigint, reason text, created_at timestamp, PRIMARY KEY (space_id, user_id))")
	defer session.Close()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	ban := func(reason string, until *time.Time) *SpaceBan {
		return &SpaceBan{SpaceID: 1, UserID: 2, Reason: reason, BannedBy: 3, CreatedAt: now, ExpiresAt: until}
	}
	put := func(b *SpaceBan) *SpaceBan {
		t.Helper()
		if err := r.CreateBan(ctx, b); err != nil {
			t.Fatal(err)
		}
		got, err := r.GetBan(ctx, 1, 2)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	ttl := func(column string) (n int) {
		t.Helper()
		if err := session.Query("SELECT TTL("+column+") FROM space_bans WHERE space_id = 1 AND user_id = 2", nil).WithContext(ctx).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	day := now.Add(24 * time.Hour)
	got := put(ban("spam", &day))
	if got == nil || got.ExpiresAt == nil || !got.ExpiresAt.Equal(day) || ttl("reason") < 24*3600 || ttl("reason") > 25*3600 {
		t.Fatalf("temporary ban = %+v", got)
	}
	if ok, err := r.OpenBanAppeal(ctx, got, "sorry", now); err != nil || !ok || ttl("appeal_text") < 24*3600 {
		t.Fatalf("appeal = %v, %v", ok, err)
	}
	if ok, err := r.DenyBanAppeal(ctx, got, 3, now); err != nil || !ok || ttl("appeal_decided_at") < 24*3600 {
		t.Fatalf("denial = %v, %v", ok, err)
	}
	// Made permanent it is the same ban, with its appeal, and nothing of it runs out.
	if got = put(ban("worse", nil)); got == nil || got.ExpiresAt != nil || got.Reason != "worse" || got.AppealStatus != BanAppealDenied || ttl("reason") != 0 {
		t.Fatalf("made permanent = %+v", got)
	}

	// One that is over counts for nothing though its row is still there, and the next ban does
	// not start with its appeal.
	past := now.Add(-time.Minute)
	if got = put(ban("over", &past)); got != nil {
		t.Fatalf("an expired ban counts: %+v", got)
	}
	if list, err := r.ListBans(ctx, 1); err != nil || len(list) != 0 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if got = put(ban("again", nil)); got == nil || got.AppealStatus != "" || got.AppealText != "" {
		t.Fatalf("a new ban = %+v", got)
	}

	ts := r.(TimeoutStore)
	for uid, until := range map[int64]time.Time{2: day, 4: past} {
		if err := ts.PutTimeout(ctx, &Timeout{SpaceID: 1, UserID: uid, Until: until, ByID: 3, Reason: "calm down", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if to, err := ts.GetTimeout(ctx, 1, 2); err != nil || to == nil || !to.Until.Equal(day) || to.Reason != "calm down" || to.ByID != 3 {
		t.Fatalf("timeout = %+v, %v", to, err)
	}
	if to, err := ts.GetTimeout(ctx, 1, 4); err != nil || to != nil {
		t.Fatalf("one that is over = %+v, %v", to, err)
	}
	if to, err := ts.GetTimeout(ctx, 1, 9); err != nil || to != nil {
		t.Fatalf("none = %+v, %v", to, err)
	}
	if list, err := ts.ListTimeouts(ctx, 1); err != nil || len(list) != 1 || list[0].UserID != 2 {
		t.Fatalf("timeouts = %+v, %v", list, err)
	}
	if err := ts.DeleteTimeout(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
	if to, _ := ts.GetTimeout(ctx, 1, 2); to != nil {
		t.Fatalf("deleted = %+v", to)
	}
}

func TestLiveAutomodRules(t *testing.T) {
	made, session := liveRepo(t, "automod",
		"CREATE TABLE space_automod (space_id bigint PRIMARY KEY, rev bigint, rules text)")
	r := made.(AutomodStore)
	defer session.Close()
	ctx := t.Context()
	if rules, rev, err := r.GetAutomodRules(ctx, 1); err != nil || rev != 0 || len(rules) != 0 {
		t.Fatalf("before any: %v, %d, %v", rules, rev, err)
	}
	put := func(was, rev int64, names ...string) bool {
		t.Helper()
		rules := []automod.Rule{}
		for _, n := range names {
			rules = append(rules, automod.Rule{ID: n, Name: n, Entries: []string{"é*"}})
		}
		ok, err := r.PutAutomodRules(ctx, 1, was, rev, rules)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !put(0, 10, "a") || put(0, 11, "b") || put(9, 11, "b") || !put(10, 12, "a", "b") {
		t.Fatal("a write from an old rev went through, or one from the right rev did not")
	}
	rules, rev, err := r.GetAutomodRules(ctx, 1)
	if err != nil || rev != 12 || len(rules) != 2 || rules[1].Name != "b" || rules[0].Entries[0] != "é*" {
		t.Fatalf("kept %+v, %d, %v", rules, rev, err)
	}
	if !put(12, 13) {
		t.Fatal("emptied")
	}
	if rules, rev, err := r.GetAutomodRules(ctx, 1); err != nil || rev != 13 || len(rules) != 0 {
		t.Fatalf("emptied: %v, %d, %v", rules, rev, err)
	}
}
