package messages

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

// History reads against a real Scylla, through the repository's own writes. Opt-in:
//
//	MESSAGES_TEST_SCYLLA=127.0.0.1:9042
//
// It creates its own keyspace (equinox_test_messages_<n>) holding only the messages table,
// with every column the repository writes, and drops it afterwards. It never touches an
// application keyspace and never runs cmd/migrate.
func liveMessages(t *testing.T) (*repo, gocqlx.Session) {
	t.Helper()
	addr := os.Getenv("MESSAGES_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set MESSAGES_TEST_SCYLLA=host:port to run the Scylla-backed history tests")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 10 * time.Second
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	keyspace := fmt.Sprintf("equinox_test_messages_%d", time.Now().UnixNano())
	// Like the application keyspaces: vnodes, not tablets.
	for _, stmt := range []string{
		"CREATE KEYSPACE " + keyspace + " WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': 1}" + tabletsClause(),
		`CREATE TABLE ` + keyspace + `.messages (
			room_id bigint, id bigint, sender_id bigint, sender_device_id bigint, ciphertext text,
			plaintext text, reply_to_id bigint, mentions set<bigint>, mention_everyone boolean,
			mention_roles set<bigint>, system_type text, system_payload text, attachments text,
			embeds text, created_at timestamp, updated_at timestamp, deleted_at timestamp,
			pinned_at timestamp, pinned_by bigint, thread_id bigint, webhook_id bigint, masquerade text,
			flags int, reference text, snapshot text,
			PRIMARY KEY (room_id, id)
		) WITH CLUSTERING ORDER BY (id DESC) AND caching = {'keys': 'ALL', 'rows_per_partition': 'ALL'}`,
	} {
		err := admin.ExecStmt(stmt)
		// Scylla 5.4 predates tablets and already uses vnodes. Newer versions
		// need the explicit opt-out; only retry the specific unsupported property.
		if err != nil && strings.Contains(err.Error(), "Unknown property 'tablets'") {
			err = admin.ExecStmt(strings.TrimSuffix(stmt, " AND tablets = {'enabled': false}"))
		}
		if err != nil {
			admin.Close()
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = admin.ExecStmt("DROP KEYSPACE " + keyspace)
		admin.Close()
	})
	cluster.Keyspace = keyspace
	s, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &repo{session: s}, s
}

func ids(ms []Message) []int64 {
	out := make([]int64, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

// The delete path's own reads leave Scylla 2025.4 in a state where a reversed read (ORDER BY
// id ASC on this id DESC table) misses rows for about 12 seconds: deleting a room's newest
// message reads the message before it (List with a cursor, stopping early), and a message
// posted right after was then missing from "newer than" reads. Native-order reads were
// always right. Every read here must see every live message at once.
func TestLiveHistoryAfterDeletingTheNewestMessage(t *testing.T) {
	r, _ := liveMessages(t)
	ctx := context.Background()
	const room = int64(7)
	base := int64(2126000000000000000)
	next := base
	post := func() int64 {
		next += 1 << 22 // a millisecond apart, as snowflakes are
		if err := r.Create(ctx, &Message{RoomID: room, ID: next, SenderID: 1, Plaintext: "m"}); err != nil {
			t.Fatal(err)
		}
		return next
	}
	for i := 0; i < 40; i++ {
		post()
	}
	if _, err := r.List(ctx, room, nil, 50); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 3; round++ {
		start := post()
		mid := post()
		if err := r.SoftDelete(ctx, room, mid); err != nil {
			t.Fatal(err)
		}
		// What Service.Delete does when the deleted message was the room's newest.
		if _, err := r.List(ctx, room, &mid, 1); err != nil {
			t.Fatal(err)
		}
		end := post()
		after, err := r.ListAfter(ctx, room, start, 50)
		if err != nil {
			t.Fatal(err)
		}
		if got := ids(after); len(got) != 1 || got[0] != end {
			t.Fatalf("round %d: ListAfter(start) = %v, want [%d]", round, got, end)
		}
		around := start
		older, err := r.List(ctx, room, &around, 3)
		if err != nil || len(older) != 3 || older[0].ID >= start {
			t.Fatalf("round %d: List(before start) = %v, %v", round, ids(older), err)
		}
	}
}

// ListAfter reads in bounded id windows: a cursor far in the past, a quiet stretch, and a
// stretch denser than one window all return the messages closest to the cursor, in order,
// skipping deleted ones.
func TestLiveListAfterWindows(t *testing.T) {
	r, _ := liveMessages(t)
	ctx := context.Background()
	const room = int64(8)
	base := int64(2126000000000000000)
	var want []int64
	add := func(id int64, deleted bool) {
		if err := r.Create(ctx, &Message{RoomID: room, ID: id, SenderID: 1, Plaintext: "m"}); err != nil {
			t.Fatal(err)
		}
		if deleted {
			if err := r.SoftDelete(ctx, room, id); err != nil {
				t.Fatal(err)
			}
			return
		}
		want = append(want, id)
	}
	// A dense burst: 500 messages in one millisecond's worth of ids.
	for i := int64(1); i <= 500; i++ {
		add(base+i, i%7 == 0)
	}
	// Days of silence, then a few more.
	quiet := base + (3*24*3600*1000)<<22
	for i := int64(0); i < 5; i++ {
		add(quiet+i<<22, false)
	}
	for _, tc := range []struct {
		after int64
		limit int
	}{{base - (30*24*3600*1000)<<22, 50}, {base, 100}, {base + 250, 100}, {base + 499, 10}, {quiet - 1, 50}, {quiet + 4<<22, 50}} {
		got, err := r.ListAfter(ctx, room, tc.after, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		var exp []int64
		for _, id := range want {
			if id > tc.after && len(exp) < tc.limit {
				exp = append(exp, id)
			}
		}
		if fmt.Sprint(ids(got)) != fmt.Sprint(exp) {
			t.Errorf("ListAfter(%d, %d): got %d rows, want %d\n got %v\nwant %v", tc.after-base, tc.limit, len(got), len(exp), ids(got), exp)
		}
	}
}

// MESSAGES_TEST_TABLETS=1 creates the keyspace with tablets (Scylla's default for new
// keyspaces) instead of vnodes.
func tabletsClause() string {
	if os.Getenv("MESSAGES_TEST_TABLETS") == "1" {
		return ""
	}
	return " AND tablets = {'enabled': false}"
}
